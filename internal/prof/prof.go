// Package prof makes a profile of a program running on a console from what
// the clean monitor's sampler counts (serial/monitor's prof.go): it lays
// out the tables of counts the sampler fills, and says where the samples
// fell, by what the program was doing and by function.
//
// A sample is a moment, a fixed time after the last, at which the sampler
// counted where the program was: in a bucket of a few instructions, for
// the program's code and the library's, or as a whole for the rest of
// memory. It also counted whether the GPU was busy. The share of the
// samples in a place is the share of the time the program spent there.
package prof

import (
	"context"
	"errors"
	"fmt"

	"go.chrisrx.dev/psx/serial"
)

// Where a profile's counts are kept on the console: the top 128K of its
// memory, which a program's stack starts at the top of otherwise. A
// profiled program has its stack below, from StackTop down.
const (
	BufferAddr = 0x801e0000
	BufferSize = 0x20000
	StackTop   = BufferAddr - 0x100
)

// callEntries is how many pairs of a place in the library and a call of
// the program's a profile counts (serial.ProfileCall), in a table at the
// end of the buffer: a program has some hundreds with samples.
const callEntries = 1024

// Period is the usual time between samples, in ticks of root counter 2:
// 33,760 cycles, about a thousand samples a second and seventeen a frame.
// It is not a round part of a frame, so the samples fall all over it.
const Period = 4219

// lateOver is the ticks late a sample is before it counts as late. One
// taken at once is some 6 late, the time the exception takes to get to it.
const lateOver = 16

// physical is the bits of an address that say where in memory it is, with
// the segment's left out.
const physical = 0x1fffffff

// A Kind is what a region of memory holds.
type Kind int

const (
	Program Kind = iota // the program's code
	Library             // the resident library's
	Monitor             // the monitor, which a program runs when it prints
	Kernel              // the kernel's, in RAM or in the BIOS
)

// A Region is a stretch of the console's memory that a profile counts
// samples in. A program's and a library's are counted in buckets of a few
// instructions, for their functions, and the others in buckets of 4K.
type Region struct {
	Kind Kind
	Addr uint32
	Size uint32
}

func (r Region) fine() bool { return r.Kind == Program || r.Kind == Library }

// The buckets' sizes, as shifts: a fine region's start at four instructions
// and grow to fit, and a coarse one's are 4K.
const (
	finestShift   = 4
	coarsestShift = 10
	coarseShift   = 12
)

// Plan lays out the counts of regions in the size bytes of the console's
// memory at buffer, a word for each bucket, and returns the ranges for the
// sampler, one for each region in order: an address is counted in the
// first that has it. The largest fine region's buckets are doubled until
// everything fits.
func Plan(regions []Region, buffer uint32, size int) ([]serial.ProfileRange, error) {
	if len(regions) > serial.MaxProfileRanges {
		return nil, fmt.Errorf("prof: %d regions, and the sampler counts in %d", len(regions), serial.MaxProfileRanges)
	}
	ranges := make([]serial.ProfileRange, len(regions))
	for i, r := range regions {
		ranges[i] = serial.ProfileRange{Addr: r.Addr & physical, Shift: coarseShift}
		if r.fine() {
			ranges[i].Shift = finestShift
		}
		switch r.Kind {
		case Program:
			ranges[i].Kind = serial.ProfileProgram
		case Library:
			ranges[i].Kind = serial.ProfileLibrary
		}
	}
	for {
		total, largest := 0, -1
		for i, r := range regions {
			ranges[i].Buckets = int((uint64(r.Size) + 1<<ranges[i].Shift - 1) >> ranges[i].Shift)
			total += ranges[i].Buckets
			if r.fine() && (largest < 0 || ranges[i].Buckets > ranges[largest].Buckets) {
				largest = i
			}
		}
		if 4*total <= size {
			break
		}
		if largest < 0 || ranges[largest].Shift >= coarsestShift {
			return nil, errors.New("prof: the program is too large for the profile's counts to fit")
		}
		ranges[largest].Shift++
	}
	at := buffer
	for i := range ranges {
		ranges[i].Counts = at
		at += 4 * uint32(ranges[i].Buckets)
	}
	return ranges, nil
}

// A Profile is what the sampler counted: the samples in each region's
// buckets, the counts beside them, and for the samples in the library, the
// calls of the program's they were under.
type Profile struct {
	// Period is the time between samples, in ticks of root counter 2.
	Period  uint32
	Regions []Region
	Ranges  []serial.ProfileRange
	Counts  [][]uint32
	Calls   []serial.ProfileCall
	Stats   serial.ProfileStats
}

// The table of calls, at the end of the buffer.
const (
	callsSize = callEntries * serial.ProfileCallSize
	callsAddr = BufferAddr + BufferSize - callsSize
)

// New returns a profile of regions, sampled every period ticks, with its
// counts laid out in the buffer.
func New(regions []Region, period uint32) (*Profile, error) {
	ranges, err := Plan(regions, BufferAddr, BufferSize-callsSize)
	if err != nil {
		return nil, err
	}
	return &Profile{Period: period, Regions: regions, Ranges: ranges}, nil
}

// Start starts the sampler on the program stopped in d, with nothing
// counted yet. The program is sampled once it goes on.
func (p *Profile) Start(ctx context.Context, d *serial.Debugger) error {
	return d.StartProfile(ctx, serial.ProfileConfig{
		Period:      p.Period,
		LateOver:    lateOver,
		Calls:       callsAddr,
		CallEntries: callEntries,
		Ranges:      p.Ranges,
	})
}

// Stop stops the sampler, with the program stopped in d, and reads what
// it counted since Start.
func (p *Profile) Stop(ctx context.Context, d *serial.Debugger) error {
	stats, err := d.StopProfile(ctx)
	if err != nil {
		return err
	}
	p.Stats = stats
	p.Counts = make([][]uint32, len(p.Ranges))
	for i, r := range p.Ranges {
		if p.Counts[i], err = d.ProfileCounts(ctx, i, r.Buckets); err != nil {
			return err
		}
	}
	p.Calls, err = d.ProfileCalls(ctx, callEntries)
	return err
}

// Cycles returns the CPU's cycles between samples.
func (p *Profile) Cycles() uint64 { return uint64(p.Period+1) * serial.ProfileTick }
