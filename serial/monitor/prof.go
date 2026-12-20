package main

import (
	"go.chrisrx.dev/psx/internal/volatile"
	"go.chrisrx.dev/psx/yaroze"
)

// prof: the sampling profiler, which the host works with hssProf packets
// while the program is stopped. Root counter 2 interrupts at a period the
// host gives, and at each interrupt the exception handler (installVector)
// has profSample count where the program was, in a table of counts the
// host gave the place of, in the program's own memory: the monitor has
// none to spare. The program runs on from where it was without the kernel
// seeing the interrupt, unless another waits with it.
//
// What is counted is where the program is when interrupts are on. With
// them off, in a critical section or one of the library's drawing calls,
// which clear the interrupt mask, the sample is taken when they come back
// on, at the instruction after, and how late it was says for how long. The
// counter starts again from 0 at its target, so its value at the sample is
// how long ago the interrupt was raised. A late sample after an interrupt
// the kernel took was due while that interrupt's handlers ran, a vertical
// blank's callback or the library's sound, and is counted as theirs, not
// as the program's where they interrupted it.
//
// A sample in the library is also counted with the call the program made
// that it is under, in a table of calls the host gave the place of too: a
// library's own routines, which several of its functions may call, say
// little of what the time was for, and the program's call says it. The
// call is found from the program's registers and its stack (caller).
//
// The profiler has root counter 2 to itself: a program that uses the
// counter's interrupt can't be profiled.

// What an hssProf packet asks for, in its address.
const (
	profStop  = 0 // stop sampling, and answer with the counts kept here
	profStart = 1 // start, with the period and the ranges in the data
	profRead  = 2 // a range's counts that are not 0, from a bucket on
	profCalls = 3 // the calls counted, from an entry of their table on
)

// profRanges is how many ranges of addresses the samples are counted in.
const profRanges = 6

// A profRange is a range of the program's addresses and where its counts
// are: a word for each bucket of 1<<shift bytes from lo, n of them. lo is
// the physical address, the one with its top three bits clear. kind is what
// the host said of the range beside its shift, in the same word from bit 8.
type profRange struct {
	lo     uint32
	shift  uint32
	n      uint32
	counts uint32
	kind   uint32
}

// What a range is, for the calls: the library's, where a sample has the
// program's call looked for, or the program's, where the calls are from.
const (
	profLibrary = 1 << 0
	profProgram = 1 << 1
)

// The table of calls is entries of three words, a place in the library,
// where in the program the call it was under is, and the samples counted
// there under that call, found by the two's hash. An entry with no samples
// is free. A pair that finds no entry in profProbes tries is dropped.
const (
	profCallSize = 12
	profProbes   = 8
)

// profStackWords is how far up the program's stack a call's return address
// is looked for.
const profStackWords = 48

// The console's memory a stack can be in, in physical addresses.
const (
	ramLow = 0x10000
	ramTop = 0x200000
)

// profiler is the sampler's settings and what it counts beside the ranges'
// buckets: the samples, those outside every range, those taken in an
// interrupt's handlers, those that found the GPU busy, and how late they
// were, in the counter's ticks, which are 8 cycles: how many were later
// than lateOver, and the latest. It also counts what it costs: the ticks
// from the counter's interrupt being taken to profSample's end, over all
// the samples, and the samples that were passed on to the kernel after.
// dropped is the calls the table had no room for, and waiting the
// interrupts the samples passed on found waiting, as their bits in the
// interrupt registers, with profHostByte for a byte from the host.
type profiler struct {
	ranges   [profRanges]profRange
	lateOver uint32
	every    uint32 // the counter's period, in its ticks

	// The table of calls, with callsMask one less than its entries: none
	// with callsMask 0. The calls are from the program's code, where a
	// call's return address is one of the span from from.
	calls, callsMask uint32
	from, span       uint32

	samples  uint32
	outside  uint32
	handlers uint32
	gpuBusy  uint32
	late     uint32
	lateMax  uint32
	busy     uint32
	passed   uint32
	dropped  uint32
	waiting  uint32 // what the samples passed on found waiting

	// The counter's mode and target before the profiler took it.
	mode, target uint32
}

var prof profiler

