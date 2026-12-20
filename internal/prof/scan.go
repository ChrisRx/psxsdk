package prof

import (
	"encoding/binary"
	"fmt"
	"sort"
)

// The functions of code that no table describes, found from its
// instructions: the resident library a console booted with, of which a
// program's ELF names the entry points and nothing else. A routine the
// library keeps to itself would otherwise be counted to whichever entry
// point comes before it.
//
// What is known of the code is only how the CPU's instructions work: a
// function runs from its first instruction to a return, or a jump away,
// that no branch before it goes past, and the next begins after it. The
// code is read where the samples fell and no further, kept in memory for
// the reports of one run, and never written anywhere: a library that is
// not the clean one is Sony's (internal/libps/CLEANROOM.md).

// Memory reads n bytes of the console's memory at addr.
type Memory func(addr uint32, n int) ([]byte, error)

// scanPage is how much of the code is read at a time.
const scanPage = 1024

// A scanner reads a region's code a page at a time, and keeps it.
type scanner struct {
	read   Memory
	name   string // what the region is called, for the functions found
	lo, hi uint32 // the region, in physical addresses
	pages  map[uint32][]byte
	calls  map[uint32][]uint32 // where the code read so far calls, with jal, and from where
}

// word returns the instruction at addr.
func (sc *scanner) word(s *Symbols, addr uint32) (uint32, error) {
	base := addr &^ (scanPage - 1)
	page, ok := sc.pages[base]
	if !ok {
		var err error
		if page, err = sc.read(base|0x80000000, scanPage); err != nil {
			return 0, fmt.Errorf("reading the code at %08x: %w", base|0x80000000, err)
		}
		if len(page) != scanPage {
			return 0, fmt.Errorf("reading the code at %08x: %d bytes of %d", base|0x80000000, len(page), scanPage)
		}
		sc.pages[base] = page
		// The instructions say which of the code works the GTE, too.
		s.AddCode(base, page)
		for i := 0; i < scanPage; i += 4 {
			if insn := binary.LittleEndian.Uint32(page[i:]); insn>>26 == 3 {
				to := insn & 0x03ffffff << 2
				sc.calls[to] = append(sc.calls[to], base+uint32(i))
			}
		}
	}
	return binary.LittleEndian.Uint32(page[addr-base:]), nil
}

// isPrologue reports whether an instruction makes a stack frame, as a
// function's first does: addiu sp, sp, -n.
func isPrologue(insn uint32) bool {
	return insn>>16 == 0x27bd && int16(insn) < 0
}

// branchTarget returns where the branch at pc goes, for an instruction
// that is one: beq, bne, blez, bgtz, bltz, bgez, and a coprocessor's bcf
// and bct. A branch that links is a call, and not one of these.
func branchTarget(pc, insn uint32) (target uint32, ok bool) {
	switch op := insn >> 26; {
	case op >= 4 && op <= 7:
	case op == 1 && insn>>16&0x1e == 0:
	case op >= 0x10 && op <= 0x13 && insn>>21&31 == 8:
	default:
		return 0, false
	}
	return pc + 4 + uint32(int32(int16(insn)))<<2, true
}

