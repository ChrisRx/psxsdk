// Package emu emulates a PlayStation, written to be driven from tests rather
// than played: it runs headless and deterministically, in emulated cycles
// with no reference to the wall clock.
//
// It follows psxe closely, so that the two can be compared instruction by
// instruction with a trace (see format/psxtrace). Where psxe reads past a
// buffer, or leaves out what a device needs to work, the departure is marked.
package emu

import (
	"fmt"
	"image"
	"image/draw"
	"io"
	"log/slog"

	"go.chrisrx.dev/psx/emu/cpu"
	"go.chrisrx.dev/psx/format/psx"
	"go.chrisrx.dev/psx/format/psxtrace"
)

// spuSampleCycles is how many CPU cycles there are to an SPU sample.
const spuSampleCycles = 768

// RAMSize is the size of main memory.
const RAMSize = 2 << 20

// Machine is a whole console.
type Machine struct {
	CPU *cpu.CPU
	Bus *Bus

	// hookTarget is the handler a call through the B-function table is
	// about to reach, where the TTY looks at the call, and hookCall the
	// call's registers at the jump, which must still hold there: the
	// function number, its first three arguments and the return address.
	hookTarget uint32
	hookCall   [5]uint32

	// TTY receives what the BIOS prints through its putchar and puts
	// functions, which is where the kernel's boot messages and a program's
	// printf output go.
	TTY io.Writer

	// shown is whether the display has shown a picture yet, which Shown
	// keeps once it has.
	shown bool

	ram     *ram
	scratch memory
	ic      *ic
	exp2    *exp2
	dma     *dma
	spu     *spu
	gpu     *gpu
	tmr     *timers
	cd      *cdrom
	sio     *sio0
	sio1    *sio1
	mdec    *mdec

	// spuCycles counts towards the next SPU sample.
	spuCycles uint32

	// steps counts the steps run.
	steps uint64

	// fail is where the devices report an error.
	fail failure

	// wake is set by a device that changes when it next needs the machine,
	// or fails, so that the CPU hands back to run.
	wake bool

	// spin is what the machine keeps for skipping through a program's waits
	// (see spin.go), unless noSpin.
	spin   spin
	noSpin bool

	// breaks is the breakpoints set (see breaks.go).
	breaks  breaks
	watches watches

	// log is where the machine logs, if anywhere; log.go says what it
	// logs. syms names addresses in it, and stuckAt is where the CPU was
	// last reported looping, so that it is reported once.
	log     logger
	syms    []Symbol
	stuckAt uint32

	trace     *psxtrace.Writer
	traceRegs [psxtrace.NumRegs]uint32
	writes    []psxtrace.Write
}