// sampling says whether the sampler is running, which the exception
// handler reads. It starts as a value so that it is in .data, which the
// monitor's startup leaves alone: a program that returns to the monitor
// while it is sampled leaves the counter interrupting, and main stops it.
var sampling uint32 = samplingOff

const (
	samplingOff = 1
	samplingOn  = 2
)

// profRegs is where the exception handler saves the program's registers
// for a sample, laid out as dbgRegs is, and profStack the stack profSample
// runs on. The handler puts root counter 2 as it found it in the place of
// the register dbgRegs has none for.
var (
	profRegs  [38]uint32
	profStack [256]uint32
)

const profLate = 35

// profHostByte is the bit of profiler.waiting for a byte from the host.
const profHostByte = 1 << 31

// profHandled is set by the exception handler when it sends an interrupt
// on to the kernel, and cleared by each sample.
var profHandled uint32

// Root counter 2's mode and target, and the two registers that say the GPU
// is busy: the DMA channel that sends it an ordering table, and its status.
// The interrupt controller's are in hardware.go.
var (
	timer2Count  = (*uint32)(yaroze.Pointer(0x1f801120))
	timer2Mode   = (*uint32)(yaroze.Pointer(0x1f801124))
	timer2Target = (*uint32)(yaroze.Pointer(0x1f801128))
	gpuDMA       = (*uint32)(yaroze.Pointer(0x1f8010a8))
	gpuStatus    = (*uint32)(yaroze.Pointer(0x1f801814))
)

const (
	// irqTimer2 is root counter 2's bit in the interrupt registers.
	irqTimer2 = 1 << 6

	// timer2Sampling is the counter's mode while it samples: counting the
	// system clock's eighth, back to 0 at the target, with an interrupt
	// there each time.
	timer2Sampling = 2<<8 | 1<<6 | 1<<4 | 1<<3

	gpuDMABusy  = 1 << 24 // the channel is sending
	gpuCmdReady = 1 << 26 // the GPU is ready for a command
)

// gteCommand reports whether an instruction is a GTE command.
func gteCommand(insn uint32) bool { return insn&0xfe000000 == 0x4a000000 }

// profSample takes a sample. The exception handler calls it at counter 2's
// interrupt, on profStack, with the program's registers in profRegs and
// interrupts off, and goes back to the program where profRegs says once it
// returns 0. It returns 1 when there is more for the handler to do: another
// interrupt for the kernel, or a byte from the host to look at.
func profSample() uint32 {
	late := profRegs[profLate] & 0xffff
	p := &prof
	epc := profRegs[dbgEPC]
	pc := epc & 0x1fffffff

	handled := volatile.LoadUint32(&profHandled) != 0
	volatile.StoreUint32(&profHandled, 0)
	p.samples++
	p.lateMax = max(p.lateMax, late)
	if late > p.lateOver {
		p.late++
	}
	if volatile.LoadUint32(gpuDMA)&gpuDMABusy != 0 || volatile.LoadUint32(gpuStatus)&gpuCmdReady == 0 {
		p.gpuBusy++
	}
	if late > p.lateOver && handled {
		p.handlers++
	} else if r, place := p.count(pc); r == nil {
		p.outside++
	} else if r.kind&profLibrary != 0 && p.callsMask != 0 {
		if site := p.caller(); site != 0 {
			p.under(place, site)
		}
	}

	volatile.StoreUint32(irqStat, ^uint32(irqTimer2))
	// A GTE command that an interrupt lands on has run all the same, and
	// running it again would count it twice: the kernel's handler goes
	// back to the instruction after, and so does this.
	if gteCommand(load(epc, 4)) {
		profRegs[dbgEPC] = epc + 4
	}
	more := uint32(0)
	waiting := volatile.LoadUint32(irqStat) & volatile.LoadUint32(irqMask) & 0x7ff
	if isWatching() && stat()&statRXReady != 0 {
		waiting |= profHostByte
	}
	if waiting != 0 {
		more = 1
		p.passed++
		p.waiting |= waiting
	}
	// What the sample cost so far, by the counter, which has gone back to 0
	// since if it reads less than it did.
	now := volatile.LoadUint32(timer2Count) & 0xffff
	if now < late {
		now += p.every
	}
	p.busy += now - late
	return more
}

