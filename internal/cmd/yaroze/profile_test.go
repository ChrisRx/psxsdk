package yaroze

import (
	"bytes"
	"cmp"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.chrisrx.dev/x/assert"

	"go.chrisrx.dev/psx/emu/emutest"
	"go.chrisrx.dev/psx/internal/gdbserver"
	"go.chrisrx.dev/psx/internal/prof"
	"go.chrisrx.dev/psx/serial"
)

// enter is a terminal at which Enter is pressed once, a time after it is
// first read from, which is when the sampling starts.
type enter struct {
	after   time.Duration
	pressed bool
	done    <-chan struct{}
}

func (e *enter) Read(p []byte) (int, error) {
	if e.pressed {
		<-e.done
		return 0, io.EOF
	}
	time.Sleep(e.after)
	e.pressed = true
	p[0] = '\n'
	return 1, nil
}

// TestProfile profiles a program as yaroze profile does once it has opened
// the console's port, with the clean monitor in the emulator for the
// console: an Enter prints a report and the sampling goes on, --for's time
// prints the last, and the console is left at the monitor's prompt.
func TestProfile(t *testing.T) {
	build := cmp.Or(os.Getenv("PSX_DISCS"), "../../../.build")
	cue := filepath.Join(build, "monitor", "monitor.cue")
	elf := filepath.Join(build, "serial", "profile.elf")
	for _, path := range []string{cue, elf} {
		if _, err := os.Stat(path); err != nil {
			t.Skipf("no build of %s: %v", path, err)
		}
	}
	m := emutest.Boot(t, emutest.BIOS(emutest.BIOSFromEnv(t)), emutest.Disc(cue))
	line := m.ConnectSerial()
	m.RunUntil(func() bool { return m.Bus.Read16(0x1f80105a)&0x20 != 0 }, 60*emutest.Second, "the monitor to raise RTS")
	port := serial.NewPort(line)
	prog, err := serial.OpenProgram(elf)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	var out bytes.Buffer
	f := profileFlags{
		length: 3 * time.Second,
		in:     &enter{after: time.Second, done: t.Context().Done()},
		out:    &out,
	}
	err = f.profile(t.Context(), port, prog, elf, prof.Period, gdbserver.HSSOptions{Start: gdbserver.StartAuto})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	t.Log(out.String())
	reports := strings.Split(out.String(), " samples in ")[1:]
	assert.Equal(t, 2, len(reports), "a report for the Enter and one at the end")
	for _, report := range reports {
		for _, want := range []string{"main.work", "main.transform", "waiting for the vertical blank", "libps_wait_blanks"} {
			assert.Equal(t, true, strings.Contains(report, want), "no %s in a report", want)
		}
	}
	_, err = port.ReadUntil(t.Context(), "Communication baud rate")
	assert.NoError(t, err, "the monitor starts again")
}