// New returns a machine about to boot the given BIOS image.
func New(bios []byte) (*Machine, error) {
	if len(bios) == 0 || len(bios)&(len(bios)-1) != 0 {
		return nil, fmt.Errorf("BIOS image is %d bytes, which is not a power of two", len(bios))
	}

	m := &Machine{Bus: &Bus{}}
	m.CPU = cpu.New(m.Bus)
	m.fail.wake = &m.wake

	mc2 := newMC2()
	m.ram = &ram{memory: make(memory, RAMSize), mc2: mc2}
	m.scratch = make(memory, 0x400)
	m.ic = &ic{setIRQ: m.CPU.SetIRQ}
	m.exp2 = &exp2{}
	// The CD-ROM drive and the pad count CPU cycles towards their events,
	// so their clock is the CPU's.
	cycles := &m.CPU.TotalCycles
	m.dma = newDMA(m.Bus, m.ic, &m.wake, m.fail.report)
	m.spu = newSPU(m.ic)
	m.gpu = newGPU(m.ic, m.fail.report)
	m.gpu.time.clock = cycles
	m.dma.gpu = m.gpu
	m.dma.holdBus = m.CPU.HoldBus
	m.dma.holdBlocks = m.CPU.HoldBlocks
	m.tmr = &timers{gpu: m.gpu, ic: m.ic, clock: &m.CPU.TotalCycles, wake: &m.wake}
	m.gpu.timers = m.tmr
	m.cd = newCDROM(m.ic, cycles, &m.wake, m.fail.report)
	m.sio = newSIO0(m.ic, cycles, &m.wake, [2]*Pad{newDigitalPad(), nil})
	m.sio1 = newSIO1(m.ic, cycles, &m.wake)
	m.mdec = newMDEC(m.fail.report)

	// The order is psxe's, which only matters where ranges overlap.
	m.Bus.log, m.gpu.log, m.dma.log, m.cd.log = &m.log, &m.log, &m.log, &m.log

	m.Bus.setMaps([]mapping{
		{base: 0x1fc00000, size: uint32(len(bios)), delay: 18, dev: rom{memory(bios)}},
		{base: 0x00000000, size: 0x800000, dev: m.ram},
		{base: 0x1f801080, size: 0x80, dev: m.dma},
		{base: 0x1f000000, size: 0x80000, dev: rom{expansion1()}},
		{base: 0x1f802000, size: 0x1fe000, dev: m.exp2},
		{base: 0x1f801000, size: 0x24, dev: newMC1()},
		{base: 0x1f801060, size: 0x4, dev: mc2},
		{base: 0xfffe0130, size: 0x4, dev: make(registers, 1)}, // cache control
		{base: 0x1f801070, size: 0x8, dev: m.ic},
		{base: 0x1f800000, size: 0x400, dev: m.scratch}, // scratchpad
		{base: 0x1f801810, size: 0x8, dev: m.gpu},
		{base: 0x1f801c00, size: 0x400, dev: m.spu},
		{base: 0x1f801100, size: 0x30, dev: m.tmr},
		{base: 0x1f801800, size: 0x4, dev: m.cd},
		{base: 0x1f801040, size: 0x10, dev: m.sio},
		{base: 0x1f801050, size: 0x10, dev: m.sio1},
		{base: 0x1f801820, size: 0x8, dev: m.mdec},
	})
	// Most accesses are to RAM, and code runs from RAM and the BIOS. The
	// first 4MB of RAM's window is populated whatever RAM_SIZE says, so it
	// reads as plain memory.
	m.Bus.direct(
		m.Bus.window(0x00000000, 0x400000, m.ram.memory),
		m.Bus.window(0x1fc00000, uint32(len(bios)), memory(bios)),
	)
	m.SetCDAudio(true)
	// The CPU fetches from RAM itself, saving a call through the bus.
	m.CPU.SetWindow(cpu.Window{
		Mem:    m.Bus.ram.mem,
		Size:   m.Bus.ram.size,
		Delay:  m.Bus.ram.delay,
		Charge: &m.Bus.cycles,
	})
	return m, nil
}

// expansion1 is an empty expansion port, which reads as all ones.
func expansion1() memory {
	m := make(memory, 0x80000)
	for i := range m {
		m[i] = 0xff
	}
	return m
}

// VRAM returns video memory: 1024x512 16-bit pixels, row by row. It is the
// GPU's own, not a copy.
func (m *Machine) VRAM() []uint16 {
	return m.gpu.vram[:]
}

// shellEntry is where the BIOS jumps to its shell once the kernel is set up,
// and where psxe loads an executable given with -x.
const shellEntry = 0x80030000

// SideloadEXE boots the BIOS until it is about to enter its shell, and then
// loads an executable in its place, as psxe does with -x: the image is
// copied into RAM, and PC, GP and, if the header gives a stack, SP and FP
// are set from the header. budget bounds the instructions the boot may take.
func (m *Machine) SideloadEXE(exe *psx.File, budget uint64) error {
	for i := uint64(0); !m.AtShell(); i++ {
		if i == budget {
			return fmt.Errorf("the BIOS did not reach its shell in %d instructions", budget)
		}
		if err := m.Step(); err != nil {
			return err
		}
	}
	return m.LoadEXE(exe)
}

