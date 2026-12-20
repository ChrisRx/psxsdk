package serial

import (
	"context"
	"encoding/binary"
	"fmt"
)

// The clean monitor's sampling profiler (serial/monitor's prof.go), which
// the host works through the remote debugger while the program is stopped:
// root counter 2 interrupts the program at a period, and each interrupt
// counts where the program was, in tables of counts in the console's
// memory, at addresses the host gives.

// HSSProf is the clean monitor's own packet for its profiler: its address
// says what it asks for. Sony's monitor doesn't know it.
const HSSProf = 33

// What an HSSProf packet asks for.
const (
	profStop  = 0
	profStart = 1
	profRead  = 2
	profCalls = 3
)

// ProfileTick is the CPU's cycles in a tick of root counter 2 as the
// profiler sets it, counting an eighth of the system clock.
const ProfileTick = 8

// MaxProfileRanges is how many ranges the monitor's profiler counts in.
const MaxProfileRanges = 6

// A ProfileRange is a range of addresses a profile counts samples in, in
// buckets of 1<<Shift bytes from Addr, and where on the console the
// counts are kept, a word for each bucket. Addr is a physical address,
// with the top three bits clear, so that code is counted the same through
// any of memory's segments.
//
// Kind says what the range is for the calls a profile counts
// (ProfileConfig.Calls): the program's code, where the calls are from, or
// the library's, where a sample has the program's call looked for.
type ProfileRange struct {
	Addr    uint32
	Shift   uint
	Buckets int
	Counts  uint32
	Kind    ProfileKind
}

// A ProfileKind is what a profile's range is, for the calls.
type ProfileKind uint32

const (
	ProfileLibrary ProfileKind = 1 << iota
	ProfileProgram
)

// ProfileCallSize is the bytes an entry of a profile's table of calls
// takes on the console.
const ProfileCallSize = 12

// A ProfileCall is the samples a profile counted at a place in the library
// under one of the program's calls: Place is the physical address of the
// bucket they were counted in, and Site the address of the call in the
// program, which the sampler found from the program's registers and stack.
type ProfileCall struct {
	Place uint32
	Site  uint32
	Count uint32
}

// Size returns the bytes of code r covers.
func (r ProfileRange) Size() uint32 { return uint32(r.Buckets) << r.Shift }

// A ProfileConfig is what a profile samples: every Period ticks of root
// counter 2, in Ranges, MaxProfileRanges at most. A sample taken more than
// LateOver ticks after the counter's interrupt counts as late.
//
// Calls is where on the console the table of calls is kept, CallEntries
// entries of ProfileCallSize bytes, a power of 2: with none, no calls are
// counted.
type ProfileConfig struct {
	Period      uint32
	LateOver    uint32
	Calls       uint32
	CallEntries int
	Ranges      []ProfileRange
}

// ProfileStats are a profile's counts beside the ranges' buckets: the
// samples taken, those that fell outside every range, and those that found
// the GPU busy, drawing or being sent an ordering table. A sample is taken
// only with interrupts on, so one due while they were off is late: Late is
// how many were later than the config's LateOver, and LateMax the ticks the
// latest was late by. A late sample after an interrupt the kernel took was
// due in that interrupt's handlers, and is counted in Handlers, in no
// bucket. PAL says the console's picture is PAL, with its longer frame.
//
// Busy is what the samples cost, as the sampler times itself: the ticks
// from each interrupt being taken to its sample being counted, added up,
// which leaves out the registers' restoring and the instruction cache the
// program has to fill again. Passed is the samples that went on to the
// kernel after, with another interrupt waiting, and Waiting which they
// were: the interrupts' bits in the interrupt registers, of all those
// samples together, with ProfileHostByte for a byte from the host. Dropped
// is the samples in the library whose call was found and the table of calls
// had no room for.
type ProfileStats struct {
	Samples  uint32
	Outside  uint32
	Handlers uint32
	GPUBusy  uint32
	Late     uint32
	LateMax  uint32
	PAL      bool
	Busy     uint32
	Passed   uint32
	Dropped  uint32
	Waiting  uint32
}

// ProfileHostByte is the bit of ProfileStats.Waiting for a byte from the
// host on the serial port, which the monitor looks at for a Control-C.
const ProfileHostByte = 1 << 31

