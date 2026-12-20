package tests

import (
	"bytes"
	"debug/elf"
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"

	"go.chrisrx.dev/x/assert"

	"go.chrisrx.dev/psx/emu/emutest"
	"go.chrisrx.dev/psx/internal/gdbserver"
	"go.chrisrx.dev/psx/internal/prof"
	"go.chrisrx.dev/psx/link"
	"go.chrisrx.dev/psx/serial"
)

// The clean monitor's sampling profiler, on the program of
// testdata/serial/profile, which spends each frame in a loop of plain
// instructions, a loop that runs the GTE, and waiting for the GPU to draw
// boxes over the screen and then for the vertical blank.

// profiled starts the profile program on our monitor, stopped at its first
// instruction, and returns the machine, the program stopped, a profile of
// it not yet started, and its symbols. The GPU takes time to draw.
func profiled(t *testing.T) (*emutest.Machine, *gdbserver.HSS, *prof.Profile, *prof.Symbols) {
	t.Helper()
	path := serialProgram(t, "profile")
	prog, err := serial.OpenProgram(path)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	var syms prof.Symbols
	program, err := prof.ProgramRegion(&syms, prog, path)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	m, port, _ := ourMonitor(t)
	m.SetDrawTime(true)
	h, err := gdbserver.StartHSS(t.Context(), port, prog, gdbserver.HSSOptions{Start: gdbserver.StartAuto})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, true, h.Has("prof"))
	mem, err := h.ReadMemory(t.Context(), link.LibraryStart, 256)
	assert.NoError(t, err)
	assert.Equal(t, true, link.IsLibrary(mem), "the monitor's disc has the clean library")
	library, err := prof.LibraryRegion(&syms, true)
	assert.NoError(t, err)
	p, err := prof.New(prof.Regions(program, library), prof.Period)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return m, h, p, &syms
}

// sampled runs the stopped program sampled for a time, with each of run's
// calls running the machine a little, and stops it and the sampler.
func sampled(t *testing.T, m *emutest.Machine, h *gdbserver.HSS, p *prof.Profile, d emutest.Cycles, run func()) {
	t.Helper()
	ctx := t.Context()
	assert.NoError(t, p.Start(ctx, h.Debugger()))
	assert.NoError(t, h.Continue(ctx))
	for end := m.Cycles() + d; m.Cycles() < end; {
		run()
	}
	assert.NoError(t, h.Interrupt())
	stop, err := h.Wait(ctx)
	assert.NoError(t, err)
	assert.Equal(t, gdbserver.SIGINT, stop.Signal)
	assert.NoError(t, p.Stop(ctx, h.Debugger()))
}

// funcRange returns where a function of the profile program is, from its
// ELF.
func funcRange(t *testing.T, name string) (lo, hi uint32) {
	t.Helper()
	f, err := elf.Open(serialProgram(t, "profile"))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	defer f.Close()
	syms, err := f.Symbols()
	assert.NoError(t, err)
	for _, s := range syms {
		if s.Name == name {
			return uint32(s.Value), uint32(s.Value + s.Size)
		}
	}
	t.Fatalf("the profile program has no %s", name)
	return 0, 0
}

// called follows the program's calls into the library as the emulator runs
// them, an instruction at a time, and adds up the cycles the library took
// under each: what a profile's calls are checked against. The time in an
// exception's handlers is left out, as the sampler leaves it out.
type called struct {
	program, library prof.Region
	m                *emutest.Machine

	sites     []uint32 // the calls the program is in, the last made last
	last      uint32   // where the instruction before was
	exception bool
	cycles    map[uint32]uint64 // by the call's address, and 0 for none
}

func within(r prof.Region, pc uint32) bool { return pc >= r.Addr && pc < r.Addr+r.Size }

