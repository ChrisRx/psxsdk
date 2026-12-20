package main

import (
	"go.chrisrx.dev/psx/internal/volatile"
	"go.chrisrx.dev/psx/yaroze"
)

// rdb: the remote debugger, which the Net Yaroze's gdb drives with its
// "target hss", over the serial line, in HSS packets: a 12-byte header,
// the magic "HSs", a code, an address, a length and a checksum, all
// little-endian, then the data, padded to an even length. Each packet but
// an ACK or NAK is answered with one. It was written from the protocol as
// gdb speaks it, and what the boot disc's debugger is seen to answer.

// The codes of HSS packets.
const (
	hssAck    = 0
	hssNak    = 1
	hssOK     = 2
	hssNG     = 3
	hssRdReg  = 4
	hssWrReg  = 5
	hssRdMem  = 6
	hssWrMem  = 7
	hssCont   = 8
	hssStep   = 9
	hssSignal = 10
	hssQuery  = 11
	hssSend   = 12
	hssUnimp  = 13

	// hssWatch is the clean monitor's own: it sets the CPU's data
	// breakpoint (setDataBreak), on the address, with the mask and what
	// it stops for in the data, or clears it, for none. Sony's monitor
	// answers it as one it doesn't know.
	hssWatch = 32

	// hssProf is the clean monitor's own too: it works the sampling
	// profiler (prof.go), as its address says.
	hssProf = 33
)

// What hssWatch's data says the breakpoint stops for.
const (
	watchRead  = 1
	watchWrite = 2
)

// hssMax is the most data a packet carries.
const hssMax = 1500

// The stopped program's registers, as HSS numbers them: the general
// registers, then sr, lo, hi, a gap, the cause register and epc. The
// exception handler saves them here, and the resume code loads them back,
// both in hook_yaroze.go, at these offsets.
const (
	dbgSR    = 32
	dbgLO    = 33
	dbgHI    = 34
	dbgCause = 36
	dbgEPC   = 37
)

var dbgRegs [38]uint32

// The signal the program last stopped for, in gdb's numbers, and whether
// the debugger has the line, so that what the program prints goes to the
// host in SEND packets.
var (
	dbgSignal uint32
	debugging bool
)

// dbgStack is the stack the debugger runs on when the program stops.
var dbgStack [1024]uint32

// running says a program is running, started by go or sent on by the
// debugger, so that what stops next is the program. Without it, a fault is
// the monitor's own, in a command at its prompt or in the debugger's
// answering of the host (monitorFault). It is in .bss, which the monitor's
// startup clears when it starts again after a program.
var running uint32

// monitorStack is where the monitor's stack starts from, as run has it.
const monitorStack = 0x80090000 - 16

// stepBreaks are the breakpoints a step plants, at the instructions the
// one stepped can go on to, and what they replace.
var stepBreaks [2]struct {
	addr, orig uint32
	set        bool
}

// breakInsn is break 5, gdb's breakpoint.
const breakInsn = 0x0005000d

// rdb starts the remote debugger: with the stored registers, stopped, for a
// trap, as if at a breakpoint before the program's first instruction.
func rdb() {
	con.setState(stateRDB)
	line.puts("Loading Remote Debugger [monitor]...done.\r\nExec Remote Debugger (epc:")
	line.putHex(funcAddr(debugLoop))
	line.puts(")\r\n")
	for r := 1; r < 32; r++ {
		dbgRegs[r] = regs[r]
	}
	dbgRegs[dbgLO], dbgRegs[dbgHI] = regs[regLO], regs[regHI]
	// Interrupts stay off until the program runs, when the resume code's
	// rfe takes IEp, set here, into IEc.
	dbgRegs[dbgSR] = currentSR()&^0xf | 0x4
	dbgRegs[dbgCause] = 9 << 2 // a break
	dbgRegs[dbgEPC] = regs[regEPC]
	dbgSignal = 5
	setWatching(0)
	installVector()
	debugging = true
	debugLoop()
}

