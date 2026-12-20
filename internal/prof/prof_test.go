package prof

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"go.chrisrx.dev/x/assert"

	"go.chrisrx.dev/psx/link"
	"go.chrisrx.dev/psx/serial"
)

func TestPlan(t *testing.T) {
	regions := []Region{
		{Kind: Program, Addr: 0x80090000, Size: 0x1004},
		{Kind: Library, Addr: 0x80010000, Size: 0x38000},
		{Kind: Kernel, Addr: 0xbfc00000, Size: 0x80000},
	}
	ranges, err := Plan(regions, BufferAddr, BufferSize)
	assert.NoError(t, err)
	assert.Equal(t, []serial.ProfileRange{
		{Addr: 0x00090000, Shift: 4, Buckets: 0x101, Counts: 0x801e0000, Kind: serial.ProfileProgram},
		{Addr: 0x00010000, Shift: 4, Buckets: 0x3800, Counts: 0x801e0404, Kind: serial.ProfileLibrary},
		{Addr: 0x1fc00000, Shift: 12, Buckets: 0x80, Counts: 0x801ee404},
	}, ranges)

	// With less room, the largest of the program and the library has its
	// buckets doubled until the counts fit.
	ranges, err = Plan(regions, BufferAddr, 0x4000)
	assert.NoError(t, err)
	assert.Equal(t, []uint{4, 6, 12}, []uint{ranges[0].Shift, ranges[1].Shift, ranges[2].Shift})
	words := 0
	for _, r := range ranges {
		words += r.Buckets
	}
	assert.Equal(t, true, 4*words <= 0x4000)

	_, err = Plan(regions, BufferAddr, 0x100)
	assert.Equal(t, true, err != nil)
	_, err = Plan(make([]Region, serial.MaxProfileRanges+1), BufferAddr, BufferSize)
	assert.Equal(t, true, err != nil)
}

// symbols are two functions with padding between them, and a third that
// has no size, as a library's entry point has in a program's ELF.
func symbols() *Symbols {
	var s Symbols
	s.AddFuncs(
		Func{Name: "main.update", Addr: 0x80090000, Size: 0x34},
		Func{Name: "go.chrisrx.dev/psx/yaroze.(*Screen).Flip", Addr: 0x8009003c, Size: 0x100},
		Func{Name: "VSync", Addr: 0x80010000},
		Func{Name: "DrawSync", Addr: 0x80010200},
		// What the linker left out, at an address near 0.
		Func{Name: "gone", Addr: 0x10040, Size: 0x40},
	)
	return &s
}

func TestSplit(t *testing.T) {
	s := symbols()
	names := func(parts []part) string {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(short(p.fn.Name))
			b.WriteString(map[bool]string{true: " ", false: "? "}[p.share > 0])
		}
		return strings.TrimSpace(b.String())
	}
	assert.Equal(t, "main.update", names(s.split(0x90010, 16)))

	// A bucket two functions share is divided by the bytes each has in
	// it, the padding between them left out.
	parts := s.split(0x90030, 32)
	assert.Equal(t, "main.update yaroze.(*Screen).Flip", names(parts))
	assert.Equal(t, 4.0/24, parts[0].share)
	assert.Equal(t, 20.0/24, parts[1].share)

	assert.Equal(t, 0, len(s.split(0x90140, 16)), "past the last function")
	// A function with no size runs to the next.
	assert.Equal(t, "VSync", names(s.split(0x101f0, 16)))
	assert.Equal(t, "DrawSync", names(s.split(0x10200, 16)))
}

func TestWhere(t *testing.T) {
	s := symbols()
	s.lines = []line{{0x9003c, "screen.go", 12}, {0x90050, "screen.go", 14}}
	assert.Equal(t, "main.update+0x10", s.where(0x90010, 16))
	assert.Equal(t, "yaroze.(*Screen).Flip+0x14  screen.go:14", s.where(0x90050, 16))
	// A bucket that starts before the function most of it is in.
	assert.Equal(t, "yaroze.(*Screen).Flip+0x0  screen.go:12", s.where(0x90030, 32))
	assert.Equal(t, "80090200", s.where(0x90200, 16))
}

