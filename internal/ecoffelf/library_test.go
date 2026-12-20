package ecoffelf

import (
	"bytes"
	"cmp"
	"debug/elf"
	"os"
	"path/filepath"
	"testing"

	"go.chrisrx.dev/x/assert"
)

// TestLibrarySymbols adds library functions to a program built over the
// resident library, in .libps, and leaves the program as it was.
func TestLibrarySymbols(t *testing.T) {
	path := filepath.Join(cmp.Or(os.Getenv("PSX_DISCS"), "../../.build"), "debug", "steps-resident.elf")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("no build of steps-resident (task build:debug): %v", err)
	}
	assert.Equal(t, true, OverLibrary(data))
	funcs := []Func{
		{Name: "libps_wait", Addr: 0x80020000, Size: 0x40},
		{Name: "VSync", Addr: 0x80020040, Size: 0x80},
		// In the program's own space, so left out.
		{Name: "past", Addr: 0x80090000, Size: 0x10},
	}
	out, err := LibrarySymbols(data, funcs)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	e, err := elf.NewFile(bytes.NewReader(out))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	lib := e.Section(".libps")
	if lib == nil {
		t.Fatal("no .libps")
	}
	assert.Equal(t, elf.SHT_NOBITS, lib.Type)
	assert.Equal(t, uint64(0x80020000), lib.Addr)
	assert.Equal(t, uint64(0xc0), lib.Size)

	syms, err := e.Symbols()
	assert.NoError(t, err)
	byName := map[string]elf.Symbol{}
	for _, s := range syms {
		if s.Section == elf.SectionIndex(len(e.Sections)-1) {
			byName[s.Name] = s
		}
	}
	assert.Equal(t, uint64(0x80020040), byName["VSync"].Value)
	assert.Equal(t, uint64(0x80), byName["VSync"].Size)
	assert.Equal(t, elf.STT_FUNC, elf.ST_TYPE(byName["VSync"].Info))
	_, past := byName["past"]
	assert.Equal(t, false, past)

	// The program as it was.
	orig, _ := elf.NewFile(bytes.NewReader(data))
	assert.Equal(t, orig.Entry, e.Entry)
	want, _ := orig.Section(".text").Data()
	got, _ := e.Section(".text").Data()
	assert.Equal(t, want, got)
	origSyms, _ := orig.Symbols()
	assert.Equal(t, len(origSyms)+2, len(syms))
	// And done once.
	again, err := LibrarySymbols(out, funcs)
	assert.NoError(t, err)
	assert.Equal(t, len(out), len(again))
}