// extent returns where the function that starts at start ends, which is at
// limit at the latest.
//
// far is the furthest instruction a branch inside the function goes to, so
// the function reaches at least there. An instruction that the CPU never
// runs past, a return, a jump or a branch taken always, ends the function
// when nothing goes beyond it and the instruction after it, which runs
// with it. It ends the function whatever goes beyond it when a stack frame
// is made right after, as a function's first instruction does: a jump
// forward was then a jump to another function. And a function ends where
// code that was read calls, which is another's start.
func (sc *scanner) extent(s *Symbols, start, limit uint32) (uint32, error) {
	far := start
	for pc := start; pc+8 <= limit; pc += 4 {
		if pc > start && len(sc.calls[pc]) > 0 {
			return pc, nil
		}
		insn, err := sc.word(s, pc)
		if err != nil {
			return 0, err
		}
		// last says the CPU never runs past the instruction, and ends
		// says it ends the function if no branch goes beyond it.
		last, ends := false, true
		switch target, branch := branchTarget(pc, insn); {
		case branch:
			far = max(far, target)
			// beq with a register and itself is taken always.
			last = insn>>26 == 4 && insn>>21&31 == insn>>16&31
		case insn>>26 == 2: // j
			// Forward, it is a jump inside the function, as a loop's to
			// its test.
			last = true
			if target := insn & 0x03ffffff << 2; target > pc && target < limit {
				far = max(far, target)
			}
		case insn&0xfc1fffff == 0x00000008: // jr
			// Through another register than ra it is a switch's jump into
			// the function's own cases.
			last, ends = true, insn>>21&31 == 31
		}
		if !last {
			continue
		}
		next, err := sc.skipPadding(s, pc+8, limit)
		if err != nil {
			return 0, err
		}
		if next < limit {
			if insn, err := sc.word(s, next); err != nil {
				return 0, err
			} else if isPrologue(insn) {
				return pc + 8, nil
			}
		}
		if ends && far < pc+8 {
			return pc + 8, nil
		}
	}
	return limit, nil
}

// skipPadding returns the first address from pc on, before limit, that
// holds something other than the zeros between two functions.
func (sc *scanner) skipPadding(s *Symbols, pc, limit uint32) (uint32, error) {
	for ; pc < limit; pc += 4 {
		insn, err := sc.word(s, pc)
		if err != nil {
			return 0, err
		}
		if insn != 0 {
			break
		}
	}
	return pc, nil
}

// Scan finds the functions around each of addrs in the size bytes of code
// at lo, reading the code with read, and adds them: those that start where
// a function is known to get its name and now a size, and the rest are
// named for the region and their address. It reads from the nearest known
// function before an address up to the end of the one the address is in.
func (s *Symbols) Scan(read Memory, name string, lo, size uint32, addrs []uint32) error {
	lo &= physical
	if s.scan == nil || s.scan.lo != lo {
		s.scan = &scanner{
			read:  read,
			name:  name,
			lo:    lo,
			hi:    lo + size,
			pages: map[uint32][]byte{},
			calls: map[uint32][]uint32{},
		}
	}
	return s.scanAround(addrs)
}

// scanAround is Scan, of the region s.scan has.
func (s *Symbols) scanAround(addrs []uint32) error {
	sc := s.scan
	addrs = append([]uint32(nil), addrs...)
	for i := range addrs {
		addrs[i] &= physical
	}
	sort.Slice(addrs, func(i, j int) bool { return addrs[i] < addrs[j] })
	for _, addr := range addrs {
		if addr < sc.lo || addr >= sc.hi {
			continue
		}
		s.sort()
		// The last function that starts at or before addr: the scan goes
		// on from it, or from its end if it has been scanned.
		i := sort.Search(len(s.funcs), func(i int) bool { return s.funcs[i].Addr > addr }) - 1
		pc := sc.lo
		if i >= 0 && s.funcs[i].Addr >= sc.lo {
			f := s.funcs[i]
			if pc = f.Addr; !f.open {
				if addr < f.Addr+f.Size {
					continue
				}
				var err error
				if pc, err = sc.skipPadding(s, f.Addr+f.Size, sc.hi); err != nil {
					return err
				}
			}
		}
		for pc <= addr {
			// Up to the next function known, which starts one whatever
			// the instructions before it say.
			limit := sc.hi
			s.sort()
			if j := sort.Search(len(s.funcs), func(i int) bool { return s.funcs[i].Addr > pc }); j < len(s.funcs) {
				limit = min(limit, s.funcs[j].Addr)
			}
			end, err := sc.extent(s, pc, limit)
			if err != nil {
				return err
			}
			s.bound(sc.name, pc, end-pc)
			// The padding between two functions is neither's.
			if pc, err = sc.skipPadding(s, end, limit); err != nil {
				return err
			}
		}
	}
	return nil
}

