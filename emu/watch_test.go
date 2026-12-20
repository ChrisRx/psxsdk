package emu

import (
	"errors"
	"testing"

	"go.chrisrx.dev/x/assert"
)

// TestWatch stops a program after the instruction that stores to a watched
// word, and after one that loads from it, and not for one it doesn't watch.
func TestWatch(t *testing.T) {
	m := newTestMachine(t)
	// lui $t0, 0x8010; li $t1, 7; sw $t1, 4($t0); lw $t2, 4($t0); sw $t1, 8($t0); b .; nop
	prog := []uint32{
		0x3c088010, 0x24090007, 0xad090004, 0x8d0a0004, 0xad090008, 0x1000ffff, 0x00000000,
	}
	const at = 0x80020000
	for i, w := range prog {
		m.Bus.Write32(at+uint32(4*i), w)
	}
	m.CPU.Jump(at)

	m.SetWatch(0x80100004, 4, false, true)
	_, err := m.Run(100)
	assert.Equal(t, true, errors.Is(err, ErrBreak), err)
	w, ok := m.TakeWatch()
	assert.Equal(t, true, ok)
	assert.Equal(t, uint32(0x80100004), w.Addr)
	assert.Equal(t, true, w.Write)
	assert.Equal(t, uint32(at+12), m.CPU.PC, "after the store")
	assert.Equal(t, uint32(7), m.Bus.Read32(0x80100004))

	// The load isn't watched for, so the run goes on to the next store,
	// which isn't watched either, and round the loop.
	m.ClearWatch(0x80100004, 4, false, true)
	m.SetWatch(0x80100004, 1, true, false)
	_, err = m.Run(100)
	assert.Equal(t, true, errors.Is(err, ErrBreak), err)
	w, ok = m.TakeWatch()
	assert.Equal(t, true, ok)
	assert.Equal(t, false, w.Write)
	assert.Equal(t, uint32(at+16), m.CPU.PC, "after the load")

	m.ClearWatch(0x80100004, 1, true, false)
	_, err = m.Run(100)
	assert.NoError(t, err)
	_, ok = m.TakeWatch()
	assert.Equal(t, false, ok)
}

// TestDataBreakpoint sets the CPU's own data breakpoint, as the clean
// monitor does for a debugger on a console, and stores to the word it
// covers: the CPU goes to 80000040h before the store, with the cause 09h,
// EPC at the store and DCIC saying why. Without DCIC's bit for kernel mode,
// which a console's programs run in, nothing stops the store.
func TestDataBreakpoint(t *testing.T) {
	const at = 0x80020000
	// run sets the breakpoint with dcic for the top half of DCIC, and
	// makes the stores.
	run := func(dcic uint32) *Machine {
		m := newTestMachine(t)
		prog := []uint32{
			0x3c088010,        // lui $t0, 0x8010
			0x35090004,        // ori $t1, $t0, 4
			0x40892800,        // mtc0 $t1, $5 (BDA)
			0x3c0affff,        // lui $t2, 0xffff
			0x354afffc,        // ori $t2, $t2, 0xfffc
			0x408a4800,        // mtc0 $t2, $9 (BDAM)
			0x3c0b0000 | dcic, // lui $t3, dcic
			0x408b3800,        // mtc0 $t3, $7 (DCIC)
			0x240c0007,        // li $t4, 7
			0xad0c0008,        // sw $t4, 8($t0): another word, no break
			0xad0c0004,        // sw $t4, 4($t0)
			0x00000000,
		}
		for i, w := range prog {
			m.Bus.Write32(at+uint32(4*i), w)
		}
		m.CPU.Jump(at)
		for range len(prog) {
			assert.NoError(t, m.Step())
			if m.CPU.PC == 0x80000040 {
				break
			}
		}
		return m
	}

	// Trap, user and kernel mode, a write, data, debug.
	m := run(0xea80)
	c := m.CPU
	assert.Equal(t, uint32(0x80000040), c.PC)
	assert.Equal(t, uint32(at+40), c.COP0[14], "EPC at the store")
	assert.Equal(t, uint32(0x09), c.COP0[13]>>2&31, "the cause")
	assert.Equal(t, uint32(1|1<<2|1<<4), c.COP0[7]&0x3f, "DCIC: a break, of data, on a write")
	assert.Equal(t, uint32(0), m.Bus.Read32(0x80100004), "the store not made")
	assert.Equal(t, uint32(7), m.Bus.Read32(0x80100008))

	// The same for user mode alone.
	m = run(0xca80)
	assert.Equal(t, uint32(at+48), m.CPU.PC, "no break")
	assert.Equal(t, uint32(7), m.Bus.Read32(0x80100004), "the store made")
}