// step is told of an instruction at pc that took ran cycles.
func (c *called) step(pc uint32, ran uint64) {
	if c.cycles == nil {
		c.cycles = map[uint32]uint64{}
	}
	switch {
	case pc == 0x80000080:
		c.exception = true
		return
	case c.exception:
		// The handler goes back with an rfe, after its jump.
		c.exception = c.m.Read32(pc) != 0x42000010
		return
	}
	last := c.last
	c.last = pc
	switch {
	case within(c.library, pc):
		if within(c.program, last) {
			// Into the library from the program: by a call, two
			// instructions back, or back from a function of the program's
			// that the library called.
			if insn := c.m.Read32(last - 4); insn>>26 == 3 || insn&0xfc00003f == 9 {
				c.sites = append(c.sites, last-4)
			}
		}
		site := uint32(0)
		if len(c.sites) > 0 {
			site = c.sites[len(c.sites)-1]
		}
		c.cycles[site] += ran
	case within(c.program, pc):
		if n := len(c.sites); n > 0 && within(c.library, last) && pc == c.sites[n-1]+8 {
			c.sites = c.sites[:n-1]
		}
	}
}

// compare checks the calls a profile counted, in b, against the cycles c
// saw, each as a share of the whole time, total cycles, and returns the
// largest difference between the two, in points of a percent, and a table
// of both.
func (c *called) compare(syms *prof.Symbols, b *prof.Breakdown, total float64) (float64, string) {
	exact := map[string]float64{}
	for site, cycles := range c.cycles {
		name := "no call found"
		if site != 0 {
			name = syms.Callee(site)
		}
		exact[name] += 100 * float64(cycles) / total
	}
	seen := map[string]float64{}
	for name, n := range b.Calls {
		seen[name] = 100 * n / b.Samples
		if _, ok := exact[name]; !ok {
			exact[name] = 0
		}
	}
	var worst float64
	var table strings.Builder
	for name, e := range exact {
		worst = max(worst, math.Abs(seen[name]-e))
		fmt.Fprintf(&table, "%6.2f%% of the samples, %6.2f%% of the cycles  %s\n", seen[name], e, name)
	}
	return worst, table.String()
}

// TestMonitorProfile samples the program for four seconds and checks the
// profile against where the emulator saw the cycles go, which it is run an
// instruction at a time for.
//
// A sample is taken an instruction or two after the cycle it was due, so
// ReadFlag, three instructions that transform calls in its loop, loses most
// of its samples to transform: the two are compared together.
func TestMonitorProfile(t *testing.T) {
	parallel(t)
	m, h, p, syms := profiled(t)
	type span struct {
		lo, hi uint32
		cycles uint64
	}
	work, transform := &span{}, &span{}
	work.lo, work.hi = funcRange(t, "main.work")
	transform.lo, transform.hi = funcRange(t, "main.transform")
	flag, _ := funcRange(t, "ReadFlag")
	calls := called{program: p.Regions[0], library: p.Regions[1], m: m}
	var total float64
	sampled(t, m, h, p, 4*emutest.Second, func() {
		before, pc := m.CPU.TotalCycles, m.CPU.PC
		if err := m.Machine.Step(); err != nil {
			t.Fatal(err)
		}
		ran := m.CPU.TotalCycles - before
		total += float64(ran)
		calls.step(pc, ran)
		switch {
		case pc >= work.lo && pc < work.hi:
			work.cycles += ran
		case pc >= transform.lo && pc < transform.hi, pc >= flag && pc < flag+12:
			transform.cycles += ran
		}
	})

	b := p.Breakdown(syms)
	var report bytes.Buffer
	p.Report(&report, syms)
	t.Logf("%+v\n%s", p.Stats, report.String())

	// A sample every period, and a few more in the time the debugger took
	// to stop the program at the end. A few are lost: the kernel takes
	// root counter 2's interrupt for its own when it comes in the first
	// part of the kernel's handling of another.
	want := total / float64(p.Cycles())
	assert.Equal(t, true, b.Samples > 0.98*want && b.Samples <= want+4, "%v samples of %v", b.Samples, want)
	share := func(n float64) float64 { return 100 * n / b.Samples }
	for _, f := range []struct {
		name    string
		samples float64
		span    *span
	}{
		{"main.work", b.Funcs["main.work"], work},
		{"main.transform", b.Funcs["main.transform"] + b.Funcs["ReadFlag"], transform},
	} {
		seen, exact := share(f.samples), 100*float64(f.span.cycles)/total
		t.Logf("%s: %.1f%% of the samples, %.1f%% of the cycles", f.name, seen, exact)
		assert.Equal(t, true, seen > exact-3 && seen < exact+3, "%s: %.1f%% of the samples, %.1f%% of the cycles", f.name, seen, exact)
		assert.Equal(t, true, exact > 10, "%s: %.1f%% of the cycles", f.name, exact)
	}

	// Each kind of time the program spends is told from the rest: the GTE's
	// in transform, the library's waits, and the vertical blank's handler,
	// which takes some 14,000 cycles of a frame's 566,000.
	classes := map[prof.Class][2]float64{
		prof.InProgram:  {20, 40},
		prof.InGeometry: {8, 25},
		prof.InGPUWait:  {10, 35},
		prof.InIdle:     {10, 40},
		prof.InHandlers: {1.5, 4},
	}
	for c, r := range classes {
		got := share(b.Classes[c])
		assert.Equal(t, true, got > r[0] && got < r[1], "class %d: %.1f%%, not between %v and %v", c, got, r[0], r[1])
	}
	busy := share(float64(p.Stats.GPUBusy))
	assert.Equal(t, true, busy > 40 && busy < 90, "the GPU busy at %.1f%% of the samples", busy)
	assert.Equal(t, true, p.Stats.LateMax*serial.ProfileTick > 10_000, "the latest sample, %d ticks late", p.Stats.LateMax)

	for _, line := range []string{"main.work", "main.transform", "libps_wait_blanks", "libps.drainRest", "main.go:"} {
		assert.Equal(t, true, strings.Contains(report.String(), line), "the report has no %s", line)
	}

	// The library's time is under the call the program made, as the
	// emulator saw the calls.
	worst, table := calls.compare(syms, b, total)
	t.Logf("the library's time by the program's call:\n%s", table)
	assert.Equal(t, true, worst < 2, "a call's share of the samples is %.1f points from its share of the cycles", worst)
	assert.Equal(t, true, b.Calls["VSync"] > 0.1*b.Samples, "%v samples under VSync", b.Calls["VSync"])
	assert.Equal(t, uint32(0), p.Stats.Dropped, "calls with no room in the table")
}