// AtShell reports whether the BIOS is about to enter its shell, where
// SideloadEXE loads an executable.
func (m *Machine) AtShell() bool { return m.CPU.PC == shellEntry }

// LoadEXE loads an executable and points the CPU at it, as SideloadEXE does
// once the BIOS is ready for it.
func (m *Machine) LoadEXE(exe *psx.File) error {
	text := exe.Section("text")
	if text == nil {
		return fmt.Errorf("executable has no text")
	}
	off := exe.TextAddr & 0x7fffffff
	if int(off)+len(text.Data) > len(m.ram.memory) {
		return fmt.Errorf("executable of %d bytes at %08x does not fit in RAM", len(text.Data), exe.TextAddr)
	}
	copy(m.ram.memory[off:], text.Data)

	c := m.CPU
	c.PC = exe.PC0
	c.NextPC = c.PC + 4
	c.R[28] = exe.GP0
	if exe.StackAddr != 0 {
		c.R[29] = exe.StackAddr + exe.StackSize
		c.R[30] = c.R[29]
	}
	return nil
}

// Display returns what the screen shows: the part of VRAM the display area
// starts at, as large as the display mode makes it, worked out as psxe's
// frontend does. With the display turned off, it is black.
//
// In 24-bit mode, which video is shown in, VRAM holds three bytes to a pixel,
// red, green and blue, from the display area's left edge.
func (m *Machine) Display() *image.RGBA {
	return m.DisplayInto(nil)
}

// DisplayInto is Display drawing into img, which it reuses if it is the
// size the display is, and otherwise replaces. It returns the image drawn.
// A frontend calling it every frame keeps one image rather than allocating
// one a frame.
func (m *Machine) DisplayInto(img *image.RGBA) *image.RGBA {
	g := m.gpu
	width := [4]int{256, 320, 512, 640}[g.displayMode&3]
	if g.displayMode&0x40 != 0 {
		width = 384
	}
	height := 240
	if g.displayMode&0x4 != 0 {
		height = 480
	} else if d := int(g.dispY2) - int(g.dispY1); d < 255-16 {
		height = max(d, 0)
	}

	if r := image.Rect(0, 0, width, height); img == nil || img.Rect != r {
		img = image.NewRGBA(r)
	}
	if g.gpustat&gpustatDisplayOff != 0 {
		draw.Draw(img, img.Rect, image.Black, image.Point{}, draw.Src)
		return img
	}
	if g.displayMode&0x10 != 0 {
		m.display24(img, width, height)
		return img
	}
	var wrapped [vramWidth]uint16
	for y := range height {
		vy := (int(g.dispY) + y) & (vramHeight - 1)
		row := g.vram[vy*vramWidth : (vy+1)*vramWidth]
		// A display area running off the right of VRAM wraps to its left.
		src := row[int(g.dispX)&(vramWidth-1):]
		if len(src) < width {
			n := copy(wrapped[:], src)
			copy(wrapped[n:width], row)
			src = wrapped[:]
		}
		rgba15(img.Pix[y*img.Stride:y*img.Stride+4*width], src[:width])
	}
	return img
}

// Shown reports whether the display has shown anything yet: whether, with
// the display on, the part of VRAM it shows has a pixel in it that is not
// black. Once it has, it goes on reporting so without looking again.
//
// It is for a frontend's fast start: the BIOS and a program's start take
// a few seconds before the first picture, which a frontend can run as fast
// as the host allows rather than in real time, drawing none of it, and then
// fall back to real time from the first frame there is something to see.
func (m *Machine) Shown() bool {
	if m.shown {
		return true
	}
	g := m.gpu
	if g.gpustat&gpustatDisplayOff != 0 {
		return false
	}
	width := [4]int{256, 320, 512, 640}[g.displayMode&3]
	if g.displayMode&0x40 != 0 {
		width = 384
	}
	mask := uint16(0x7fff)
	if g.displayMode&0x10 != 0 {
		// Three bytes a pixel, packed into the halfwords.
		width, mask = width*3/2, 0xffff
	}
	height := 240
	if g.displayMode&0x4 != 0 {
		height = 480
	}
	for y := range height {
		row := g.vram[((int(g.dispY)+y)&(vramHeight-1))*vramWidth:][:vramWidth]
		for x := range width {
			if row[(int(g.dispX)+x)&(vramWidth-1)]&mask != 0 {
				m.shown = true
				return true
			}
		}
	}
	return false
}