// debugStopped is where the exception handler goes when the program stops,
// on dbgStack: it takes out a step's breakpoints, tells the host why the
// program stopped, and waits for the host again.
func debugStopped() {
	if volatile.LoadUint32(&running) == 0 {
		monitorFault()
	}
	volatile.StoreUint32(&running, 0)
	for i := range stepBreaks {
		if b := &stepBreaks[i]; b.set {
			store(b.addr, 4, b.orig)
			b.set = false
		}
	}
	flushCode()
	switch dbgRegs[dbgCause] >> 2 & 31 {
	case 0: // an interrupt, stopped by the host's Control-B (installVector)
		dbgSignal = 2
	case 4, 5, 6, 7: // address and bus errors
		dbgSignal = 10
	case 10, 11: // a reserved instruction, or a coprocessor's
		dbgSignal = 4
	case 12: // overflow
		dbgSignal = 8
	default:
		dbgSignal = 5
	}
	// A stop for the data breakpoint says so after the signal, with the
	// address it covers. The breakpoint is off from here, as the debugger
	// takes it out to step past the access and puts it back.
	var w [12]byte
	putWord(w[:], dbgSignal)
	n := 4
	if dbgRegs[dbgCause]>>2&31 == 9 && readDCIC()&dcicDataBreak != 0 {
		writeDCIC(0)
		putWord(w[4:], 1)
		putWord(w[8:], dataBreakAddr)
		n = 12
	}
	hssPut(hssSignal, 0, w[:n])
	debugLoop()
}

// monitorFault is where a fault in the monitor's own code ends: a command
// given an address nothing answers at, such as a dump that runs into the
// gaps between the hardware's registers, or a user command's code that
// breaks. It says what happened and starts the monitor again, as after a
// program that returns, so that the host has a prompt and not a console to
// reset. It leaves the exception as the debugger leaves a stop, through the
// resume code, with the status register as it was before the fault.
func monitorFault() {
	line.puts("\r\n")
	line.puts(excNames[dbgRegs[dbgCause]>>2&15])
	line.puts(" exception at ")
	line.putHex(dbgRegs[dbgEPC])
	line.puts(" in the monitor, which starts again\r\n")
	dbgRegs[29] = monitorStack
	dbgRegs[dbgEPC] = startAddr()
	resume()
}

// debugLoop answers the host's requests until it says to go on, when it
// starts the program, and does not return.
func debugLoop() {
	var w [4]byte
	for {
		code, addr, data := hssNext()
		switch code {
		case hssRdReg:
			putWord(w[:], dbgReg(addr))
			hssPut(hssOK, 0, w[:])
		case hssWrReg:
			if addr > 0 && addr < uint32(len(dbgRegs)) && len(data) >= 4 {
				dbgRegs[addr] = getWord(data)
			}
			hssPut(hssOK, 0, nil)
		case hssRdMem:
			n := uint32(0)
			if len(data) >= 4 {
				n = min(getWord(data), hssMax)
			}
			read := uint32(0)
			for ; read < n; read++ {
				b, ok := peek(addr + read)
				if !ok {
					break
				}
				sendData[read] = b
			}
			if read < n {
				hssFail(addr + read)
				break
			}
			hssPut(hssOK, 0, sendData[:n])
		case hssWrMem:
			written := 0
			for written < len(data) && poke(addr+uint32(written), data[written]) {
				written++
			}
			flushCode()
			if written < len(data) {
				hssFail(addr + uint32(written))
				break
			}
			hssPut(hssOK, 0, nil)
		case hssQuery:
			putWord(w[:], dbgSignal)
			hssPut(hssOK, 0, w[:])
		case hssCont:
			profResume()
			volatile.StoreUint32(&running, 1)
			resume()
		case hssStep:
			plantStep()
			profResume()
			volatile.StoreUint32(&running, 1)
			resume()
		case hssWatch:
			if len(data) >= 8 {
				setDataBreak(addr, getWord(data), getWord(data[4:]))
			}
			hssPut(hssOK, 0, nil)
		case hssProf:
			profRequest(addr, data)
		case hssAck, hssNak:
		default:
			hssPut(hssUnimp, 0, nil)
		}
	}
}

// dmaPatience is how many times flushCode looks at the DMA channels before
// it goes on regardless, a fraction of a second: a transfer that waits for
// a device that never asks for more would otherwise hold the debugger.
const dmaPatience = 100000

