package yaroze

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"go.chrisrx.dev/psx/internal/cproject"
	"go.chrisrx.dev/psx/internal/gdbserver"
	"go.chrisrx.dev/psx/internal/prof"
	"go.chrisrx.dev/psx/link"
	"go.chrisrx.dev/psx/serial"
)

// profileFlags are the profile command's own flags.
type profileFlags struct {
	discFlags
	port     string
	baud     int
	raise    bool
	takeOver bool
	rate     int
	length   time.Duration

	// in is where an Enter is read from, which asks for a report, and out
	// where the reports are written.
	in  io.Reader
	out io.Writer
}

func profileCommand() *cobra.Command {
	f := profileFlags{in: os.Stdin, out: os.Stdout}
	cmd := &cobra.Command{
		Use:   "profile --port DEVICE [flags] [package | program]",
		Short: "run a program on a console and say where its time goes",
		Long: `profile runs a program on a console, at the other end of the serial cable,
and says where its time went: how much to the program's own code, to
geometry, to the library, to waiting for the GPU and to waiting for the
vertical blank, then function by function, and how busy the GPU was.

The console's monitor samples the program as it runs: a thousand times a
second, root counter 2 interrupts it, and the monitor counts where it was
and whether the GPU was drawing. A place's share of the samples is its share
of the time, and the report gives that as cycles a frame too. It takes the
clean monitor, which yaroze uploads in place of Sony's as debug does, and
costs the program about 3% of its speed.

A sample in the library is also counted to the call the program made that
it is under, which the monitor finds from the return address register and
the program's stack. The report's last table is the library's time by that
call, and the time under a call to DrawSync or VSync is the time waiting
for the GPU or for the vertical blank, whichever of the library's routines
it was spent in.

Given a package, the current directory's if nothing is given, it builds it
for the library the console has in memory, with the line tables kept, and
writes the ELF to the package's name with .elf. Given a program built
already, an ELF or an ECOFF, it profiles that, and names functions from its
symbols. A PSX-EXE has none: --elf names the ELF that has them.

While the program runs, Enter prints a report of the time since the last
one and starts counting again: press it when a slow scene starts and again
when it ends. Control-C prints a last report and sends the console back
to the monitor. --for does that after a time.

The counts are kept in the top 128K of the console's memory, from
801E0000, so the program's stack starts below that. A package is linked
that way. A program built already is started with its stack there, which
is no use to one that sets its own stack or keeps something at the top of
memory: profile refuses a Go program built without that, and cannot tell
for another.

Under the Net Yaroze boot disc's library, which has no table of its
functions, each report reads the library's code around the places the
samples fell and finds the functions there from their instructions. One
with no entry point is named by its address, with the function that calls
it if only one does. Nothing read from the library is saved.

What a profile cannot see:

  - The program with interrupts off. A sample due then is taken when they
    come back on, and counted there. One due while an interrupt's handlers
    ran, a vertical blank's callback or the library's sound, is counted
    as the handlers'.
  - Geometry is the code within four instructions of one of the GTE's.
    The rest of a function that transforms is counted as the program's.
  - A program that uses root counter 2's interrupt cannot be profiled.

  yaroze profile --port /dev/ttyUSB0 ./mygame
  yaroze profile --port /dev/ttyUSB0 --for 30s mygame.elf`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			defer f.close()
			if f.port == "" {
				return errors.New("profile samples a program on a console: --port names its serial device (psxemu --profile is the emulator's)")
			}
			arg := "."
			if len(args) == 1 {
				arg = args[0]
			}
			return f.run(cmd.Context(), arg)
		},
	}
	f.buildFlags.register(cmd)
	fl := cmd.Flags()
	fl.StringVar(&f.elf, "elf", "", "the ELF to write a package's symbols to, or to read a program's from")
	fl.StringVarP(&f.port, "port", "p", "", "DEVICE[,BAUD]: the serial device the console's monitor is on")
	fl.IntVarP(&f.baud, "baud", "B", 0, "the serial device's speed, found by asking the monitor if neither this nor --port gives one")
	fl.BoolVar(&f.raise, "raise-baud", true, "raise the line to 115200 bps for the session with the monitor's baud command, leaving the memory card's speed as it is")
	fl.BoolVar(&f.takeOver, "take-over", true, "replace Sony's monitor with the clean one, which has the profiler")
	fl.IntVar(&f.rate, "rate", 0, "samples a second, from 65 to 8000; about 1000 if not given")
	fl.DurationVar(&f.length, "for", 0, "how long to profile before the last report, such as 30s; until Control-C if not given")
	return cmd
}

// The slowest and fastest root counter 2 samples: the counter is 16 bits
// of the system clock's eighth, and a sample costs some 1,000 cycles on a
// console.
const (
	slowestRate = 65
	fastestRate = 8000
)

// period is the sampler's period for the --rate flag, in the counter's
// ticks.
func (f *profileFlags) period() (uint32, error) {
	if f.rate == 0 {
		return prof.Period, nil
	}
	if f.rate < slowestRate || f.rate > fastestRate {
		return 0, fmt.Errorf("--rate %d: the sampler takes from %d to %d samples a second", f.rate, slowestRate, fastestRate)
	}
	return uint32(33868800/serial.ProfileTick/f.rate) - 1, nil
}

// stackTarget writes a TinyGo target file into dir that links a program
// with its stack below a profile's counts, and returns its name.
func stackTarget(dir string) (string, error) {
	name := filepath.Join(dir, "profile.json")
	target := fmt.Sprintf(`{"inherits": ["playstation"], "ldflags": ["--defsym=__stack_top=%#x"]}`, prof.StackTop)
	return name, os.WriteFile(name, []byte(target), 0o644)
}

