// Command funcs writes the table of the clean library image's functions
// that link.LibraryFuncs reads, for a debugger to name and unwind through
// them: a first line with the SHA-256 of the image's PSX-EXE it goes with,
// then a line for each function, its address and size in hexadecimal and
// its name. task image runs it on the image's ELF, which has the
// functions' symbols, and the EXE made from it.
//
//	go run ./internal/libps/image/funcs image.elf libps.exe > funcs.txt
package main

import (
	"cmp"
	"crypto/sha256"
	"debug/elf"
	"fmt"
	"os"
	"slices"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: funcs IMAGE.elf LIBPS.exe")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "funcs:", err)
		os.Exit(1)
	}
}

func run(elfPath, exePath string) error {
	exe, err := os.ReadFile(exePath)
	if err != nil {
		return err
	}
	f, err := elf.Open(elfPath)
	if err != nil {
		return err
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		return err
	}
	syms = slices.DeleteFunc(syms, func(s elf.Symbol) bool {
		return elf.ST_TYPE(s.Info) != elf.STT_FUNC || s.Size == 0 || s.Name == ""
	})
	slices.SortStableFunc(syms, func(a, b elf.Symbol) int { return cmp.Compare(a.Value, b.Value) })
	fmt.Printf("libps %x\n", sha256.Sum256(exe))
	for _, s := range syms {
		fmt.Printf("%08x %x %s\n", s.Value, s.Size, s.Name)
	}
	return nil
}
