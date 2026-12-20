package prof

import (
	"cmp"
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// A Func is a function's name and its place in memory.
type Func struct {
	Name string
	Addr uint32
	Size uint32

	// open says the size is not the function's own, which nothing gave:
	// it is the room to the next function.
	open bool

	// found says Scan found the function, which has no name but its
	// address, and from names the function that calls it, if only one
	// does (Callers): its time is that function's.
	found bool
	from  string
}

// label is the function's name as a profile shows it: without its
// package's path, and with the function that calls it if it has no name
// of its own.
func (f Func) label() string {
	if f.from != "" {
		return fmt.Sprintf("%s (from %s)", f.Name, short(f.from))
	}
	return short(f.Name)
}

// Symbols are what is known of the code a profile's samples fell in: its
// functions, its instructions, for telling the code that works the GTE,
// and its source lines.
type Symbols struct {
	funcs  []Func
	code   []code
	lines  []line
	sorted bool
	scan   *scanner // the code Scan has read
}

type code struct {
	addr uint32
	data []byte
}

type line struct {
	addr uint32
	file string
	line int
}

// noSize bounds a function whose size nothing gives: it ends where the
// next begins, or this far on.
const noSize = 0x10000

// inMemory reports whether addr is one a program runs at. What the linker
// left out of a program keeps its symbols and its lines, at addresses near
// 0, which would otherwise be taken for the library's.
func inMemory(addr uint64) bool { return addr >= 0x80000000 }

// AddFuncs adds functions. One with no size runs to the next.
func (s *Symbols) AddFuncs(funcs ...Func) {
	for _, f := range funcs {
		if !inMemory(uint64(f.Addr)) {
			continue
		}
		f.Addr &= physical
		s.funcs = append(s.funcs, f)
	}
	s.sorted = false
}

// AddCode adds the instructions at an address.
func (s *Symbols) AddCode(addr uint32, data []byte) {
	s.code = append(s.code, code{addr & physical, data})
}

// AddELF adds a program's functions and, if it has line tables, its source
// lines. A label in the program's code with no type is taken for a
// function too, as a routine written in assembly has. With entries it also
// adds the names the program has for what it was linked against at fixed
// addresses below it, the resident library's entry points, which have no
// size.
func (s *Symbols) AddELF(f *elf.File, entries bool) error {
	syms, err := f.Symbols()
	if err != nil && err != elf.ErrNoSymbols {
		return err
	}
	lowest := uint64(1) << 32
	for _, sec := range f.Sections {
		if sec.Flags&elf.SHF_ALLOC != 0 {
			lowest = min(lowest, sec.Addr)
		}
	}
	code := func(sym elf.Symbol) bool {
		return int(sym.Section) < len(f.Sections) && f.Sections[sym.Section].Flags&elf.SHF_EXECINSTR != 0
	}
	for _, sym := range syms {
		fn := Func{Name: sym.Name, Addr: uint32(sym.Value), Size: uint32(sym.Size)}
		switch t := elf.ST_TYPE(sym.Info); {
		case sym.Name == "" || strings.HasPrefix(sym.Name, "$"):
		case t == elf.STT_FUNC:
			s.AddFuncs(fn)
		case t == elf.STT_NOTYPE && sym.Section == elf.SHN_ABS:
			if entries && sym.Value < lowest {
				s.AddFuncs(fn)
			}
		case t == elf.STT_NOTYPE && code(sym):
			s.AddFuncs(fn)
		}
	}
	d, err := f.DWARF()
	if err != nil {
		return nil // no line tables, which a profile does without
	}
	return s.addLines(d)
}

func (s *Symbols) addLines(d *dwarf.Data) error {
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil || e == nil {
			return err
		}
		if e.Tag != dwarf.TagCompileUnit {
			r.SkipChildren()
			continue
		}
		lr, err := d.LineReader(e)
		if err != nil || lr == nil {
			continue
		}
		var le dwarf.LineEntry
		for {
			if err := lr.Next(&le); err != nil {
				if err != io.EOF {
					return err
				}
				break
			}
			if le.EndSequence || le.File == nil || le.Line == 0 || !inMemory(le.Address) {
				continue
			}
			s.lines = append(s.lines, line{uint32(le.Address) & physical, filepath.Base(le.File.Name), le.Line})
		}
		r.SkipChildren()
	}
}