// run profiles arg on the console.
func (f *profileFlags) run(ctx context.Context, arg string) error {
	period, err := f.period()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "yaroze-profile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// A Go package is linked with its stack below the profile's counts. A
	// C program takes its stack from the monitor.
	if fi, err := os.Stat(arg); err == nil && fi.IsDir() && !cproject.Is(arg) && f.target == "" {
		if f.target, err = stackTarget(tmp); err != nil {
			return err
		}
	}
	d, err := f.prepare(ctx, arg, tmp, true)
	if err != nil {
		return err
	}
	if d.disc != "" {
		return errors.New("a disc cannot be uploaded to a console: give the program")
	}
	prog, err := serial.OpenProgram(d.file)
	if err != nil {
		return err
	}
	port, device, baud, err := openConsole(ctx, f.port, f.baud, f.raise, true)
	if err != nil {
		return err
	}
	defer port.Close()
	fmt.Fprintf(os.Stderr, "yaroze: uploading to %s at %d bps\n", device, baud)
	opts := gdbserver.HSSOptions{Start: gdbserver.StartAuto, Log: os.Stderr}
	if f.takeOver {
		if opts.TakeOver, err = takeOverMonitor(baud); err != nil {
			return err
		}
	}
	return f.profile(ctx, port, prog, d.elf, period, opts)
}

// profile uploads prog to the console on port, whose symbols are in the
// ELF at elf if that is not empty, and samples it, every period ticks of
// root counter 2, until it is told to stop.
func (f *profileFlags) profile(ctx context.Context, port *serial.Port, prog *serial.Program, elf string, period uint32, opts gdbserver.HSSOptions) error {
	var syms prof.Symbols
	program, err := prof.ProgramRegion(&syms, prog, elf)
	if err != nil {
		return err
	}
	if elf == "" {
		fmt.Fprintln(os.Stderr, "yaroze: with no ELF given (--elf), the profile has no functions' names, only addresses")
	}
	h, err := gdbserver.StartHSS(ctx, port, prog, opts)
	if err != nil {
		return err
	}
	if !h.Stoppable() {
		return errors.New("the monitor is Sony's, which has no profiler: without --take-over=false, yaroze uploads the clean one in its place")
	}
	// From here the console is left at the monitor's prompt, whatever
	// happens.
	defer func() {
		if h.Kill(context.WithoutCancel(ctx)) == nil {
			fmt.Fprintln(os.Stderr, "yaroze: the console is back at the clean monitor's prompt")
		}
	}()
	if !h.Has("prof") {
		return errors.New("the console's clean monitor is from before the profiler: reset the console to Sony's monitor, which yaroze replaces with this one, or boot a newer disc of the clean one")
	}
	h.SetOutput(os.Stdout)

	mem, err := h.ReadMemory(ctx, link.LibraryStart, libraryProbe)
	if err != nil {
		return err
	}
	clean := link.IsLibrary(mem)
	if !clean {
		fmt.Fprintln(os.Stderr, "yaroze: the library in the console's memory is not the clean one: its functions are found from its code where the samples fall, and one with no entry point is named by its address")
	}
	library, err := prof.LibraryRegion(&syms, clean)
	if err != nil {
		return err
	}
	p, err := prof.New(prof.Regions(program, library), period)
	if err != nil {
		return err
	}
	return f.sample(ctx, h, p, &syms, !clean)
}

// sample runs the stopped program sampled, and reports each time it is
// asked to, by Enter, and for the last time by Control-C, or once --for's
// time is up, or when the program stops by itself. With scan, the library
// is one whose functions no table gives, and each report first finds those
// its samples fell in, from the library's code in the console's memory.
func (f *profileFlags) sample(ctx context.Context, h *gdbserver.HSS, p *prof.Profile, syms *prof.Symbols, scan bool) error {
	d := h.Debugger()
	var last atomic.Bool
	end := func() {
		last.Store(true)
		h.Interrupt()
	}
	interceptInterrupts(ctx, end)
	go func() {
		for in := bufio.NewScanner(f.in); in.Scan(); {
			h.Interrupt()
		}
	}()
	fmt.Fprintf(os.Stderr, "yaroze: sampling every %d cycles: Enter reports and starts again, Control-C reports and ends\n", p.Cycles())
	if f.length > 0 {
		defer time.AfterFunc(f.length, end).Stop()
	}
	for {
		if err := p.Start(ctx, d); err != nil {
			return err
		}
		if err := h.Continue(ctx); err != nil {
			return err
		}
		stop, err := h.Wait(ctx)
		if err != nil {
			return err
		}
		if stop.Signal != gdbserver.SIGINT {
			pc, _ := h.ReadRegister(ctx, gdbserver.RegPC)
			fmt.Fprintf(os.Stderr, "yaroze: the program stopped by itself at %08x, with signal %d\n", pc, stop.Signal)
			last.Store(true)
		}
		if err := p.Stop(ctx, d); err != nil {
			return err
		}
		if scan {
			read := func(addr uint32, n int) ([]byte, error) { return h.ReadMemory(ctx, addr, n) }
			if err := p.ScanLibrary(syms, read); err != nil {
				fmt.Fprintf(os.Stderr, "yaroze: the library's functions were not all found: %v\n", err)
			}
		}
		fmt.Fprintln(f.out)
		p.Report(f.out, syms)
		if last.Load() {
			return nil
		}
	}
}
