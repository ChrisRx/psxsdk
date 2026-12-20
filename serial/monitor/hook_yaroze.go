//go:build yaroze

package main

import (
	"device"
	"unsafe"

	"go.chrisrx.dev/psx/internal/volatile"
	"go.chrisrx.dev/psx/yaroze"
)

// flushCache is the resident library's, which empties the instruction
// cache so that code written to RAM is what runs.
//
//export FlushCache
func flushCache()

// run starts the program at pc with gp and sp, and if it returns, starts
// the monitor again from its own startup, on its stack, which is the top of
// its own space below 80090000h (target.json), clear of a program's, leaving the
// library as the disc's startup left it, which does not take being
// initialized twice. It does not return.
func run(pc, gp, sp uint32) {
	device.AsmFull(`.set push
	.set noreorder
	.set noat
	move $$gp, {gp}
	move $$sp, {sp}
	jalr {pc}
	nop
	lui $$sp, 0x8009
	addiu $$sp, $$sp, -16
	lui $$t0, %hi(_start)
	addiu $$t0, $$t0, %lo(_start)
	jr $$t0
	nop
	.set pop`, map[string]interface{}{"pc": pc, "gp": gp, "sp": sp})
	for {
	}
}

// startAddr returns the address of the monitor's own startup, which run
// goes back to after a program.
func startAddr() uint32 {
	return uint32(device.AsmFull("lui {}, %hi(_start)\n\taddiu {}, {}, %lo(_start)", nil))
}

// funcAddr returns the address of f's code. A func value is its context
// and the code's address, and the code takes the context as an extra last
// argument, which the kernel's callers leave as whatever is in the
// register, and which the handlers do not use.
func funcAddr[F any](f F) uint32 {
	return uint32((*[2]uintptr)(unsafe.Pointer(&f))[1])
}

// dispatch is the code the kernel's B-function stub is pointed at, which
// installHook writes. It is given a value so that it is in .data, which the
// monitor's startup leaves alone when it starts again after a program,
// rather than .bss, which it clears.
var dispatch = [64]uint32{1}

// asm writes code, into dispatch or the debugger's, an instruction at a
// time, with branches to labels filled in once their places are known. It
// keeps both in itself, so that writing code takes nothing from the heap.
type asm struct {
	code   []uint32
	n      int
	labels [8]place
	fixups [12]place
	nl, nf int
}

// A place is a label and the instruction it is at, or a branch to a label
// and where the branch is.
type place struct {
	label string
	at    int
}

// None of asm's methods is inlined, and nor is savedRegs: inlined, each
// instruction written costs a dozen of the monitor's own, in what little
// space the monitor has.
//
//go:noinline
func (a *asm) emit(ins ...uint32) {
	for _, i := range ins {
		a.code[a.n] = i
		a.n++
	}
}

// branch emits a branch to label, made with op, and its delay slot.
//
//go:noinline
func (a *asm) branch(op func(rs, rt uint32, off int) uint32, rs, rt uint32, label string) {
	a.fixups[a.nf] = place{label, a.n}
	a.nf++
	a.emit(op(rs, rt, 0), nop)
}

//go:noinline
func (a *asm) label(name string) {
	a.labels[a.nl] = place{name, a.n}
	a.nl++
}

// jump emits a jump to addr through t0, which the stub uses too.
//
//go:noinline
func (a *asm) jump(addr uint32) {
	a.emit(lui(t0, (addr+0x8000)>>16), addiu(t0, t0, int32(int16(addr))), jr(t0), nop)
}

// la emits the two instructions that load an address into r.
//
//go:noinline
func (a *asm) la(r, addr uint32) {
	a.emit(lui(r, (addr+0x8000)>>16), addiu(r, r, int32(int16(addr))))
}

//go:noinline
func (a *asm) resolve() {
	for i := range a.nf {
		f := &a.fixups[i]
		for j := range a.nl {
			if l := &a.labels[j]; l.label == f.label {
				a.code[f.at] |= uint32(l.at-f.at-1) & 0xffff
			}
		}
	}
}