// dmaBusy reports whether one of the seven DMA channels has a transfer
// under way, as bit 24 of its control register says.
func dmaBusy() bool {
	for n := uintptr(0); n < 7; n++ {
		if volatile.LoadUint32((*uint32)(yaroze.Pointer(0x1f801088+0x10*n)))&(1<<24) != 0 {
			return true
		}
	}
	return false
}

// flushCode empties the instruction cache, so that code written to RAM is
// what runs, once no DMA transfer is under way. On a console the BIOS's
// FlushCache faulted when it was called during one: a breakpoint reached
// just after the library sent the GPU a frame's ordering table took a
// reserved instruction exception at the flush's instruction that isolates
// the cache, in every stop that found a channel busy and in no other. An
// emulator whose transfers take no time never shows it.
func flushCode() {
	for i := 0; i < dmaPatience && dmaBusy(); i++ {
	}
	flushCache()
}

// hssFail answers a request for memory that nothing answered at, at addr:
// the request failed, with the address for the word that says why. The
// host asked for what is not there, and the debugger goes on.
func hssFail(addr uint32) {
	var w [4]byte
	putWord(w[:], addr)
	hssPut(hssNG, 0, w[:])
}

// peekWord and pokeWord read and write a word a byte at a time, as peek and
// poke do, and report whether all of it was there.
func peekWord(addr uint32) (uint32, bool) {
	var v uint32
	for i := uint32(0); i < 4; i++ {
		b, ok := peek(addr + i)
		if !ok {
			return 0, false
		}
		v |= uint32(b) << (8 * i)
	}
	return v, true
}

func pokeWord(addr, v uint32) bool {
	for i := uint32(0); i < 4; i++ {
		if !poke(addr+i, byte(v>>(8*i))) {
			return false
		}
	}
	return true
}

func dbgReg(n uint32) uint32 {
	if n == 0 || n >= uint32(len(dbgRegs)) {
		return 0
	}
	return dbgRegs[n]
}

// plantStep plants breakpoints at the instructions the one at epc can go on
// to: the next, or for a jump or branch, past its delay slot or where it
// goes, or both. A program that has jumped to where there is no memory has
// no instruction to read, and one about to has nowhere to plant: nothing is
// planted there, and the step ends at the fault the program then takes.
func plantStep() {
	pc := dbgRegs[dbgEPC]
	w, ok := peekWord(pc)
	if !ok || pc&3 != 0 {
		flushCode()
		return
	}
	op, rs := w>>26, w>>21&31
	target := pc + 4 + uint32(int32(int16(w)))<<2
	next := [2]uint32{pc + 4}
	switch {
	case op == 0 && (w&63 == 8 || w&63 == 9): // jr, jalr
		next = [2]uint32{dbgReg(rs)}
	case op == 2 || op == 3: // j, jal
		next = [2]uint32{(pc+4)&0xf0000000 | w&0x3ffffff<<2}
	case op == 1 || (op >= 4 && op <= 7): // the branches
		next = [2]uint32{pc + 8, target}
	}
	for i, a := range next {
		if a == 0 || (i == 1 && a == next[0]) {
			continue
		}
		orig, ok := peekWord(a)
		if !ok || a&3 != 0 || !pokeWord(a, breakInsn) {
			continue
		}
		stepBreaks[i] = struct {
			addr, orig uint32
			set        bool
		}{a, orig, true}
	}
	flushCode()
}

func putWord(b []byte, v uint32) {
	b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
}