// StartProfile starts the profiler on the stopped program, with every
// count at 0. Continue then lets the program run, sampled.
func (d *Debugger) StartProfile(ctx context.Context, cfg ProfileConfig) error {
	if len(cfg.Ranges) > MaxProfileRanges {
		return fmt.Errorf("serial: a profile has at most %d ranges", MaxProfileRanges)
	}
	if n := cfg.CallEntries; n&(n-1) != 0 {
		return fmt.Errorf("serial: a profile's table of calls has %d entries, not a power of 2", n)
	}
	var data []byte
	for _, v := range []uint32{cfg.Period, cfg.LateOver, cfg.Calls, uint32(cfg.CallEntries)} {
		data = append(data, word(v)...)
	}
	for _, r := range cfg.Ranges {
		for _, v := range []uint32{r.Addr, uint32(r.Shift) | uint32(r.Kind)<<8, uint32(r.Buckets), r.Counts} {
			data = append(data, word(v)...)
		}
	}
	if _, err := d.request(ctx, HSSPacket{Code: HSSProf, Addr: profStart, Data: data}); err != nil {
		return fmt.Errorf("serial: starting the profiler: %w", err)
	}
	return nil
}

// StopProfile stops the profiler, with the program stopped, and returns
// its counts. The ranges' counts stay where they are, for ProfileCounts.
func (d *Debugger) StopProfile(ctx context.Context) (ProfileStats, error) {
	r, err := d.request(ctx, HSSPacket{Code: HSSProf, Addr: profStop})
	if err != nil {
		return ProfileStats{}, fmt.Errorf("serial: stopping the profiler: %w", err)
	}
	if len(r.Data) < 44 {
		return ProfileStats{}, fmt.Errorf("serial: the profiler answered %d bytes for its counts", len(r.Data))
	}
	w := func(i int) uint32 { return binary.LittleEndian.Uint32(r.Data[4*i:]) }
	return ProfileStats{
		Samples:  w(0),
		Outside:  w(1),
		Handlers: w(2),
		GPUBusy:  w(3),
		Late:     w(4),
		LateMax:  w(5),
		PAL:      w(6)&gpustatPAL != 0,
		Busy:     w(7),
		Passed:   w(8),
		Dropped:  w(9),
		Waiting:  w(10),
	}, nil
}

// gpustatPAL is the bit of the GPU's status that says the picture is PAL.
const gpustatPAL = 1 << 20

// ProfileCounts reads the counts of the config's range numbered index,
// which has the given number of buckets. The monitor sends only the
// buckets that are not 0, which are few of them.
func (d *Debugger) ProfileCounts(ctx context.Context, index, buckets int) ([]uint32, error) {
	counts := make([]uint32, buckets)
	for next := 0; next < buckets; {
		r, err := d.request(ctx, HSSPacket{Code: HSSProf, Addr: profRead, Data: append(word(uint32(index)), word(uint32(next))...)})
		if err != nil {
			return nil, fmt.Errorf("serial: reading the profile: %w", err)
		}
		for i := 0; i+8 <= len(r.Data); i += 8 {
			b := binary.LittleEndian.Uint32(r.Data[i:])
			if int(b) >= buckets {
				return nil, fmt.Errorf("serial: the profiler answered bucket %d of %d", b, buckets)
			}
			counts[b] = binary.LittleEndian.Uint32(r.Data[i+4:])
		}
		if int(r.Addr) <= next {
			return nil, fmt.Errorf("serial: the profiler went back from bucket %d to %d", next, r.Addr)
		}
		next = int(r.Addr)
	}
	return counts, nil
}

// ProfileCalls reads the calls the profile counted, from its table of the
// given number of entries. The monitor sends only the entries with samples.
func (d *Debugger) ProfileCalls(ctx context.Context, entries int) ([]ProfileCall, error) {
	var calls []ProfileCall
	for next := 0; next < entries; {
		r, err := d.request(ctx, HSSPacket{Code: HSSProf, Addr: profCalls, Data: word(uint32(next))})
		if err != nil {
			return nil, fmt.Errorf("serial: reading the profile's calls: %w", err)
		}
		for i := 0; i+ProfileCallSize <= len(r.Data); i += ProfileCallSize {
			calls = append(calls, ProfileCall{
				Place: binary.LittleEndian.Uint32(r.Data[i:]),
				Site:  binary.LittleEndian.Uint32(r.Data[i+4:]),
				Count: binary.LittleEndian.Uint32(r.Data[i+8:]),
			})
		}
		if int(r.Addr) <= next {
			return nil, fmt.Errorf("serial: the profiler went back from call %d to %d", next, r.Addr)
		}
		next = int(r.Addr)
	}
	return calls, nil
}