// count counts a sample at pc in the range that has it, and returns the
// range and where the bucket it counted in starts, or no range if none has
// pc.
func (p *profiler) count(pc uint32) (*profRange, uint32) {
	for i := range p.ranges {
		r := &p.ranges[i]
		if pc < r.lo {
			continue
		}
		if b := (pc - r.lo) >> r.shift; b < r.n {
			*(*uint32)(yaroze.Pointer(uintptr(r.counts + 4*b)))++
			return r, r.lo + b<<r.shift
		}
	}
	return nil, 0
}

// caller returns where in the program the call is that the sample is
// under, the program having been in the library, or 0 if it finds none. A
// routine the program called itself, that has called nothing yet or is
// about to return, has the call's return address in ra. Otherwise it is on
// the stack, where the library's function that the program called put it,
// above whatever the routines under that one keep there: the first word up
// from sp that is an address in the program just after a call.
//
// A word a routine left on the stack before, in room a later one has not
// written to, can be such an address too, of a call that is over. So what
// this finds is not certain.
func (p *profiler) caller() uint32 {
	if ra := profRegs[31]; p.returnsTo(ra) {
		return ra - 8
	}
	sp := profRegs[29] & 0x1fffffff
	if sp&3 != 0 || sp < ramLow || sp >= ramTop {
		return 0
	}
	for at, end := sp, min(sp+4*profStackWords, ramTop); at < end; at += 4 {
		// Few of the words are addresses in the program at all.
		if w := load(at|0x80000000, 4); w&0x1fffffff-p.from < p.span && p.returnsTo(w) {
			return w - 8
		}
	}
	return 0
}

// returnsTo reports whether a is where a call in the program returns to:
// an address in the program's code, two instructions after a jal or a jalr.
func (p *profiler) returnsTo(a uint32) bool {
	pa := a & 0x1fffffff
	if a&3 != 0 || pa-p.from >= p.span {
		return false
	}
	// In one of the three segments memory is seen through.
	if seg := a >> 29; seg != 4 && seg != 0 && seg != 5 {
		return false
	}
	insn := load((pa-8)|0x80000000, 4)
	return insn>>26 == 3 || insn&0xfc00003f == 9
}

// under counts a sample at place under the program's call at site, in the
// table of calls.
func (p *profiler) under(place, site uint32) {
	h := place>>4 ^ site>>2 ^ site>>10
	for i := uint32(0); i < profProbes; i++ {
		e := p.calls + profCallSize*((h+i)&p.callsMask)
		switch n := load(e+8, 4); {
		case n == 0:
			store(e, 4, place)
			store(e+4, 4, site)
			store(e+8, 4, 1)
			return
		case load(e, 4) == place && load(e+4, 4) == site:
			store(e+8, 4, n+1)
			return
		}
	}
	p.dropped++
}

// profRequest answers an hssProf packet.
func profRequest(op uint32, data []byte) {
	switch op {
	case profStart:
		if !profBegin(data) {
			hssPut(hssUnimp, 0, nil)
			return
		}
		hssPut(hssOK, 0, nil)
	case profStop:
		profEnd()
		p := &prof
		// The GPU's status goes with the counts: it says whether the
		// picture is PAL, and so how long a frame is.
		for i, v := range [...]uint32{p.samples, p.outside, p.handlers, p.gpuBusy, p.late, p.lateMax, volatile.LoadUint32(gpuStatus), p.busy, p.passed, p.dropped, p.waiting} {
			putWord(sendData[4*i:], v)
		}
		hssPut(hssOK, 0, sendData[:44])
	case profRead:
		if len(data) < 8 || getWord(data) >= profRanges {
			hssPut(hssUnimp, 0, nil)
			return
		}
		next, n := profCounts(&prof.ranges[getWord(data)], getWord(data[4:]))
		hssPut(hssOK, next, sendData[:n])
	case profCalls:
		if len(data) < 4 {
			hssPut(hssUnimp, 0, nil)
			return
		}
		next, n := profCalled(&prof, getWord(data))
		hssPut(hssOK, next, sendData[:n])
	default:
		hssPut(hssUnimp, 0, nil)
	}
}