func getWord(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// The packets are made and taken here.
var (
	sendBuf  [12 + hssMax + 1]byte
	sendData [hssMax]byte
	recvBuf  [12 + hssMax + 1]byte
)

// hssSum is the ones' complement sum of b's half-words.
func hssSum(b []byte) uint16 {
	var v uint32
	for i := 0; i+1 < len(b); i += 2 {
		v += uint32(b[i]) | uint32(b[i+1])<<8
	}
	for v>>16 != 0 {
		v = v&0xffff + v>>16
	}
	return uint16(v)
}

// hssPacket makes a packet in buf and returns it.
func hssPacket(buf []byte, code uint8, addr uint32, data []byte) []byte {
	n := len(data)
	p := buf[:12+n+n&1]
	p[0], p[1], p[2], p[3] = 'H', 'S', 's', code
	putWord(p[4:], addr)
	p[8], p[9], p[10], p[11] = byte(n), byte(n>>8), 0, 0
	copy(p[12:], data)
	if n&1 != 0 {
		p[12+n] = 0
	}
	s := ^hssSum(p)
	p[10], p[11] = byte(s), byte(s>>8)
	return p
}

// hssPut sends a packet, again for as long as the host answers NAK. A host
// that was not there for the packet answers it with nothing, and what comes
// next from it is a request of its own: that is kept for hssNext, so that a
// host finding the program stopped has its first question answered.
func hssPut(code uint8, addr uint32, data []byte) {
	p := hssPacket(sendBuf[:], code, addr, data)
	for {
		line.putRaw(p)
		c, a, d := hssReceive()
		switch c {
		case hssNak:
			continue
		case hssAck:
		default:
			held.code, held.addr, held.data, held.is = c, a, d, true
		}
		return
	}
}

// held is a request that came where hssPut waited for an ACK.
var held struct {
	code uint8
	addr uint32
	data []byte
	is   bool
}

// hssNext returns the host's next request: the one held, or one waited for.
func hssNext() (uint8, uint32, []byte) {
	if held.is {
		held.is = false
		return held.code, held.addr, held.data
	}
	return hssReceive()
}

// hssAnswer sends an ACK or a NAK.
func hssAnswer(code uint8) {
	var b [12]byte
	line.putRaw(hssPacket(b[:], code, 0, nil))
}

// hssReceive waits for a packet from the host and returns it, answering it
// with an ACK, or with a NAK and waiting for it again if its sum is wrong.
// An ACK or NAK is returned as it is.
func hssReceive() (uint8, uint32, []byte) {
	for {
		p := recvBuf[:12]
		for i := 0; i < 12; {
			c := line.getc()
			if i < 3 && c != "HSs"[i] {
				i = 0
				if c == 'H' {
					p[0], i = c, 1
				}
				continue
			}
			p[i] = c
			i++
		}
		n := int(p[8]) | int(p[9])<<8
		if n > hssMax {
			continue
		}
		p = recvBuf[:12+n+n&1]
		for i := 12; i < len(p); i++ {
			p[i] = line.getc()
		}
		code := p[3]
		if code == hssAck || code == hssNak {
			return code, 0, nil
		}
		if hssSum(p) != 0xffff {
			hssAnswer(hssNak)
			continue
		}
		hssAnswer(hssAck)
		return code, getWord(p[4:]), p[12 : 12+n]
	}
}

// sendChar sends a character the program prints to the host, in a SEND
// packet of its own, as the boot disc's debugger does.
func sendChar(c byte) {
	con.put(c)
	var d [2]byte
	d[0] = c
	hssPut(hssSend, 0, d[:])
}

// The bits of DCIC, the CPU's breakpoint control, that the data breakpoint
// uses: the one it sets on a break, and the ones that turn it on, for
// reads, writes or both.
const (
	dcicDataBreak = 1 << 2
	dcicOn        = 1<<31 | 1<<30 | 1<<29 | 1<<23 | 1<<25 // trap, user and kernel mode, debug, data
	dcicOnRead    = 1 << 26
	dcicOnWrite   = 1 << 27
)

// dataBreakAddr is the address the data breakpoint covers, for the stop.
var dataBreakAddr uint32

// setDataBreak sets the CPU's data breakpoint: a load (watchRead) or a
// store (watchWrite) of an address that matches addr where mask has bits,
// ((a XOR addr) AND mask) is 0, stops the program before the access, at the
// debug exception's vector, 40h, which goes on to the debugger as the
// exception handler's own does (installDebugVector). With nothing to stop
// for, it clears the breakpoint.
func setDataBreak(addr, mask, kind uint32) {
	if kind&(watchRead|watchWrite) == 0 || mask == 0 {
		writeDCIC(0)
		return
	}
	installDebugVector()
	dataBreakAddr = addr
	writeBDA(addr)
	writeBDAM(mask)
	dcic := uint32(dcicOn)
	if kind&watchRead != 0 {
		dcic |= dcicOnRead
	}
	if kind&watchWrite != 0 {
		dcic |= dcicOnWrite
	}
	writeDCIC(dcic)
}
