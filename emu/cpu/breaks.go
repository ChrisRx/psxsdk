package cpu

// breakRange is the memory breakpoints can be set in: the console's RAM,
// at any of the addresses it is seen through, which is where a program's
// code is. The BIOS is left out.
const breakRange = 2 << 20

// Breaks is a set of addresses Run stops before: a bit for every word of
// RAM, so that having any number of breakpoints costs each step the same,
// one load and one test.
type Breaks struct {
	bits [breakRange / 4 / 64]uint64
	n    int
}

// index returns the bit for addr, and whether it has one.
func index(addr uint32) (word, bit uint32, ok bool) {
	off := addr & 0x1fffffff
	if off >= breakRange {
		return 0, 0, false
	}
	off >>= 2
	return off / 64, off % 64, true
}

// Set adds addr to the set. An address outside RAM is not kept.
func (b *Breaks) Set(addr uint32) {
	w, bit, ok := index(addr)
	if !ok || b.bits[w]&(1<<bit) != 0 {
		return
	}
	b.bits[w] |= 1 << bit
	b.n++
}

// Clear takes addr out of the set.
func (b *Breaks) Clear(addr uint32) {
	w, bit, ok := index(addr)
	if !ok || b.bits[w]&(1<<bit) == 0 {
		return
	}
	b.bits[w] &^= 1 << bit
	b.n--
}

// Has reports whether addr is in the set.
func (b *Breaks) Has(addr uint32) bool {
	off := addr & 0x1fffffff
	if off >= breakRange {
		return false
	}
	off >>= 2
	return b.bits[off/64]&(1<<(off%64)) != 0
}

// Len returns how many addresses are in the set.
func (b *Breaks) Len() int { return b.n }

// A Watch is an access to a watched word of RAM (CPU.WatchRead and
// WatchWrite): the address the instruction read or wrote, whether it wrote,
// and Hit, set until the machine takes it.
type Watch struct {
	Addr  uint32
	Write bool
	Hit   bool
}

// watch notes an access to addr if it is in set.
func (c *CPU) watch(set *Breaks, addr uint32, write bool) {
	if set.Has(addr) {
		c.Watched = Watch{Addr: addr, Write: write, Hit: true}
	}
}

// watchLoad and watchStore are watch for the loads and stores outside Run's
// own: the unaligned ones and the GTE's.
func (c *CPU) watchLoad(addr uint32) {
	if c.WatchRead != nil {
		c.watch(c.WatchRead, addr, false)
	}
}

func (c *CPU) watchStore(addr uint32) {
	if c.WatchWrite != nil {
		c.watch(c.WatchWrite, addr, true)
	}
}

// The bits of DCIC, the CPU's breakpoint control, that its data breakpoint
// uses: what the CPU sets on a break, and what turns the breakpoint on.
const (
	dcicAnyBreak   = 1 << 0
	dcicDataBreak  = 1 << 2
	dcicDataRead   = 1 << 3
	dcicDataWrite  = 1 << 4
	dcicDebug      = 1 << 23 // turns on bits 24 to 31
	dcicDataOn     = 1 << 25 // a data access breakpoint
	dcicOnRead     = 1 << 26
	dcicOnWrite    = 1 << 27
	dcicKernel     = 1 << 29 // breaks in kernel mode
	dcicUser       = 1 << 30 // breaks in user mode
	dcicTrap       = 1 << 31 // a break takes the debug exception
	dcicDataEnable = dcicDebug | dcicDataOn | dcicTrap
)

// srKUc is the status register's bit for user mode. A console's programs
// run in kernel mode, with it clear.
const srKUc = 1 << 1

// updateDataBreak works out whether the data breakpoint is on, as DCIC,
// BDA and BDAM say: with a mask of none it never matches.
func (c *CPU) updateDataBreak() {
	d := c.COP0[DCIC]
	c.dataBreak = d&dcicDataEnable == dcicDataEnable && d&(dcicOnRead|dcicOnWrite) != 0 && c.COP0[BDAM] != 0
}

// dataBreakHit reports whether the data breakpoint stops a load or a store
// at addr, which matches when ((addr XOR BDA) AND BDAM) is 0, and if so
// takes its exception in place of the access: DCIC notes the break, the
// cause is 09h, as for a break instruction, EPC is the instruction, and the
// CPU goes to 80000040h, or BFC00140h with BEV set. The access itself is
// not made: a debugger stops before it, and the instruction runs again
// when the program goes on.
//
// The breakpoint is for the mode the CPU is in only if DCIC says so, with
// one bit for kernel mode and one for user mode: a debugger that sets
// neither stops nothing.
func (c *CPU) dataBreakHit(addr uint32, write bool) bool {
	d := c.COP0[DCIC]
	on := uint32(dcicOnRead)
	status := uint32(dcicDataRead)
	if write {
		on, status = dcicOnWrite, dcicDataWrite
	}
	mode := uint32(dcicKernel)
	if c.COP0[SR]&srKUc != 0 {
		mode = dcicUser
	}
	if d&on == 0 || d&mode == 0 || (addr^c.COP0[BDA])&c.COP0[BDAM] != 0 {
		return false
	}
	c.COP0[DCIC] = d | dcicAnyBreak | dcicDataBreak | status
	c.exception(ExcBp)
	if c.COP0[SR]&srBEV != 0 {
		c.PC = 0xbfc00140
	} else {
		c.PC = 0x80000040
	}
	c.NextPC = c.PC + 4
	return true
}