// profBegin starts the sampler as a profStart packet's data says: the
// counter's period in its ticks, the lateness to count samples over, where
// the table of calls is and how many entries it has, a power of 2 or none,
// and then the ranges, four words each as profRange has them, with what
// kind each is above its shift. The counts start at 0. It reports whether
// the data was right.
func profBegin(data []byte) bool {
	n := (len(data) - 16) / 16
	if len(data) < 16 || len(data) != 16+16*n || n > profRanges {
		return false
	}
	entries := getWord(data[12:])
	if entries&(entries-1) != 0 {
		return false
	}
	profEnd()
	p := &prof
	*p = profiler{
		lateOver: getWord(data[4:]),
		every:    getWord(data) + 1,
		calls:    getWord(data[8:]),
	}
	for i := range n {
		d := data[16+16*i:]
		r := &p.ranges[i]
		r.lo, r.shift, r.n, r.counts = getWord(d), getWord(d[4:])&0xff, getWord(d[8:]), getWord(d[12:])
		r.kind = getWord(d[4:]) >> 8
		for b := range r.n {
			store(r.counts+4*b, 4, 0)
		}
		if r.kind&profProgram != 0 && entries != 0 {
			// From after the first call there could be to the code's end.
			p.from, p.span, p.callsMask = r.lo+8, r.n<<r.shift-7, entries-1
		}
	}
	for at := p.calls; at < p.calls+profCallSize*entries; at += 4 {
		store(at, 4, 0)
	}
	p.mode = volatile.LoadUint32(timer2Mode)
	p.target = volatile.LoadUint32(timer2Target)
	volatile.StoreUint32(timer2Target, getWord(data))
	volatile.StoreUint32(timer2Mode, timer2Sampling)
	volatile.StoreUint32(irqStat, ^uint32(irqTimer2))
	volatile.StoreUint32(irqMask, volatile.LoadUint32(irqMask)|irqTimer2)
	volatile.StoreUint32(&sampling, samplingOn)
	return true
}

// profResume starts the counter's period again as the program goes on
// from a stop, so that the time it was stopped for makes no sample late.
func profResume() {
	if volatile.LoadUint32(&sampling) != samplingOn {
		return
	}
	volatile.StoreUint32(timer2Mode, timer2Sampling)
	volatile.StoreUint32(irqStat, ^uint32(irqTimer2))
}

// profEnd stops the sampler, if it is running, and gives the counter back
// as it was.
func profEnd() {
	if volatile.LoadUint32(&sampling) != samplingOn {
		return
	}
	volatile.StoreUint32(&sampling, samplingOff)
	volatile.StoreUint32(irqMask, volatile.LoadUint32(irqMask)&^irqTimer2)
	volatile.StoreUint32(timer2Target, prof.target)
	volatile.StoreUint32(timer2Mode, prof.mode)
	volatile.StoreUint32(irqStat, ^uint32(irqTimer2))
}

// profCounts puts r's counts that are not 0 into sendData, from bucket
// start on, each as two words, the bucket and its count, and returns the
// bucket to go on from, which is r.n when there are no more, and how many
// bytes it put.
func profCounts(r *profRange, start uint32) (next uint32, n int) {
	for b := start; b < r.n; b++ {
		c := load(r.counts+4*b, 4)
		if c == 0 {
			continue
		}
		if n+8 > len(sendData) {
			return b, n
		}
		putWord(sendData[n:], b)
		putWord(sendData[n+4:], c)
		n += 8
	}
	return r.n, n
}

// profCalled puts the table of calls' entries that have samples into
// sendData, from entry start on, each as its three words, and returns the
// entry to go on from, which is one past the last when there are no more,
// and how many bytes it put.
func profCalled(p *profiler, start uint32) (next uint32, n int) {
	entries := p.callsMask + 1
	if p.callsMask == 0 {
		entries = 0
	}
	for i := start; i < entries; i++ {
		e := p.calls + profCallSize*i
		if load(e+8, 4) == 0 {
			continue
		}
		if n+profCallSize > len(sendData) {
			return i, n
		}
		for w := uint32(0); w < profCallSize; w += 4 {
			putWord(sendData[n+int(w):], load(e+w, 4))
		}
		n += profCallSize
	}
	return entries, n
}