// installHook sends what programs print down the cable. A program prints
// through the kernel's B-functions, which it calls through the stub at B0h
// with the function's number in t1: putchar (3Dh), putc (3Bh), puts (3Fh)
// and write (35h) to the standard output, file 1. The stub's four
// instructions jump to the kernel's dispatcher; they are copied into
// dispatch, which sends those four functions to the monitor's own and
// everything else on through the copy, and the stub is replaced with a
// jump to dispatch. Both Sony's BIOS and OpenBIOS write a stub that runs as
// well from anywhere, so the copy jumps where the original did.
func installHook() {
	stub := (*[4]uint32)(yaroze.Pointer(0xb0))
	to := uint32(uintptr(unsafe.Pointer(&dispatch)))
	if volatile.LoadUint32(&stub[0]) == lui(t0, (to+0x8000)>>16) {
		return // in already, from before a program ran
	}
	a := asm{code: dispatch[:]}
	for _, f := range []struct {
		number int32
		label  string
	}{{0x3d, "putchar"}, {0x3b, "putc"}, {0x3f, "puts"}, {0x35, "write"}} {
		a.emit(addiu(t2, zero, f.number))
		a.branch(beq, t1, t2, f.label)
	}
	a.label("kernel")
	for i := range stub {
		a.emit(volatile.LoadUint32(&stub[i]))
	}
	a.label("putchar")
	a.jump(funcAddr(outPutchar))
	a.label("putc")
	a.jump(funcAddr(outPutc))
	a.label("puts")
	a.jump(funcAddr(outPuts))
	a.label("write")
	a.emit(addiu(t2, zero, 1))
	a.branch(bne, a0, t2, "kernel")
	a.jump(funcAddr(outWrite))
	a.resolve()

	volatile.StoreUint32(&stub[0], lui(t0, (to+0x8000)>>16))
	volatile.StoreUint32(&stub[1], addiu(t0, t0, int32(int16(to))))
	volatile.StoreUint32(&stub[2], jr(t0))
	volatile.StoreUint32(&stub[3], nop)
	flushCache()
}

// vector is the debugger's exception handler, which installVector points
// the kernel's exception vector at, and resumeCode the code that starts
// the stopped program again. Both are in .data, as dispatch is.
var (
	vector     = [256]uint32{1}
	resumeCode = [64]uint32{1}
)

// access is the code the debugger reads and writes the program's memory
// with, a byte at a time (peek, poke), which installVector writes: a load
// and a return, a store and a return of 0, and then where the exception
// handler sends a fault in either, which returns -1. The host may ask for
// memory at an address nothing answers at, and that is its mistake to be
// told of, not a fault of the monitor's. In .data, as vector is.
var access = [8]uint32{1}

// Where each part of access is, in instructions.
const (
	accessPeek = 0
	accessPoke = 3
	accessFail = 6
)

// peek reads the byte at addr, and reports whether anything answered
// there.
func peek(addr uint32) (byte, bool) {
	v := call1(uint32(uintptr(unsafe.Pointer(&access)))+4*accessPeek, addr)
	return byte(v), v >= 0
}

// poke writes the byte at addr, and reports whether anything took it.
func poke(addr uint32, b byte) bool {
	return call2(uint32(uintptr(unsafe.Pointer(&access)))+4*accessPoke, addr, uint32(b)) == 0
}

// savedRegs are the general registers the handler saves and the resume code
// loads, all but zero and k0 and k1, which the handler and the kernel's own
// use.
//
//go:noinline
func savedRegs(f func(r uint32)) {
	for r := uint32(1); r < 32; r++ {
		if r != k0 && r != k1 {
			f(r)
		}
	}
}

// watching says the handler should look for a Control-C or a Control-B on
// the serial port at each interrupt, which it does while a program runs and
// not under the debugger, whose host has its own use for those bytes.
var watching uint32

// setWatching sets watching. The handler reads it in code the compiler
// can't see, so the write has to be volatile to stay.
func setWatching(on uint32) { volatile.StoreUint32(&watching, on) }

func isWatching() bool { return volatile.LoadUint32(&watching) != 0 }