// display24 draws a 24-bit display area. psxe's frontend hands VRAM to SDL
// as rows of 24-bit pixels from the display area on; a row running off the
// right of VRAM wraps to its left here, as in 15-bit mode.
func (m *Machine) display24(img *image.RGBA, width, height int) {
	g := m.gpu
	x0 := int(g.dispX) & (vramWidth - 1)
	for y := range height {
		vy := (int(g.dispY) + y) & (vramHeight - 1)
		row := g.vram[vy*vramWidth : (vy+1)*vramWidth]
		dst := img.Pix[y*img.Stride : y*img.Stride+4*width]
		// The pixels short of the right of VRAM, then a byte at a time
		// those that wrap to its left.
		for x := rgb24(dst, row[x0:]); x < width; x++ {
			for i := range 3 {
				b := (2*x0 + 3*x + i) & (2*vramWidth - 1)
				dst[4*x+i] = byte(row[b/2] >> (8 * (b & 1)))
			}
			dst[4*x+3] = 0xff
		}
	}
}

// Frames returns how many frames have been displayed, counted at each
// vertical blank.
func (m *Machine) Frames() uint64 {
	return m.gpu.frames
}

// Polygons returns how many polygons the GPU has drawn, in all, for a
// frontend measuring a program's load from one frame to the next.
func (m *Machine) Polygons() uint64 {
	return m.gpu.polygons
}

// GPUState describes the GPU's drawing and display setup: the display's
// start in VRAM and its ranges, the drawing area and the drawing offset,
// for a frontend showing why a picture is where it is.
func (m *Machine) GPUState() string {
	g := m.gpu
	return fmt.Sprintf("display at %d,%d range x %d-%d y %d-%d; draw area %d,%d-%d,%d offset %d,%d; stat %08x",
		g.dispX, g.dispY, g.dispX1, g.dispX2, g.dispY1, g.dispY2, g.drawX1, g.drawY1, g.drawX2, g.drawY2, g.offX, g.offY, g.gpustat)
}

// PolygonKinds returns how many polygons the GPU has drawn of each kind,
// indexed by the command's shaded, quad and textured bits: shaded is 4,
// quad 2 and textured 1.
func (m *Machine) PolygonKinds() [8]uint64 {
	return m.gpu.polygonKinds
}

// SetAudio turns on or off keeping the SPU's sound for Audio to return. A
// machine starts with it off. The sound is made either way, since the
// reverb writes to SPU RAM as it plays, so this changes nothing a program
// can see.
func (m *Machine) SetAudio(on bool) { m.spu.setAudio(on) }

// Audio appends the sound made since the last call to dst, and returns it:
// interleaved left and right 16-bit samples at 44.1kHz, a pair for every
// 768 CPU cycles. Up to a second's worth is kept between calls; past that,
// the oldest is dropped.
//
// It is psxe's mix of the voices and reverb, with the drive's CD audio
// mixed in while SetCDAudio is on, as it is from the start.
func (m *Machine) Audio(dst []int16) []int16 { return m.spu.takeAudio(dst) }

// SetCDAudio turns CD audio, CD-DA and XA-ADPCM, on or off. A machine starts
// with it on. Off, the drive and SPU do what psxe does while tracing, which
// leaves CD audio out: Play plays nothing, XA sectors are read as data, and
// the SPU's capture buffers stay as they are. Traces compared with psxe's
// need it off.
func (m *Machine) SetCDAudio(on bool) {
	m.cd.audioOn = on
	m.spu.capture = on
}