// bound gives the functions known to start at addr their size, or adds one
// there, named for the region it is in and its address.
func (s *Symbols) bound(region string, addr, size uint32) {
	s.sort()
	i := sort.Search(len(s.funcs), func(i int) bool { return s.funcs[i].Addr >= addr })
	if i == len(s.funcs) || s.funcs[i].Addr != addr {
		s.funcs = append(s.funcs, Func{
			Name:  fmt.Sprintf("%s %08x", region, addr|0x80000000),
			Addr:  addr,
			Size:  size,
			found: true,
		})
		s.sorted = false
		return
	}
	for ; i < len(s.funcs) && s.funcs[i].Addr == addr; i++ {
		s.funcs[i].Size, s.funcs[i].open = size, false
	}
	// The functions before it with no size of their own end where it
	// starts, as before, and those after it may not reach as far.
	s.sorted = false
}

// callerWindow is how far each side of a function its callers are looked
// for: a routine a library keeps to itself is called from the file it was
// compiled in, whose code is all in one place.
const callerWindow = 4096

// callerDepth is how many calls up a function's name is looked for.
const callerDepth = 4

// Callers says of each function Scan found around addrs, with no name of
// its own, which function calls it, if the code near it has only one that
// does: a routine made for one function, whose time is that function's. A
// caller with no name is looked up the same way, a few calls up. Only the
// code within callerWindow of the function is read, so a call from further
// away is not seen.
func (s *Symbols) Callers(addrs []uint32) error {
	if s.scan == nil {
		return nil
	}
	for _, addr := range addrs {
		i, ok := s.scanned(addr & physical)
		if !ok || !s.funcs[i].found || s.funcs[i].from != "" {
			continue
		}
		start := s.funcs[i].Addr
		from, err := s.caller(start, callerDepth)
		if err != nil {
			return err
		}
		if j, ok := s.scanned(start); ok {
			s.funcs[j].from = from
		}
	}
	return nil
}

// scanned returns the index of the function Scan found the bounds of that
// addr is in.
func (s *Symbols) scanned(addr uint32) (int, bool) {
	s.sort()
	i := sort.Search(len(s.funcs), func(i int) bool { return s.funcs[i].Addr > addr }) - 1
	if i < 0 || s.funcs[i].open || addr >= s.funcs[i].Addr+s.funcs[i].Size {
		return 0, false
	}
	// The first of the names a place has.
	for i > 0 && s.funcs[i-1].Addr == s.funcs[i].Addr {
		i--
	}
	return i, true
}

// caller returns the name of the one function that calls the function
// found at start, or "" if none is seen to or more than one is.
func (s *Symbols) caller(start uint32, depth int) (string, error) {
	sc := s.scan
	i, ok := s.scanned(start)
	if !ok || depth == 0 {
		return "", nil
	}
	lo := max(sc.lo, start-min(start, callerWindow)) &^ (scanPage - 1)
	hi := min(sc.hi, s.funcs[i].Addr+s.funcs[i].Size+callerWindow)
	for page := lo; page < hi; page += scanPage {
		if _, err := sc.word(s, page); err != nil {
			return "", err
		}
	}
	sites := sc.calls[start]
	if err := s.scanAround(sites); err != nil {
		return "", err
	}
	callers := map[uint32]bool{}
	for _, site := range sites {
		if j, ok := s.scanned(site); ok && s.funcs[j].Addr != start {
			callers[s.funcs[j].Addr] = true
		}
	}
	if len(callers) != 1 {
		return "", nil
	}
	for addr := range callers {
		j, _ := s.scanned(addr)
		if f := s.funcs[j]; !f.found {
			return f.Name, nil
		} else if f.from != "" {
			return f.from, nil
		}
		return s.caller(addr, depth-1)
	}
	return "", nil
}