// installVector puts the debugger between the program and the kernel's
// exception handler, as installHook does for its output: the vector at 80h
// is the same four instructions of a jump, which are copied to the end of
// vector. System calls go on to the kernel. So do interrupts, unless watching
// is set and the serial port has a byte waiting. A Control-C starts the BIOS
// again from its reset address, as the reset button does: a program that runs
// forever would otherwise take a person at the console to stop. A Control-B
// stops the program for the debugger, as a break does, so that the host can
// read its memory and let it go on, with the interrupt still waiting for the
// kernel. Any other byte is dropped. Anything else, a break or a fault, stops
// the program: its registers are saved in dbgRegs, and debugStopped runs on
// dbgStack. A fault in the debugger's own reading or writing of memory, at
// one of access's two instructions, goes back to the debugger instead.
//
// While the profiler samples (prof.go), root counter 2's interrupt is its
// own: the program's registers are saved in profRegs, profSample counts
// where it was, on profStack, and the program goes on from there, by the
// handler's own rfe, with the kernel never seeing the interrupt. If
// profSample finds more to do, the handler goes on as for any interrupt,
// with the registers as they were.
func installVector() {
	stub := (*[4]uint32)(yaroze.Pointer(0x80))
	to := uint32(uintptr(unsafe.Pointer(&vector)))
	if volatile.LoadUint32(&stub[0]) != lui(k0, (to+0x8000)>>16) {
		a := asm{code: vector[:]}
		a.emit(mfc0(k0, cop0Cause), nop, andi(k0, k0, 0x7c))
		a.branch(beq, k0, zero, "interrupt")
		a.emit(addiu(k1, zero, 8<<2))
		a.branch(beq, k0, k1, "kernel")
		a.label("stop")
		// A fault at access's load or its store goes back to the debugger
		// as a failure, at accessFail.
		code := uint32(uintptr(unsafe.Pointer(&access)))
		a.emit(mfc0(k0, cop0EPC), nop)
		a.la(k1, code)
		a.emit(subu(k0, k0, k1), sltiu(k0, k0, 4*accessFail))
		a.branch(beq, k0, zero, "fault")
		a.emit(addiu(k1, k1, 4*accessFail), jr(k1), rfe)
		a.label("fault")
		regs := uint32(uintptr(unsafe.Pointer(&dbgRegs)))
		a.emit(lui(k0, (regs+0x8000)>>16), addiu(k0, k0, int32(int16(regs))))
		savedRegs(func(r uint32) { a.emit(sw(r, k0, int32(4*r))) })
		a.emit(mfhi(k1), sw(k1, k0, 4*dbgHI), mflo(k1), sw(k1, k0, 4*dbgLO))
		for _, c := range [3][2]uint32{{cop0SR, dbgSR}, {cop0Cause, dbgCause}, {cop0EPC, dbgEPC}} {
			a.emit(mfc0(k1, c[0]), nop, sw(k1, k0, int32(4*c[1])))
		}
		top := uint32(uintptr(unsafe.Pointer(&dbgStack))) + uint32(len(dbgStack))*4 - 16
		a.emit(lui(sp, (top+0x8000)>>16), addiu(sp, sp, int32(int16(top))))
		a.jump(funcAddr(debugStopped))
		a.label("interrupt")
		state := uint32(uintptr(unsafe.Pointer(&sampling)))
		a.emit(lui(k1, (state+0x8000)>>16), lw(k1, k1, int32(int16(state))), addiu(k0, zero, samplingOn))
		a.branch(bne, k1, k0, "watch")
		a.emit(lui(k1, 0x1f80), lw(k0, k1, 0x1070), lw(k1, k1, 0x1074), nop, and(k0, k0, k1), andi(k0, k0, irqTimer2))
		a.branch(beq, k0, zero, "watch")
		saved := uint32(uintptr(unsafe.Pointer(&profRegs)))
		// The counter first, which says how late the sample is.
		a.emit(lui(k1, 0x1f80), lw(k1, k1, 0x1120))
		a.la(k0, saved)
		a.emit(sw(k1, k0, 4*profLate))
		savedRegs(func(r uint32) { a.emit(sw(r, k0, int32(4*r))) })
		a.emit(mfhi(k1), sw(k1, k0, 4*dbgHI), mflo(k1), sw(k1, k0, 4*dbgLO))
		a.emit(mfc0(k1, cop0EPC), nop, sw(k1, k0, 4*dbgEPC))
		a.la(sp, uint32(uintptr(unsafe.Pointer(&profStack)))+uint32(len(profStack))*4-16)
		a.la(t0, funcAddr(profSample))
		a.emit(jalr(t0), nop)
		// What profSample returned is kept in k1 while the registers are
		// loaded back, v0 among them.
		a.emit(addu(k1, v0, zero))
		a.la(k0, saved)
		a.emit(lw(t0, k0, 4*dbgHI), nop, mthi(t0), lw(t0, k0, 4*dbgLO), nop, mtlo(t0))
		savedRegs(func(r uint32) { a.emit(lw(r, k0, int32(4*r))) })
		a.branch(bne, k1, zero, "watch")
		a.emit(lw(k0, k0, 4*dbgEPC), nop, jr(k0), rfe)
		a.label("watch")
		on := uint32(uintptr(unsafe.Pointer(&watching)))
		a.emit(lui(k1, (on+0x8000)>>16), lw(k1, k1, int32(int16(on))), nop)
		a.branch(beq, k1, zero, "handled")
		a.emit(lui(k1, 0x1f80), lw(k0, k1, 0x1054), nop, andi(k0, k0, statRXReady))
		a.branch(beq, k0, zero, "handled")
		a.emit(lbu(k0, k1, 0x1050), nop, addiu(k1, zero, 2))
		a.branch(beq, k0, k1, "stop")
		a.emit(addiu(k1, zero, 3))
		a.branch(bne, k0, k1, "handled")
		a.emit(lui(k0, 0xbfc0), jr(k0), nop)
		// An interrupt the kernel takes is marked for the profiler, with
		// the mark's own address for a value that is not 0.
		a.label("handled")
		mark := uint32(uintptr(unsafe.Pointer(&profHandled)))
		a.emit(lui(k1, (mark+0x8000)>>16), sw(k1, k1, int32(int16(mark))))
		a.label("kernel")
		for i := range stub {
			a.emit(volatile.LoadUint32(&stub[i]))
		}
		a.resolve()

		b := asm{code: access[:]}
		b.emit(lbu(v0, a0, 0), jr(ra), nop)
		b.emit(sb(a1, a0, 0), jr(ra), addu(v0, zero, zero))
		b.emit(jr(ra), addiu(v0, zero, -1))

		volatile.StoreUint32(&stub[0], lui(k0, (to+0x8000)>>16))
		volatile.StoreUint32(&stub[1], addiu(k0, k0, int32(int16(to))))
		volatile.StoreUint32(&stub[2], jr(k0))
		volatile.StoreUint32(&stub[3], nop)
	}

	// The resume code sets sr first, which has interrupts off until the rfe
	// in the last jump's delay slot, then loads the rest.
	regs := uint32(uintptr(unsafe.Pointer(&dbgRegs)))
	a := asm{code: resumeCode[:]}
	a.emit(lui(k0, (regs+0x8000)>>16), addiu(k0, k0, int32(int16(regs))))
	a.emit(lw(k1, k0, 4*dbgSR), nop, mtc0(k1, cop0SR))
	a.emit(lw(k1, k0, 4*dbgHI), nop, mthi(k1), lw(k1, k0, 4*dbgLO), nop, mtlo(k1))
	savedRegs(func(r uint32) { a.emit(lw(r, k0, int32(4*r))) })
	a.emit(lw(k1, k0, 4*dbgEPC), nop, jr(k1), rfe)
	flushCache()
}

