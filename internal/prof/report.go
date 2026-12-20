package prof

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.chrisrx.dev/psx/serial"
)

// A Class is what the program was doing at a sample.
type Class int

const (
	InProgram  Class = iota // the program's own code
	InGeometry              // code that works the GTE, the program's or the library's
	InLibrary               // the rest of the library
	InGPUWait               // the library waiting for the GPU to finish drawing
	InIdle                  // the library waiting for the vertical blank
	InHandlers              // an interrupt's handlers
	InKernel                // the kernel and the BIOS
	InMonitor               // the monitor
	InOther                 // anywhere else
	classes
)

var classNames = [classes]string{
	InProgram:  "the program",
	InGeometry: "geometry: code with GTE instructions",
	InLibrary:  "the library",
	InGPUWait:  "waiting for the GPU",
	InIdle:     "waiting for the vertical blank",
	InHandlers: "interrupt handlers",
	InKernel:   "the kernel and the BIOS",
	InMonitor:  "the monitor, printing down the cable",
	InOther:    "elsewhere",
}

// The library's functions that wait: for the vertical blank, which is the
// time a frame had to spare, and for the GPU, which is the time it could
// not keep up. Both libraries have VSync and DrawSync, and the rest are
// the clean one's own, which the two call.
var (
	idleFuncs    = []string{"VSync", "libps_vsync_wait", "libps_wait_blanks", "libps_vsync_field"}
	gpuWaitFuncs = []string{"DrawSync", "drainRest", "gpuWait", "imageWait", "packetRoomWait", "waitSent"}
)

// classOf is the class of a sample in a function of the program or the
// library, in a bucket that has GTE instructions or has none.
func classOf(kind Kind, fn string, gte bool) Class {
	if kind == Library {
		if c, ok := waitClass(fn); ok {
			return c
		}
	}
	switch {
	case gte:
		return InGeometry
	case kind == Library:
		return InLibrary
	}
	return InProgram
}

// waitClass is the class of a sample in one of the library's functions
// that wait, or under the program's call to one, and whether fn is one.
func waitClass(fn string) (Class, bool) {
	// The clean library's own functions are named with its package.
	name := fn[strings.LastIndexByte(fn, '.')+1:]
	switch {
	case slices.Contains(idleFuncs, name):
		return InIdle, true
	case slices.Contains(gpuWaitFuncs, name):
		return InGPUWait, true
	}
	return 0, false
}

// noCall is what the samples in the library with no call of the program's
// found are counted under, in Breakdown.Calls.
const noCall = "no call found"

// A Breakdown is where a profile's samples fell: how many in each class,
// in each function, by its name without its package's path, and in each
// bucket that has any. A bucket that two functions share is divided
// between them, so the counts are not whole.
//
// Calls is the samples in the library by the function the program had
// called, which they were under, and under noCall those with no call
// found. It is empty for a profile that counted no calls.
type Breakdown struct {
	Samples float64
	Classes [classes]float64
	Funcs   map[string]float64
	Calls   map[string]float64
	places  []row
}

type row struct {
	name    string
	samples float64
}

// Breakdown works out where p's samples fell, with what syms knows of the
// code.
func (p *Profile) Breakdown(syms *Symbols) *Breakdown {
	b := &Breakdown{
		Samples: float64(p.Stats.Samples),
		Funcs:   map[string]float64{},
		Calls:   map[string]float64{},
	}
	b.Classes[InHandlers] = float64(p.Stats.Handlers)
	b.Classes[InOther] = float64(p.Stats.Outside)
	// The calls the samples of each bucket of the library were under.
	under := map[uint32][]serial.ProfileCall{}
	for _, c := range p.Calls {
		under[c.Place] = append(under[c.Place], c)
	}
	for i, r := range p.Ranges {
		kind := p.Regions[i].Kind
		for bucket, count := range p.Counts[i] {
			if count == 0 {
				continue
			}
			n := float64(count)
			switch kind {
			case Monitor:
				b.Classes[InMonitor] += n
				continue
			case Kernel:
				b.Classes[InKernel] += n
				continue
			}
			addr, size := r.Addr+uint32(bucket)<<r.Shift, uint32(1)<<r.Shift
			// The samples that waited: under the program's call to one of
			// the library's functions that wait, whichever of the library's
			// routines they were in. The rest are of the class of the code
			// they were in.
			var waited [classes]float64
			if kind == Library && len(p.Calls) > 0 {
				found := 0.0
				for _, c := range under[addr] {
					name := syms.Callee(c.Site)
					b.Calls[name] += float64(c.Count)
					found += float64(c.Count)
					if class, ok := waitClass(name); ok {
						waited[class] += float64(c.Count)
					}
				}
				b.Calls[noCall] += n - found
			}
			rest := n
			for class, w := range waited {
				b.Classes[class] += w
				rest -= w
			}
			gte := syms.usesGTE(addr, size)
			parts := syms.split(addr, size)
			for _, part := range parts {
				// A routine made for one function is of that function's
				// class.
				b.Funcs[part.fn.label()] += n * part.share
				b.Classes[classOf(kind, cmp.Or(part.fn.from, part.fn.Name), gte)] += rest * part.share
			}
			if len(parts) == 0 {
				// Code with no function known: named by its address, a
				// page of 256 bytes at a time.
				b.Funcs[fmt.Sprintf("%08x", (addr|0x80000000)&^0xff)] += n
				b.Classes[classOf(kind, "", gte)] += rest
			}
			b.places = append(b.places, row{syms.where(addr, size), n})
		}
	}
	return b
}

