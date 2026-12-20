package prof

import (
	"encoding/binary"
	"testing"

	"go.chrisrx.dev/x/assert"
)

// TestScan finds the functions of a stretch of code that has one entry
// point known, by the rules a scan goes by: an early return a branch goes
// past, the padding between functions, a function with no stack frame, one
// that others call, a switch's jump through a register, and a jump to
// another function that the next one's stack frame gives away.
func TestScan(t *testing.T) {
	const (
		base = 0x80010000
		nop  = 0
		jrRA = 0x03e00008
	)
	jump := func(op, to uint32) uint32 { return op<<26 | to>>2&0x03ffffff }
	code := []uint32{
		// Entry, at 0: the return at 10 is not its last.
		0x27bdffe8,          // addiu sp, sp, -24
		0xafbf0010,          // sw ra, 16(sp)
		0x10800003,          // beq a0, zero, 18
		nop,                 //
		jrRA,                //
		nop,                 //
		jump(3, base+0x48),  // 18: jal 48
		nop,                 //
		0x8fbf0010,          // lw ra, 16(sp)
		jrRA,                //
		0x27bd0018,          // addiu sp, sp, 24
		nop,                 // 2c: padding
		0x00851021,          // 30: addu v0, a0, a1, with no frame
		jrRA,                //
		nop,                 //
		nop,                 // 3c: padding
		nop,                 //
		nop,                 //
		0x00044080,          // 48: sll t0, a0, 2, which Entry calls
		0x01000008,          // jr t0, into a case
		nop,                 //
		jump(3, base+0x78),  // 54: jal 78
		nop,                 //
		jrRA,                //
		nop,                 //
		jump(2, base+0x100), // 64: j 100, another function
		nop,                 //
		0x27bdfff0,          // 6c: addiu sp, sp, -16
		jrRA,                //
		0x27bd0010,          // addiu sp, sp, 16
		0x00851021,          // 78: addu v0, a0, a1, which the one at 48 calls
		jrRA,                //
		nop,                 //
	}
	reads := 0
	read := func(addr uint32, n int) ([]byte, error) {
		reads++
		out := make([]byte, n)
		for i, insn := range code {
			if at := base + uint32(4*i); at >= addr && at+4 <= addr+uint32(n) {
				binary.LittleEndian.PutUint32(out[at-addr:], insn)
			}
		}
		return out, nil
	}

	var s Symbols
	s.AddFuncs(Func{Name: "Entry", Addr: base})
	assert.NoError(t, s.Scan(read, "library", base, 0x400, []uint32{base + 0x14, base + 0x34, base + 0x5c, base + 0x68, base + 0x70, base + 0x7c}))
	s.sort()
	type bounds struct {
		name       string
		addr, size uint32
	}
	var got []bounds
	for _, f := range s.funcs {
		assert.Equal(t, false, f.open, f.Name)
		got = append(got, bounds{f.Name, f.Addr | 0x80000000, f.Size})
	}
	assert.Equal(t, []bounds{
		{"Entry", base, 0x2c},
		{"library 80010030", base + 0x30, 0xc},
		{"library 80010048", base + 0x48, 0x1c},
		{"library 80010064", base + 0x64, 8},
		{"library 8001006c", base + 0x6c, 0xc},
		{"library 80010078", base + 0x78, 0xc},
	}, got)
	assert.Equal(t, "library 80010048+0x14", s.where(0x1005c, 4))
	assert.Equal(t, "Entry+0x10", s.where(0x10010, 16))

	// The code is read once, a page at a time, and a second scan of what
	// was found reads nothing.
	assert.Equal(t, 1, reads)
	assert.NoError(t, s.Scan(read, "library", base, 0x400, []uint32{base + 0x5c}))
	assert.Equal(t, 1, reads)
	assert.Equal(t, 6, len(s.funcs))

	// A function with no name that one function calls is that function's,
	// through another with no name too. One nothing is seen to call is
	// nobody's.
	assert.NoError(t, s.Callers([]uint32{base + 0x7c, base + 0x5c, base + 0x34}))
	labels := map[uint32]string{}
	for _, f := range s.funcs {
		labels[f.Addr|0x80000000] = f.label()
	}
	assert.Equal(t, "library 80010048 (from Entry)", labels[base+0x48])
	assert.Equal(t, "library 80010078 (from Entry)", labels[base+0x78])
	assert.Equal(t, "library 80010030", labels[base+0x30])
	assert.Equal(t, "Entry", labels[base])
}
