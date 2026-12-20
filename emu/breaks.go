package emu

import (
	"errors"

	"go.chrisrx.dev/psx/emu/cpu"
)

// ErrBreak is what Run, RunFrame and Step return when a breakpoint's
// function stops the run. The machine is stopped before the instruction at
// the breakpoint, which the next run executes without stopping there again.
var ErrBreak = errors.New("stopped at a breakpoint")

// A Break is called before the instruction at its address runs, with the
// machine stopped there: the CPU's PC is the address, its registers are as
// the program left them, and the bus reads and writes memory. It returns
// whether to stop the run, which then returns ErrBreak.
//
// A loop with a breakpoint in it is not skipped through (see spin.go).
type Break func(m *Machine) (stop bool)

// breaks is the machine's breakpoints: the addresses, as the CPU tests
// them, and the function at each, by its address in RAM.
type breaks struct {
	set cpu.Breaks
	fns map[uint32]Break

	// resumeAt is the address a stop left the CPU at, and resuming that
	// the next run has not yet passed it, so that it does not stop there
	// again.
	resumeAt uint32
	resuming bool
}

// SetBreak sets a breakpoint: f is called before the instruction at addr
// runs, at any of the addresses RAM is seen through. A breakpoint already
// at addr is replaced. An address outside RAM is not kept.
func (m *Machine) SetBreak(addr uint32, f Break) {
	if addr&0x1fffffff >= RAMSize || f == nil {
		return
	}
	if m.breaks.fns == nil {
		m.breaks.fns = map[uint32]Break{}
	}
	m.breaks.set.Set(addr)
	m.breaks.fns[addr&0x1fffffff] = f
}

// ClearBreak takes away the breakpoint at addr, if there is one.
func (m *Machine) ClearBreak(addr uint32) {
	m.breaks.set.Clear(addr)
	delete(m.breaks.fns, addr&0x1fffffff)
}

// Breaks returns the addresses of the breakpoints set, in RAM's own
// segment, in no particular order.
func (m *Machine) Breaks() []uint32 {
	out := make([]uint32, 0, len(m.breaks.fns))
	for addr := range m.breaks.fns {
		out = append(out, addr|0x80000000)
	}
	return out
}

// atBreak calls the breakpoint at the CPU's PC, if there is one that the
// run has not just stopped at, and reports whether it asked to stop.
func (m *Machine) atBreak() bool {
	pc := m.CPU.PC
	if m.breaks.resuming {
		m.breaks.resuming = false
		if pc == m.breaks.resumeAt {
			return false
		}
	}
	f := m.breaks.fns[pc&0x1fffffff]
	if f == nil || !f(m) {
		return false
	}
	m.breaks.resumeAt, m.breaks.resuming = pc, true
	return true
}

// watches is the machine's watchpoints: the words of RAM whose loads and
// stores stop the run, as the CPU tests them, and how many watches cover
// each word, so that one cleared leaves the others.
type watches struct {
	read, write   cpu.Breaks
	reads, writes map[uint32]int
}

// SetWatch watches the size bytes at addr: their loads if read is set, and
// their stores if write is. The run stops after an instruction that makes
// one, with ErrBreak, and TakeWatch says which. A watch is to the word: a
// load or store of any byte of a word the range touches stops the run.
// Only the CPU's accesses are watched, not DMA's.
func (m *Machine) SetWatch(addr, size uint32, read, write bool) {
	w := &m.watches
	if w.reads == nil {
		w.reads, w.writes = map[uint32]int{}, map[uint32]int{}
	}
	for a := range watchWords(addr, size) {
		if read {
			w.reads[a]++
			w.read.Set(a)
		}
		if write {
			w.writes[a]++
			w.write.Set(a)
		}
	}
}

// ClearWatch takes away a watch SetWatch set with the same arguments.
func (m *Machine) ClearWatch(addr, size uint32, read, write bool) {
	w := &m.watches
	for a := range watchWords(addr, size) {
		if read && w.reads[a] > 0 {
			if w.reads[a]--; w.reads[a] == 0 {
				delete(w.reads, a)
				w.read.Clear(a)
			}
		}
		if write && w.writes[a] > 0 {
			if w.writes[a]--; w.writes[a] == 0 {
				delete(w.writes, a)
				w.write.Clear(a)
			}
		}
	}
}

// TakeWatch returns the access a watch stopped the run at, if one did, and
// forgets it.
func (m *Machine) TakeWatch() (cpu.Watch, bool) {
	w := m.CPU.Watched
	m.CPU.Watched = cpu.Watch{}
	return w, w.Hit
}

// watchWords yields the words, in RAM's own addresses, that the size bytes
// at addr touch.
func watchWords(addr, size uint32) func(func(uint32) bool) {
	return func(yield func(uint32) bool) {
		start := (addr & 0x1fffffff) &^ 3
		end := (addr&0x1fffffff + max(size, 1) + 3) &^ 3
		for a := start; a < end; a += 4 {
			if !yield(a) {
				return
			}
		}
	}
}