// Pad returns the controller in port 1 or 2, or nil if there is none. psxe
// connects a digital pad to port 1 only.
func (m *Machine) Pad(port int) *Pad {
	return m.sio.pads[port-1]
}

// ConnectPad plugs a controller into port 1 or 2, or with nil, unplugs the
// one there: NewPad makes a mouse, an analog controller and the rest.
func (m *Machine) ConnectPad(port int, p *Pad) {
	m.sio.pads[port-1] = p
}

// InsertCard puts a memory card in slot 1 or 2, or with nil, takes out
// the one there. A machine starts with none, as psxe does.
func (m *Machine) InsertCard(slot int, c *MemoryCard) {
	m.sio.cards[slot-1] = c
}

// InsertDisc puts a disc in the drive.
func (m *Machine) InsertDisc(d *Disc) {
	m.cd.insert(d)
}

// Trace starts writing a record of every instruction to w.
func (m *Machine) Trace(w *psxtrace.Writer) {
	m.trace = w
}

// Step runs one instruction.
func (m *Machine) Step() error {
	_, err := m.Run(1)
	return err
}

// Run runs up to n instructions, stopping at the first that a device cannot
// emulate, or that the trace cannot be written for. It returns how many it
// ran, counting the one it stopped at. A frontend running many instructions
// at a time runs them faster this way than one by one with Step. A
// breakpoint that stops the run (see SetBreak) returns ErrBreak, before
// the instruction at it.
func (m *Machine) Run(n uint64) (uint64, error) {
	return m.run(n, ^uint64(0))
}

// RunFrame runs to the next vertical blank, or for budget instructions if
// that comes first, as Run does. Whether the blank came shows in Frames.
func (m *Machine) RunFrame(budget uint64) (uint64, error) {
	n, err := m.run(budget, m.gpu.frames+1)
	if m.log.on(slog.LevelError) {
		m.checkStuck()
	}
	return n, err
}