// installDebugVector points the debug exception's vector, 40h, which a
// data breakpoint goes to, at the debugger's exception handler, which sends
// it on to the debugger as a break, by its cause, 09h.
func installDebugVector() {
	stub := (*[4]uint32)(yaroze.Pointer(0x40))
	to := uint32(uintptr(unsafe.Pointer(&vector)))
	volatile.StoreUint32(&stub[0], lui(k0, (to+0x8000)>>16))
	volatile.StoreUint32(&stub[1], addiu(k0, k0, int32(int16(to))))
	volatile.StoreUint32(&stub[2], jr(k0))
	volatile.StoreUint32(&stub[3], nop)
	flushCache()
}

// The CPU's breakpoint registers in COP0: BDA, the data breakpoint's
// address, 5, BDAM its mask, 9, and DCIC, the control, 7.
func writeBDA(v uint32) {
	device.AsmFull(".set push\n\t.set noat\n\tmtc0 {v}, $$5\n\tnop\n\t.set pop", map[string]interface{}{"v": v})
}
func writeBDAM(v uint32) {
	device.AsmFull(".set push\n\t.set noat\n\tmtc0 {v}, $$9\n\tnop\n\t.set pop", map[string]interface{}{"v": v})
}
func writeDCIC(v uint32) {
	device.AsmFull(".set push\n\t.set noat\n\tmtc0 {v}, $$7\n\tnop\n\t.set pop", map[string]interface{}{"v": v})
}
func readDCIC() uint32 {
	return uint32(device.AsmFull(".set push\n\t.set noat\n\tmfc0 {}, $$7\n\tnop\n\t.set pop", nil))
}

// resume starts the stopped program again, with dbgRegs.
func resume() {
	call1(uint32(uintptr(unsafe.Pointer(&resumeCode))), 0)
}

// currentSR is the status register as it is.
func currentSR() uint32 {
	return uint32(device.AsmFull("mfc0 {}, $$12\n\tnop", nil))
}