// sort puts the functions and lines in order of address, and gives the
// functions that have no size the room to the next.
func (s *Symbols) sort() {
	if s.sorted {
		return
	}
	s.sorted = true
	slices.SortStableFunc(s.funcs, func(a, b Func) int { return cmp.Compare(a.Addr, b.Addr) })
	for i := range s.funcs {
		f := &s.funcs[i]
		if f.Size != 0 && !f.open {
			continue
		}
		f.Size, f.open = noSize, true
		for _, next := range s.funcs[i+1:] {
			if next.Addr > f.Addr {
				f.Size = min(f.Size, next.Addr-f.Addr)
				break
			}
		}
	}
	slices.SortStableFunc(s.lines, func(a, b line) int { return cmp.Compare(a.addr, b.addr) })
}

// A part is a function and the share of a bucket's samples that are its.
type part struct {
	fn    Func
	share float64
}

// split returns the functions with code in the size bytes at addr, each
// with a share of the bucket's samples by how many of the bytes are its.
// Bytes that are no function's, the padding between two, are left out, so
// the shares come to 1; with no function there at all there are none.
func (s *Symbols) split(addr, size uint32) []part {
	s.sort()
	var parts []part
	end := addr + size
	// The first function that ends after addr.
	i := sort.Search(len(s.funcs), func(i int) bool { return s.funcs[i].Addr+s.funcs[i].Size > addr })
	at, known := addr, uint32(0)
	for ; i < len(s.funcs) && s.funcs[i].Addr < end; i++ {
		f := s.funcs[i]
		lo, hi := max(f.Addr, at), min(f.Addr+f.Size, end)
		if lo >= hi {
			continue // within one counted already, as an alias is
		}
		parts = append(parts, part{f, float64(hi - lo)})
		at, known = hi, known+hi-lo
	}
	for i := range parts {
		parts[i].share /= float64(known)
	}
	return parts
}

// usesGTE reports whether any instruction in the size bytes at addr is the
// GTE's: one of its commands, or a move to or from its registers.
func (s *Symbols) usesGTE(addr, size uint32) bool {
	for _, c := range s.code {
		for a := max(addr, c.addr) &^ 3; a+4 <= min(addr+size, c.addr+uint32(len(c.data))); a += 4 {
			d := c.data[a-c.addr:]
			insn := uint32(d[0]) | uint32(d[1])<<8 | uint32(d[2])<<16 | uint32(d[3])<<24
			switch insn >> 26 {
			case 0x12, 0x32, 0x3a: // cop2, lwc2, swc2
				return true
			}
		}
	}
	return false
}

// where says where the size bytes at addr are: the function most of them
// are in and how far into it they start, and the source line there if
// that is known.
func (s *Symbols) where(addr, size uint32) string {
	var most part
	for _, p := range s.split(addr, size) {
		if p.share > most.share {
			most = p
		}
	}
	// A line is looked for back to the function's start, or a little way
	// with no function known.
	text, from := fmt.Sprintf("%08x", addr|0x80000000), addr-min(addr, 0x100)
	if most.share > 0 {
		addr, from = max(addr, most.fn.Addr), most.fn.Addr
		text = fmt.Sprintf("%s+%#x", short(most.fn.Name), addr-most.fn.Addr)
	}
	i := sort.Search(len(s.lines), func(i int) bool { return s.lines[i].addr > addr }) - 1
	if i >= 0 && s.lines[i].addr >= from {
		text += fmt.Sprintf("  %s:%d", s.lines[i].file, s.lines[i].line)
	}
	return text
}

// short is a function's name without the path of its package:
// go.chrisrx.dev/psx/yaroze.VSync is yaroze.VSync, and a method of that
// package's Screen, (*go.chrisrx.dev/psx/yaroze.Screen).Flip, is
// (*yaroze.Screen).Flip.
func short(name string) string {
	base, args, generic := strings.Cut(name, "[")
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		receiver := base[:len(base)-len(strings.TrimLeft(base, "(*"))]
		base = receiver + base[i+1:]
	}
	if generic {
		return base + "[" + args
	}
	return base
}

// Callee names the function that the call at site, an address in the
// program's code, calls: the first of the names its target has, without
// its package's path. A call through a register has no target to read, and
// is named by where it is.
func (s *Symbols) Callee(site uint32) string {
	site &= physical
	for _, c := range s.code {
		if site < c.addr || site+4 > c.addr+uint32(len(c.data)) {
			continue
		}
		insn := binary.LittleEndian.Uint32(c.data[site-c.addr:])
		if insn>>26 != 3 {
			break
		}
		target := insn & 0x03ffffff << 2
		if parts := s.split(target, 4); len(parts) > 0 && parts[0].fn.Addr == target {
			return short(parts[0].fn.Name)
		}
		return fmt.Sprintf("%08x", target|0x80000000)
	}
	return "a call at " + s.where(site, 4)
}
