package prof

import (
	"debug/elf"
	"fmt"

	"go.chrisrx.dev/psx/link"
	"go.chrisrx.dev/psx/serial"
)

// The console's memory beyond the program and the library, as a profile
// counts it: the clean monitor, the kernel's part of RAM, and the BIOS.
var (
	monitorRegion = Region{Kind: Monitor, Addr: 0x80068000, Size: 0x28000}
	kernelRegion  = Region{Kind: Kernel, Addr: 0x80000000, Size: 0x10000}
	biosRegion    = Region{Kind: Kernel, Addr: 0xbfc00000, Size: 0x80000}
)

// Regions returns the regions a profile of a program over the resident
// library counts in: the program's and the library's, which ProgramRegion
// and LibraryRegion return, and then the rest of the console's code.
func Regions(program, library Region) []Region {
	return []Region{program, library, monitorRegion, kernelRegion, biosRegion}
}

// ProgramRegion returns prog's code as a profile counts it, and adds what
// is known of it to syms: its instructions, as they are uploaded, and its
// functions and lines, from the ELF at path if there is one.
//
// It also points prog's stack below the profile's counts, for a program
// that takes its stack from the monitor. A Go program sets its own, where
// it was linked to, and one linked with its stack in the counts' memory is
// refused.
func ProgramRegion(syms *Symbols, prog *serial.Program, path string) (Region, error) {
	lo, hi := ^uint32(0), uint32(0)
	for _, seg := range prog.Segments {
		syms.AddCode(seg.Addr, seg.Data)
		lo, hi = min(lo, seg.Addr), max(hi, seg.Addr+uint32(len(seg.Data)))
	}
	prog.SP = min(prog.SP, StackTop)
	if path == "" {
		return Region{Kind: Program, Addr: lo, Size: hi - lo}, nil
	}
	f, err := elf.Open(path)
	if err != nil {
		return Region{}, err
	}
	defer f.Close()
	if err := syms.AddELF(f, true); err != nil {
		return Region{}, err
	}
	// Only the code is counted, where the ELF says which that is.
	if text := f.Section(".text"); text != nil && text.Size > 0 {
		lo, hi = uint32(text.Addr), uint32(text.Addr+text.Size)
	}
	symbols, _ := f.Symbols()
	for _, s := range symbols {
		if s.Name == "_stack_top" && s.Value > StackTop {
			return Region{}, fmt.Errorf("%s has its stack at %08x, in the memory a profile's counts take, from %08x: yaroze profile links a package it is given with the stack below", path, s.Value, uint32(BufferAddr))
		}
	}
	return Region{Kind: Program, Addr: lo, Size: hi - lo}, nil
}

// LibraryRegion returns the resident library as a profile counts it, and
// adds what is known of it to syms. clean says the library in the
// console's memory is the clean one, built in (link.IsLibrary), whose
// functions and instructions are then known. Of Sony's, only the entry
// points the program's ELF names are, and the library is taken to reach as
// far as the monitor.
func LibraryRegion(syms *Symbols, clean bool) (Region, error) {
	region := Region{Kind: Library, Addr: link.LibraryStart, Size: monitorRegion.Addr - link.LibraryStart}
	if !clean {
		return region, nil
	}
	funcs, err := link.LibraryFuncs()
	if err != nil || len(funcs) == 0 {
		return region, err
	}
	end := uint32(link.LibraryStart)
	for _, fn := range funcs {
		syms.AddFuncs(Func{Name: fn.Name, Addr: fn.Addr, Size: fn.Size})
		end = max(end, fn.Addr+fn.Size)
	}
	region.Size = end - link.LibraryStart
	libps, err := link.Libps()
	if err != nil {
		return region, err
	}
	for _, s := range libps.Sections {
		syms.AddCode(s.Addr, s.Data)
	}
	return region, nil
}

// heavyShare is the share of a profile's samples in a bucket of the
// library from which the function it is in has its callers looked for.
const heavyShare = 0.002

// ScanLibrary finds the functions of the resident library that p's samples
// fell in from the library's own instructions, read with read from the
// console, and adds them to syms (Symbols.Scan), and for those with no name
// that took much of the time, the function that calls them
// (Symbols.Callers). It is for a library that is not the clean one, whose
// entry points are all that is known: only the code around the samples is
// read, and it is kept nowhere but in syms.
func (p *Profile) ScanLibrary(syms *Symbols, read Memory) error {
	for i, region := range p.Regions {
		if region.Kind != Library || i >= len(p.Counts) {
			continue
		}
		r := p.Ranges[i]
		var addrs, heavy []uint32
		for bucket, count := range p.Counts[i] {
			if count == 0 {
				continue
			}
			// The bucket's first instruction and its last, which may be
			// two functions'.
			addr := r.Addr + uint32(bucket)<<r.Shift
			addrs = append(addrs, addr, addr+1<<r.Shift-4)
			if float64(count) >= heavyShare*float64(p.Stats.Samples) {
				heavy = append(heavy, addr)
			}
		}
		if err := syms.Scan(read, "library", region.Addr, region.Size, addrs); err != nil {
			return err
		}
		if err := syms.Callers(heavy); err != nil {
			return err
		}
	}
	return nil
}
