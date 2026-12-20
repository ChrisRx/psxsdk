package link

import (
	"testing"

	"go.chrisrx.dev/x/assert"
)

// TestLibraryFuncs reads the built-in image's functions, which are the
// image's own: the table names the image built in.
func TestLibraryFuncs(t *testing.T) {
	funcs, err := LibraryFuncs()
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, true, len(funcs) > 100, len(funcs))
	found := false
	for _, f := range funcs {
		assert.Equal(t, true, f.Addr >= LibraryStart && f.Addr+f.Size <= 0x80090000, f.Name)
		if f.Name == "VSync" {
			found = true
		}
	}
	assert.Equal(t, true, found, "VSync")

	libps, err := Libps()
	assert.NoError(t, err)
	var start []byte
	for _, s := range libps.Sections {
		if s.Addr == LibraryStart {
			start = s.Data[:256]
		}
	}
	assert.Equal(t, true, IsLibrary(start))
	other := append([]byte(nil), start...)
	other[100] ^= 1
	assert.Equal(t, false, IsLibrary(other), "another library")
}