func TestUsesGTE(t *testing.T) {
	var s Symbols
	// addiu, nop, RTPS, nop; then mfc2, lwc2, swc2, jr.
	code := []uint32{0x27bdffe8, 0, 0x4a180001, 0, 0x48021800, 0xc8810000, 0xe8810000, 0x03e00008}
	var data []byte
	for _, w := range code {
		data = append(data, byte(w), byte(w>>8), byte(w>>16), byte(w>>24))
	}
	s.AddCode(0x80090000, data)
	for addr, want := range map[uint32]bool{
		0x90000: false,
		0x90004: false,
		0x90008: true,
		0x9000c: false,
		0x90010: true,
		0x90014: true,
		0x90018: true,
		0x9001c: false,
		0x90020: false,
	} {
		assert.Equal(t, want, s.usesGTE(addr, 4), "%x", addr)
	}
	assert.Equal(t, true, s.usesGTE(0x90000, 16))
	assert.Equal(t, false, s.usesGTE(0x80000, 16))
}

func TestShort(t *testing.T) {
	for name, want := range map[string]string{
		"main.update": "main.update",
		"VSync":       "VSync",
		"go.chrisrx.dev/psx/internal/libps.drain":    "libps.drain",
		"(*go.chrisrx.dev/psx/yaroze.Screen).Flip":   "(*yaroze.Screen).Flip",
		"go.chrisrx.dev/psx/yaroze.(*Screen).Flip":   "yaroze.(*Screen).Flip",
		"go.chrisrx.dev/x/slices.Map[example.com/a]": "slices.Map[example.com/a]",
	} {
		assert.Equal(t, want, short(name))
	}
}

func TestClassOf(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		fn   string
		gte  bool
		want Class
	}{
		{Program, "main.update", false, InProgram},
		{Program, "main.transform", true, InGeometry},
		// A program's own function of the name is no wait.
		{Program, "main.VSync", false, InProgram},
		{Library, "GsSortObject4", false, InLibrary},
		{Library, "RotTransPers", true, InGeometry},
		{Library, "VSync", false, InIdle},
		{Library, "libps_wait_blanks", false, InIdle},
		{Library, "DrawSync", false, InGPUWait},
		{Library, "go.chrisrx.dev/psx/internal/libps.drainRest", false, InGPUWait},
		{Library, "", false, InLibrary},
	} {
		assert.Equal(t, c.want, classOf(c.kind, c.fn, c.gte), "%s", c.fn)
	}
}

// TestWaitFuncs checks that the clean library still has the functions a
// profile takes for its waits: one renamed would be counted as the
// library's own work.
func TestWaitFuncs(t *testing.T) {
	funcs, err := link.LibraryFuncs()
	assert.NoError(t, err)
	if len(funcs) == 0 {
		t.Skip("no table of the library's functions")
	}
	has := map[string]bool{}
	for _, f := range funcs {
		has[f.Name[strings.LastIndexByte(f.Name, '.')+1:]] = true
	}
	for _, name := range append(append([]string{}, idleFuncs...), gpuWaitFuncs...) {
		assert.Equal(t, true, has[name], "the library has no %s", name)
	}
}

func TestReport(t *testing.T) {
	s := symbols()
	s.lines = []line{{0x90000, "main.go", 20}}
	// main.update has an RTPS at its eighth instruction.
	code := make([]byte, 0x34)
	copy(code[0x1c:], []byte{0x01, 0x00, 0x18, 0x4a})
	s.AddCode(0x80090000, code)
	regions := Regions(Region{Kind: Program, Addr: 0x80090000, Size: 0x140}, Region{Kind: Library, Addr: 0x80010000, Size: 0x400})
	p, err := New(regions, Period)
	assert.NoError(t, err)
	p.Counts = make([][]uint32, len(p.Ranges))
	for i, r := range p.Ranges {
		p.Counts[i] = make([]uint32, r.Buckets)
	}
	p.Counts[0][0] = 300    // main.update
	p.Counts[0][1] = 100    // main.update, by its RTPS
	p.Counts[0][3] = 30     // main.update and Flip, half each
	p.Counts[0][8] = 170    // Flip
	p.Counts[1][2] = 250    // VSync
	p.Counts[1][0x20] = 100 // DrawSync
	p.Counts[2][1] = 5      // the monitor
	p.Counts[4][3] = 5      // the BIOS
	p.Stats = serial.ProfileStats{
		Samples:  1000,
		Outside:  15,
		Handlers: 25,
		GPUBusy:  640,
		Late:     27,
		LateMax:  1770,
		Busy:     62500,
	}

	b := p.Breakdown(s)
	assert.Equal(t, 415.0, b.Funcs["main.update"])
	assert.Equal(t, 185.0, b.Funcs["yaroze.(*Screen).Flip"])
	assert.Equal(t, 500.0, b.Classes[InProgram])
	assert.Equal(t, 100.0, b.Classes[InGeometry])
	sum := 0.0
	for _, n := range b.Classes {
		sum += n
	}
	assert.Equal(t, b.Samples, sum, "every sample is in a class")

	var out bytes.Buffer
	p.Report(&out, s)
	assert.Equal(t, `1000 samples in 1.0 seconds, one every 33760 cycles (NTSC: 566205 cycles a frame)

share   cycles  the time went to
 50.0%   283102  the program
 10.0%    56620  geometry: code with GTE instructions
 10.0%    56620  waiting for the GPU
 25.0%   141551  waiting for the vertical blank
  2.5%    14155  interrupt handlers
  0.5%     2831  the kernel and the BIOS
  0.5%     2831  the monitor, printing down the cable
  1.5%     8493  elsewhere

The GPU was busy at 64.0% of the samples.
Interrupts were off at 0.2% of the samples outside the handlers, which are counted where they
came back on. The longest wait for a sample was 14160 cycles.
A sample took 500 cycles by the sampler's own count, 1.5% of the time, and about twice that in all.

share   cycles  function
 41.5%   234975  main.update
 25.0%   141551  VSync
 18.5%   104748  yaroze.(*Screen).Flip
 10.0%    56620  DrawSync

share   cycles  place
 30.0%   169862  main.update+0x0  main.go:20
 25.0%   141551  VSync+0x20
 17.0%    96255  yaroze.(*Screen).Flip+0x44
 10.0%    56620  DrawSync+0x0
 10.0%    56620  main.update+0x10  main.go:20
  3.0%    16986  main.update+0x30  main.go:20
`, out.String())

	p.Stats = serial.ProfileStats{}
	out.Reset()
	p.Report(&out, s)
	assert.Equal(t, true, strings.HasPrefix(out.String(), "no samples"), out.String())
}