// TestMonitorProfileAgain starts the sampler a second time on the same
// program, as yaroze profile does at each report: the counts start again
// from nothing, and the program goes on.
func TestMonitorProfileAgain(t *testing.T) {
	parallel(t)
	m, h, p, syms := profiled(t)
	run := func() { m.Run(emutest.Second / 60) }
	sampled(t, m, h, p, 2*emutest.Second, run)
	first := p.Breakdown(syms)
	sampled(t, m, h, p, emutest.Second, run)
	second := p.Breakdown(syms)
	assert.Equal(t, true, first.Samples > 1900 && first.Samples < 2100, "%v samples in two seconds", first.Samples)
	assert.Equal(t, true, second.Samples > 950 && second.Samples < 1050, "%v samples in one second", second.Samples)
	assert.Equal(t, true, second.Funcs["main.work"] > 0.2*second.Samples, "%v samples in main.work", second.Funcs["main.work"])

	// Stopped, the sampler leaves root counter 2 and its interrupt as they
	// were, and the program is not sampled.
	ctx := t.Context()
	assert.Equal(t, uint32(0), m.Read32(0x1f801074)&(1<<6), "root counter 2's interrupt is masked again")
	assert.NoError(t, h.Continue(ctx))
	m.Run(emutest.Second)
	assert.NoError(t, h.Interrupt())
	_, err := h.Wait(ctx)
	assert.NoError(t, err)
	stats, err := h.Debugger().StopProfile(ctx)
	assert.NoError(t, err)
	assert.Equal(t, second.Samples, float64(stats.Samples), "no sample was taken while the sampler was stopped")
}

// TestMonitorProfileReturn samples a program that returns to the monitor,
// which leaves root counter 2 interrupting with nothing to take its
// interrupt: the monitor stops the sampler as it starts again, and is at
// its prompt as after any program.
func TestMonitorProfileReturn(t *testing.T) {
	parallel(t)
	prog, err := serial.OpenProgram(serialProgram(t, "exit"))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	m, port, mon := ourMonitor(t)
	ctx := t.Context()
	h, err := gdbserver.StartHSS(ctx, port, prog, gdbserver.HSSOptions{Start: gdbserver.StartGo})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	// The counts are in memory the program leaves alone.
	assert.NoError(t, h.Debugger().StartProfile(ctx, serial.ProfileConfig{
		Period: prof.Period,
		Ranges: []serial.ProfileRange{{Addr: 0x00090000, Shift: 4, Buckets: 0x1000, Counts: 0x80180000}},
	}))
	assert.NoError(t, h.Continue(ctx))
	_, err = port.ReadUntil(ctx, "Communication baud rate")
	assert.NoError(t, err, "the monitor starts again")
	m.Run(emutest.Second)
	assert.Equal(t, uint32(0), m.Read32(0x1f801074)&(1<<6), "root counter 2's interrupt is masked again")
	reply, err := mon.Command(ctx, "clean")
	assert.NoError(t, err)
	assert.Equal(t, true, strings.Contains(reply, "clean monitor"), reply)
}

