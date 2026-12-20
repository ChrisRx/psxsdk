package ecoffelf

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"slices"
)

// A Func is a function of the resident library: where it starts, how long
// it is, and its name.
type Func struct {
	Name       string
	Addr, Size uint32
}

// LibrarySymbols returns an ELF linked over the resident library, as yaroze
// builds a program with --libps resident, with funcs, the library's
// functions, added to its symbols, in a section of their own, .libps, which
// covers them and holds nothing. The linker leaves the program only the
// library's entry points, as absolute symbols with no size, which a
// debugger can't break on by name or unwind through: a backtrace from
// inside the library, as from a program stopped while it waits for a
// vertical blank, ends there. With each function's start and size, GDB's
// MIPS unwinder works out a frame from the function's prologue.
//
// funcs is for the clean library only, from link.LibraryFuncs: a debugger
// over Sony's library gets no names inside it (internal/libps/CLEANROOM.md).
// The program's own sections are left as they are, and a function at or
// above the lowest of them is left out. An ELF with a .libps already comes
// back as it is.
func LibrarySymbols(data []byte, funcs []Func) ([]byte, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if f.Class != elf.ELFCLASS32 || f.ByteOrder != binary.LittleEndian {
		return nil, errors.New("ecoffelf: not a little-endian 32-bit ELF")
	}
	if f.Section(".libps") != nil || len(funcs) == 0 {
		return data, nil
	}
	var symtab *elf.Section
	symIndex := 0
	for i, s := range f.Sections {
		if s.Type == elf.SHT_SYMTAB {
			symtab, symIndex = s, i
		}
	}
	if symtab == nil {
		return nil, errors.New("ecoffelf: the ELF has no symbol table")
	}
	strIndex := int(symtab.Link)

	// The library ends below the program's own lowest section.
	end := ^uint32(0)
	for _, s := range f.Sections {
		if s.Flags&elf.SHF_ALLOC != 0 && s.Size > 0 && uint32(s.Addr) < end {
			end = uint32(s.Addr)
		}
	}
	funcs = slices.DeleteFunc(slices.Clone(funcs), func(fn Func) bool { return fn.Addr+fn.Size > end || fn.Name == "" })
	if len(funcs) == 0 {
		return data, nil
	}
	lo, hi := funcs[0].Addr, funcs[0].Addr+funcs[0].Size
	for _, fn := range funcs {
		lo, hi = min(lo, fn.Addr), max(hi, fn.Addr+fn.Size)
	}

	le := binary.LittleEndian
	section := len(f.Sections) // the index .libps gets
	syms, err := symtab.Data()
	if err != nil {
		return nil, err
	}
	strs, err := f.Sections[strIndex].Data()
	if err != nil {
		return nil, err
	}
	strs = slices.Clone(strs)
	syms = slices.Clone(syms)
	for _, fn := range funcs {
		var e [16]byte
		le.PutUint32(e[0:], uint32(len(strs)))
		le.PutUint32(e[4:], fn.Addr)
		le.PutUint32(e[8:], fn.Size)
		e[12] = byte(elf.STB_GLOBAL)<<4 | byte(elf.STT_FUNC)
		le.PutUint16(e[14:], uint16(section))
		syms = append(syms, e[:]...)
		strs = append(append(strs, fn.Name...), 0)
	}
	shstrIndex := int(le.Uint16(data[50:]))
	shstrs, err := f.Sections[shstrIndex].Data()
	if err != nil {
		return nil, err
	}
	nameAt := len(shstrs)
	shstrs = append(slices.Clone(shstrs), ".libps\x00"...)

	// The grown tables at the end of the file, then the section headers,
	// theirs pointing at them and .libps's added.
	out := slices.Clone(data)
	place := func(b []byte) uint32 {
		out = align(out, 4)
		at := uint32(len(out))
		out = append(out, b...)
		return at
	}
	shOff := int(le.Uint32(data[32:]))
	shSize := int(le.Uint16(data[46:]))
	headers := slices.Clone(data[shOff : shOff+shSize*len(f.Sections)])
	header := func(i int) []byte { return headers[i*shSize:] }
	le.PutUint32(header(symIndex)[16:], place(syms))
	le.PutUint32(header(symIndex)[20:], uint32(len(syms)))
	le.PutUint32(header(strIndex)[16:], place(strs))
	le.PutUint32(header(strIndex)[20:], uint32(len(strs)))
	le.PutUint32(header(shstrIndex)[16:], place(shstrs))
	le.PutUint32(header(shstrIndex)[20:], uint32(len(shstrs)))
	var h [40]byte
	le.PutUint32(h[0:], uint32(nameAt))
	le.PutUint32(h[4:], uint32(elf.SHT_NOBITS))
	le.PutUint32(h[8:], uint32(elf.SHF_ALLOC|elf.SHF_EXECINSTR))
	le.PutUint32(h[12:], lo)
	le.PutUint32(h[16:], uint32(len(out)))
	le.PutUint32(h[20:], hi-lo)
	le.PutUint32(h[32:], 4)
	headers = append(headers, h[:shSize]...)
	at := place(headers)
	le.PutUint32(out[32:], at)
	le.PutUint16(out[48:], uint16(len(f.Sections)+1))
	return out, nil
}

// align pads b with zeros to a multiple of n.
func align(b []byte, n int) []byte {
	for len(b)%n != 0 {
		b = append(b, 0)
	}
	return b
}

// OverLibrary reports whether the ELF is a program built over the resident
// library: whether it has the library's entry points, absolute symbols, in
// the library's range below the program's own lowest section, as the
// linker and Convert leave them. A program with the library linked in
// starts where the library would, and has none there.
func OverLibrary(data []byte) bool {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return false
	}
	low := uint64(residentEnd)
	for _, s := range f.Sections {
		if s.Flags&elf.SHF_ALLOC != 0 && s.Size > 0 && s.Addr >= residentStart {
			low = min(low, s.Addr)
		}
	}
	syms, err := f.Symbols()
	if err != nil {
		return false
	}
	for _, s := range syms {
		if s.Section == elf.SHN_ABS && s.Value >= residentStart && s.Value < low {
			return true
		}
	}
	return false
}