// TestCalls counts the library's samples by the call of the program's they
// were under: a routine the library keeps to itself, which more than one
// of its functions calls, waits when the program called one that waits.
func TestCalls(t *testing.T) {
	s := symbols()
	s.AddFuncs(Func{
		Name:  "library 80010300",
		Addr:  0x80010300,
		Size:  0x40,
		found: true,
	})
	// main.update calls VSync, DrawSync and a place with no name, and then
	// through a register.
	code := make([]byte, 0x34)
	for at, insn := range map[int]uint32{
		0x00: 0x0c000000 | 0x80010000&0x0fffffff>>2,
		0x08: 0x0c000000 | 0x80010200&0x0fffffff>>2,
		0x10: 0x0c000000 | 0x80010380&0x0fffffff>>2,
		0x18: 0x0040f809, // jalr v0
	} {
		binary.LittleEndian.PutUint32(code[at:], insn)
	}
	s.AddCode(0x80090000, code)
	assert.Equal(t, "VSync", s.Callee(0x80090000))
	assert.Equal(t, "DrawSync", s.Callee(0x80090008))
	assert.Equal(t, "80010380", s.Callee(0x80090010))
	assert.Equal(t, "a call at main.update+0x18", s.Callee(0x80090018))

	regions := Regions(Region{Kind: Program, Addr: 0x80090000, Size: 0x140}, Region{Kind: Library, Addr: 0x80010000, Size: 0x400})
	p, err := New(regions, Period)
	assert.NoError(t, err)
	p.Counts = make([][]uint32, len(p.Ranges))
	for i, r := range p.Ranges {
		p.Counts[i] = make([]uint32, r.Buckets)
	}
	p.Counts[1][0] = 50     // VSync
	p.Counts[1][0x30] = 100 // the library's routine
	p.Counts[1][0x31] = 5
	p.Calls = []serial.ProfileCall{
		{Place: 0x10000, Site: 0x80090000, Count: 50},
		{Place: 0x10300, Site: 0x80090008, Count: 60},
		{Place: 0x10300, Site: 0x80090000, Count: 30},
		{Place: 0x10310, Site: 0x80090018, Count: 5},
	}
	p.Stats = serial.ProfileStats{Samples: 155}

	b := p.Breakdown(s)
	assert.Equal(t, 60.0, b.Classes[InGPUWait])
	assert.Equal(t, 80.0, b.Classes[InIdle])
	assert.Equal(t, 15.0, b.Classes[InLibrary])
	assert.Equal(t, map[string]float64{
		"VSync":                      80,
		"DrawSync":                   60,
		"a call at main.update+0x18": 5,
		noCall:                       10,
	}, b.Calls)
	assert.Equal(t, 105.0, b.Funcs["library 80010300"])

	var out bytes.Buffer
	p.Report(&out, s)
	assert.Equal(t, true, strings.HasSuffix(out.String(), `
share   cycles  in the library, under the program's call to
 51.6%   292235  VSync
 38.7%   219176  DrawSync
  6.5%    36529  no call found
  3.2%    18265  a call at main.update+0x18
`), out.String())
}