// TestMonitorProfileTakeOver profiles the program as yaroze profile does on
// a console booted from Sony's disc: the clean monitor is uploaded in place
// of Sony's, and the program runs on Sony's library, whose functions are
// found from its code where the samples fell.
func TestMonitorProfileTakeOver(t *testing.T) {
	parallel(t)
	path := serialProgram(t, "profile")
	prog, err := serial.OpenProgram(path)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	var syms prof.Symbols
	program, err := prof.ProgramRegion(&syms, prog, path)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	monitor, err := serial.OpenMonitor(serialProgram(t, "monitor"), 115200)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	takeOver, err := serial.TakeOverMonitor(monitor)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	m, port, _ := sonyMonitor(t)
	m.SetDrawTime(true)
	h, err := gdbserver.StartHSS(t.Context(), port, prog, gdbserver.HSSOptions{
		Start:    gdbserver.StartAuto,
		TakeOver: takeOver,
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, true, h.Has("prof"))
	mem, err := h.ReadMemory(t.Context(), link.LibraryStart, 256)
	assert.NoError(t, err)
	assert.Equal(t, false, link.IsLibrary(mem), "the boot disc has Sony's library")
	library, err := prof.LibraryRegion(&syms, false)
	assert.NoError(t, err)
	p, err := prof.New(prof.Regions(program, library), prof.Period)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	calls := called{program: p.Regions[0], library: p.Regions[1], m: m}
	var total float64
	sampled(t, m, h, p, 4*emutest.Second, func() {
		before, pc := m.CPU.TotalCycles, m.CPU.PC
		if err := m.Machine.Step(); err != nil {
			t.Fatal(err)
		}
		total += float64(m.CPU.TotalCycles - before)
		calls.step(pc, m.CPU.TotalCycles-before)
	})
	assert.NoError(t, p.ScanLibrary(&syms, func(addr uint32, n int) ([]byte, error) {
		return h.ReadMemory(t.Context(), addr, n)
	}))
	// What the samples say of Sony's library stays out of the log: only
	// the program's own share and the report's form are looked at.
	b := p.Breakdown(&syms)
	var report bytes.Buffer
	p.Report(&report, &syms)
	assert.Equal(t, true, b.Samples > 3900 && b.Samples < 4100, "%v samples in four seconds", b.Samples)
	share := func(n float64) float64 { return 100 * n / b.Samples }
	work := share(b.Funcs["main.work"])
	assert.Equal(t, true, work > 20 && work < 35, "main.work: %.1f%% of the samples", work)
	assert.Equal(t, uint32(0), p.Stats.Outside, "samples outside every range")
	// The wait for the vertical blank is told from the rest of the library,
	// whichever of its routines the wait's loop is in.
	idle := share(b.Classes[prof.InIdle])
	assert.Equal(t, true, idle > 10 && idle < 60, "waiting for the vertical blank: %.1f%% of the samples", idle)
	// Every place in the library is in a function the scan found the end
	// of: none is a long way past an entry point.
	assert.Equal(t, false, regexp.MustCompile(`\+0x[0-9a-f]{4,}`).MatchString(report.String()), "a place far into a function")
	assert.Equal(t, true, strings.Contains(report.String(), "library 800"), "no function of the library named by its address")

	// The library's time is under the call the program made, whatever
	// routines of its own the library spent it in, and a wait for the GPU
	// is told from the rest by that.
	worst, _ := calls.compare(&syms, b, total)
	t.Logf("the calls' shares of the samples are within %.2f points of their shares of the cycles", worst)
	assert.Equal(t, true, worst < 2, "a call's share of the samples is %.1f points from its share of the cycles", worst)
	wait := share(b.Classes[prof.InGPUWait])
	assert.Equal(t, true, wait > 5, "waiting for the GPU: %.1f%% of the samples", wait)
}