// run is Run, stopping too once frames frames have been displayed. What is
// invariant over the run is worked out once rather than every instruction.
func (m *Machine) run(n, frames uint64) (uint64, error) {
	c := m.CPU
	cd, gpu, sio, sio1, tmr, dma, spu := m.cd, m.gpu, m.sio, m.sio1, m.tmr, m.dma, m.spu
	tty, trace := m.TTY != nil, m.trace != nil
	logging := m.log.l != nil

	// While tracing, the CPU steps one at a time, to record each step.
	// Otherwise it runs steps itself until one leaves the devices
	// something to do, keeping the clocks below up to date as it goes.
	k := cpu.Clock{
		Steps: &m.steps,
		Due:   [4]*uint64{&cd.due, &sio.due, &sio1.due, &tmr.due},
		Video: &gpu.cycles, VideoEdge: &gpu.edge, VideoRate: gpuCyclesPerCPU,
		Sample: &m.spuCycles, SampleCycles: spuSampleCycles,
		Busy: &dma.active,
		Hook: 0xb4, HookMask: 0x3fffffff, Hooked: tty,
		Wake: &m.wake,
	}
	breaking := m.breaks.set.Len() > 0
	if breaking {
		k.Breaks = &m.breaks.set
	}
	c.WatchRead, c.WatchWrite = nil, nil
	if m.watches.read.Len() > 0 {
		c.WatchRead = &m.watches.read
	}
	if m.watches.write.Len() > 0 {
		c.WatchWrite = &m.watches.write
	}
	// A stop is only being resumed while the CPU is still where it was.
	if m.breaks.resuming && c.PC != m.breaks.resumeAt {
		m.breaks.resuming = false
	}

	k.Hook, _ = m.bStub()

	// Logging, the CPU stops anywhere in the first 256 bytes, which takes
	// in the stub at 0xb0 as well as the exception vector and the BIOS's tables.
	if logging {
		k.Hook, k.HookMask, k.Hooked = 0, 0x3fffff00, true
	} else if m.hookTarget != 0 {
		k.Hook = m.hookTarget
	}

	var i uint64
	for i < n && gpu.frames < frames {
		// A call through the B-function table lands at 0xb0 and jumps to
		// the handler, with the function number in $t1 and the handler's
		// address in $t0. The call is looked at when the handler is reached
		// rather than on the way: an interrupt returns to the instruction it
		// landed on, or to the jump from its delay slot, which then runs
		// again, and the call would be seen twice.
		if tty && !logging {
			if pc := c.PC & 0x3fffffff; pc == 0xb4 || pc == 0xb8 {
				at, reg := m.bStub()
				switch {
				case pc == at && reg != 0:
					m.hookCall = [5]uint32{c.R[9], c.R[4], c.R[5], c.R[6], c.R[31]}
					m.hookTarget = c.R[reg] & 0x3fffffff
					k.Hook = m.hookTarget
				case pc == at:
					m.bFunction()
				case pc < at:
					k.Hook = at
				}
			} else if m.hookTarget != 0 && pc == m.hookTarget {
				if m.hookCall == [5]uint32{c.R[9], c.R[4], c.R[5], c.R[6], c.R[31]} {
					m.bFunction()
				}
				m.hookTarget = 0
				k.Hook, _ = m.bStub()
			}
		}
		if logging && c.PC&0x3fffff00 == 0 {
			m.hooked()
		}
		if breaking && k.Breaks.Has(c.PC) && m.atBreak() {
			return i, ErrBreak
		}
		if c.Watched.Hit {
			return i, ErrBreak
		}

		if trace {
			m.snapshot(&m.traceRegs)
			c.Step()
			i++
			// The trace records the CPU's step alone, before the devices
			// catch up, which is where psxe takes it too. Whatever they
			// change shows up in the next record.
			if err := m.writeTrace(); err != nil {
				return i, err
			}
		} else {
			if !m.noSpin {
				i += m.skipSpin(&k, n-i)
			}
			i += c.Run(n-i, &k)
		}

		// psxe updates the CD-ROM drive, GPU, pad, timers and DMA, in that
		// order, with the cycles the last step took. The drive, pad and timers
		// are only brought up to date when one has something due.
		if c.TotalCycles >= cd.due {
			cd.update()
		}
		gpu.update(c.LastCycles)
		if c.TotalCycles >= sio.due {
			sio.update()
		}
		if c.TotalCycles >= sio1.due {
			sio1.update()
		}
		m.steps++
		if c.TotalCycles >= tmr.due {
			tmr.update(c.TotalCycles)
		}
		dma.update()

		// Then, as psxe does while tracing, the SPU advances a sample every
		// 768 cycles: the CPU's 33.8688MHz over the SPU's 44.1kHz.
		m.spuCycles += c.LastCycles
		for m.spuCycles >= spuSampleCycles {
			m.spuCycles -= spuSampleCycles
			if cd.audioOn {
				spu.cdIn[0], spu.cdIn[1] = cd.audioSample()
			}
			spu.sample()
		}

		if m.fail.err != nil {
			return i, m.fail.take()
		}
	}
	if c.Watched.Hit {
		return i, ErrBreak
	}
	return i, nil
}

// failure is where the devices report an error that stops the run: what
// psxe does not implement, or asserts on. They share one, through report,
// which also sets wake so that the CPU hands back to the machine. The first
// reported is kept until the machine returns it; a second in the same step
// is dropped, the machine being past emulating by then anyway.
type failure struct {
	err  error
	wake *bool
}

func (f *failure) report(err error) {
	if f.err == nil {
		f.err = err
	}
	*f.wake = true
}

// take returns the error reported, and clears it.
func (f *failure) take() error {
	err := f.err
	f.err = nil
	return err
}

// bStub finds the jump in the stub at 0xb0: its address and the register it goes
// through. The kernels jump at 0xb4 or 0xb8. A test's stand-in may not jump, which
// is reg 0, and is looked at as it is at 0xb4.
func (m *Machine) bStub() (at, reg uint32) {
	for _, at := range []uint32{0xb4, 0xb8} {
		op := m.Bus.Read32(at)
		if reg := op >> 21 & 31; op&0xfc1fffff == 0x08 && reg != 31 {
			return at, reg
		}
	}
	return 0xb4, 0
}

