package link

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

// libpsFuncsGz is the table of the clean library image's functions, gzipped,
// which task image writes with internal/libps/image/funcs: its first line
// names the image by the SHA-256 of libps.exe, and each line after is a
// function's address and size in hexadecimal and its name.
//
//go:embed libps.funcs.gz
var libpsFuncsGz []byte

// A LibraryFunc is a function of the clean library image.
type LibraryFunc struct {
	Name       string
	Addr, Size uint32
}

// LibraryFuncs returns the functions of the clean library image built in,
// for a debugger to name them and unwind through them in a program that
// runs over it. It returns none when PSX_LIBPS_IMAGE names another image,
// or when the table is not the built-in image's, from an image rebuilt
// without it.
var LibraryFuncs = sync.OnceValues(func() ([]LibraryFunc, error) {
	if os.Getenv("PSX_LIBPS_IMAGE") != "" {
		return nil, nil
	}
	exe, err := gunzip(libpsGz)
	if err != nil {
		return nil, err
	}
	table, err := gunzip(libpsFuncsGz)
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(table))
	if !sc.Scan() || sc.Text() != fmt.Sprintf("libps %x", sha256.Sum256(exe)) {
		return nil, nil
	}
	var funcs []LibraryFunc
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			return nil, fmt.Errorf("link: libps.funcs: %q", sc.Text())
		}
		addr, err1 := strconv.ParseUint(f[0], 16, 32)
		size, err2 := strconv.ParseUint(f[1], 16, 32)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("link: libps.funcs: %q", sc.Text())
		}
		funcs = append(funcs, LibraryFunc{Name: f[2], Addr: uint32(addr), Size: uint32(size)})
	}
	return funcs, sc.Err()
})

// LibraryStart is where the resident library starts in memory.
const LibraryStart = 0x80010000

// IsLibrary reports whether mem, read from memory at LibraryStart, is the
// start of the clean library image built in: what a console that booted
// the clean monitor's disc has in memory, as against Sony's library under
// the boot disc's.
func IsLibrary(mem []byte) bool {
	libps, err := Libps()
	if err != nil || os.Getenv("PSX_LIBPS_IMAGE") != "" || len(mem) == 0 {
		return false
	}
	for _, s := range libps.Sections {
		if s.Addr == LibraryStart && len(mem) <= len(s.Data) {
			return bytes.Equal(mem, s.Data[:len(mem)])
		}
	}
	return false
}

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}