// interrupts are the console's, by their bits in the interrupt registers.
var interrupts = [...]string{"the vertical blank", "the GPU", "the CD-ROM", "DMA", "root counter 0", "root counter 1", "root counter 2", "the controllers", "the serial port", "the SPU", "the light pen"}

// waiting names what the samples that went on to the kernel found waiting
// (serial.ProfileStats.Waiting).
func waiting(bits uint32) []string {
	var names []string
	for i, name := range interrupts {
		if bits&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	if bits&serial.ProfileHostByte != 0 {
		names = append(names, "a byte from the host")
	}
	return names
}

// The CPU's cycles in a second, and in a frame of each kind of picture.
const (
	cyclesPerSecond = 33868800
	frameNTSC       = 566205
	framePAL        = 680822
)

// How much of a report's lists is shown: rows down to a share of the
// samples, and no more than a number of them.
const (
	leastShare = 0.001
	mostFuncs  = 40
	mostPlaces = 16
)

// Report writes where the samples fell: what the program was doing, how
// busy the GPU was, and then the functions and the hottest places in the
// code, each with its share of the samples and what that comes to in
// cycles a frame.
func (p *Profile) Report(w io.Writer, syms *Symbols) {
	b := p.Breakdown(syms)
	if b.Samples == 0 {
		fmt.Fprintln(w, "no samples: the program ran too short a time, or with root counter 2's interrupt masked")
		return
	}
	frame, picture := float64(frameNTSC), "NTSC"
	if p.Stats.PAL {
		frame, picture = framePAL, "PAL"
	}
	line := func(r row) {
		fmt.Fprintf(w, "%5.1f%% %8.0f  %s\n", 100*r.samples/b.Samples, frame*r.samples/b.Samples, r.name)
	}
	seconds := b.Samples * float64(p.Cycles()) / cyclesPerSecond
	fmt.Fprintf(w, "%.0f samples in %.1f seconds, one every %d cycles (%s: %.0f cycles a frame)\n\n", b.Samples, seconds, p.Cycles(), picture, frame)
	fmt.Fprintln(w, "share   cycles  the time went to")
	for c, n := range b.Classes {
		if n > 0 {
			line(row{classNames[c], n})
		}
	}
	fmt.Fprintf(w, "\nThe GPU was busy at %.1f%% of the samples.\n", 100*float64(p.Stats.GPUBusy)/b.Samples)
	if p.Stats.Late > 0 {
		off := p.Stats.Late - min(p.Stats.Late, p.Stats.Handlers)
		fmt.Fprintf(w, "Interrupts were off at %.1f%% of the samples outside the handlers, which are counted where they\ncame back on. The longest wait for a sample was %d cycles.\n",
			100*float64(off)/b.Samples, p.Stats.LateMax*serial.ProfileTick)
	}

	if p.Stats.Busy > 0 {
		// The sampler's own count stops before the registers are loaded
		// back, and leaves out the instruction cache the program fills
		// again: on a console the whole cost measured twice that.
		cost := float64(p.Stats.Busy) * serial.ProfileTick / b.Samples
		fmt.Fprintf(w, "A sample took %.0f cycles by the sampler's own count, %.1f%% of the time, and about twice that in all.\n",
			cost, 100*cost/float64(p.Cycles()))
	}
	if passed := float64(p.Stats.Passed) / b.Samples; passed > 0.05 {
		fmt.Fprintf(w, "%.0f%% of the samples went on to the kernel with another interrupt waiting, which costs more: %s.\n",
			100*passed, strings.Join(waiting(p.Stats.Waiting), ", "))
	}

	funcs := make([]row, 0, len(b.Funcs))
	for name, n := range b.Funcs {
		funcs = append(funcs, row{name, n})
	}
	list := func(title string, rows []row, most int) {
		// The largest first, and those the same by name.
		slices.SortFunc(rows, func(x, y row) int {
			return cmp.Or(cmp.Compare(y.samples, x.samples), cmp.Compare(x.name, y.name))
		})
		fmt.Fprintf(w, "\nshare   cycles  %s\n", title)
		for i, r := range rows {
			if i >= most || r.samples < leastShare*b.Samples {
				break
			}
			line(r)
		}
	}
	list("function", funcs, mostFuncs)
	list("place", b.places, mostPlaces)
	if len(p.Calls) > 0 {
		calls := make([]row, 0, len(b.Calls))
		for name, n := range b.Calls {
			calls = append(calls, row{name, n})
		}
		list("in the library, under the program's call to", calls, mostFuncs)
	}
	if p.Stats.Dropped > 0 {
		fmt.Fprintf(w, "\n%d samples in the library had their call found and no room in the table of calls: they are under %q.\n", p.Stats.Dropped, noCall)
	}
}