// bFunction prints what a call to the BIOS's putchar or puts is printing,
// and what the program writes to standard output with FileWrite, as the
// Net Yaroze library's putchar does, and so a Go program's print, println
// and panic messages. A FileWrite from the BIOS itself, which is how some
// BIOSes' putchar prints, is left out, so nothing shows twice.
func (m *Machine) bFunction() {
	c := m.CPU
	switch c.R[9] {
	case 0x35:
		if ra := c.R[31] & 0x1fffffff; c.R[4] != 1 || ra < 0x10000 || ra >= RAMSize {
			return
		}
		s := make([]byte, 0, min(c.R[6], 4096))
		for a := c.R[5]; a < c.R[5]+c.R[6] && len(s) < cap(s); a++ {
			s = append(s, m.Bus.Read8(a))
		}
		m.TTY.Write(s)
	case 0x3b, 0x3d:
		m.TTY.Write([]byte{byte(c.R[4])})
	case 0x3f:
		var s []byte
		for a := c.R[4]; ; a++ {
			b := m.Bus.Read8(a)
			if b == 0 {
				break
			}
			s = append(s, b)
		}
		m.TTY.Write(s)
	}
}

func (m *Machine) snapshot(regs *[psxtrace.NumRegs]uint32) {
	c := m.CPU
	copy(regs[:32], c.R[:])
	regs[psxtrace.HI] = c.HI
	regs[psxtrace.LO] = c.LO
	regs[psxtrace.SR] = c.COP0[cpu.SR]
	regs[psxtrace.Cause] = c.COP0[cpu.Cause]
	regs[psxtrace.EPC] = c.COP0[cpu.EPC]
}

func (m *Machine) writeTrace() error {
	var after [psxtrace.NumRegs]uint32
	m.snapshot(&after)

	m.writes = m.writes[:0]
	for i, v := range after {
		if v != m.traceRegs[i] {
			m.writes = append(m.writes, psxtrace.Write{Reg: psxtrace.Reg(i), Value: v})
		}
	}

	c := m.CPU
	return m.trace.Write(psxtrace.Record{
		PC:     c.SavedPC,
		Insn:   c.Opcode,
		Excode: c.Excode,
		Cycles: uint8(min(c.LastCycles, 255)),
		Writes: m.writes,
	})
}

// OnGP0 calls f with every word written to GP0 from now on, or stops
// calling anything when f is nil. PROTOTYPE: for comparing command streams.
func (m *Machine) OnGP0(f func(uint32)) { m.gpu.hook = f }

// OnGP1 calls f with every word written to GP1 from now on, or stops
// calling anything when f is nil. PROTOTYPE: for comparing command streams.
func (m *Machine) OnGP1(f func(uint32)) { m.gpu.hook1 = f }

// OnBus calls f with each access to a device from now on, as Bus.hook says, or
// stops calling anything when f is nil. PROTOTYPE: for watching a program from
// outside.
func (m *Machine) OnBus(f func(addr uint32, size int, v uint32, write bool)) { m.Bus.hook = f }

// OnGTE calls f with each GTE instruction from now on, as CPU.GTEHook says, or
// stops calling anything when f is nil. PROTOTYPE: for watching a program from
// outside.
func (m *Machine) OnGTE(f func(op uint32, cycle uint64)) { m.CPU.GTEHook = f }

// OnSPU calls f with every SPU register write from now on, as the
// register's offset from 0x1F801C00 and the halfword written (a word
// write is two), or stops calling anything when f is nil. PROTOTYPE: for
// comparing two runs.
func (m *Machine) OnSPU(f func(off, v uint32)) { m.spu.hook = f }

// SPURAM returns the SPU's sound memory. PROTOTYPE: for comparing runs.
func (m *Machine) SPURAM() []byte { return m.spu.ram[:] }
