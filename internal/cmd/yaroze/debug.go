package yaroze

import (
	"bytes"
	"cmp"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.chrisrx.dev/psx/emu"
	"go.chrisrx.dev/psx/emu/openbios"
	"go.chrisrx.dev/psx/format/ecoff"
	"go.chrisrx.dev/psx/format/psx"
	"go.chrisrx.dev/psx/internal/ecoffelf"
	"go.chrisrx.dev/psx/internal/gdbserver"
	"go.chrisrx.dev/psx/internal/project"
	"go.chrisrx.dev/psx/internal/psxplay"
	"go.chrisrx.dev/psx/internal/toolchain"
	"go.chrisrx.dev/psx/internal/ttyout"
	"go.chrisrx.dev/psx/link"
	"go.chrisrx.dev/psx/serial"
)

// bootBudget bounds the instructions the BIOS may take to reach its shell,
// where an executable is loaded.
const bootBudget = 50_000_000

// debugFlags are the debug command's own flags.
type debugFlags struct {
	discFlags
	listen    string
	port      string
	baud      int
	start     string
	takeOver  bool
	raise     bool
	play      psxplay.Options
	headless  bool
	fast      bool
	packets   bool
	serveOnly bool   // only serve the remote protocol, as for GDB
	dap       string // serve Delve's debug adapter protocol here instead of its prompt
}

// A debugged program: what to run, and the ELF that holds its symbols.
type debugged struct {
	disc  string    // a cue sheet for the drive
	exe   *psx.File // an executable to load when the BIOS reaches its shell
	elf   string    // the ELF GDB reads, if there is one
	file  string    // the program's file, for uploading it
	entry uint32    // where the program is first stopped, if known
	title string
}

func debugCommand() *cobra.Command {
	var f debugFlags
	cmd := &cobra.Command{
		Use:   "debug [flags] [package | program | disc.cue]",
		Short: "run a program stopped and debug it, with Delve here or GDB",
		Long: `debug runs a program stopped at its first instruction and debugs it. A
Go program is debugged with Delve, built in: its prompt opens here, or with
--dap its debug adapter protocol is served for an editor, which needs no
more in its launch configuration than to connect. Any other program, in C
or C++ or an ECOFF, is debugged with GDB, whose prompt opens here: GDB for
WebAssembly (gdb-wasi), downloaded the first time and kept in the cache
directory, or the gdb.wasm YAROZE_GDB names. Control-C stops the running
program, and two within half a second end debug.

Either way the program is served with GDB's remote protocol too, which GDB
speaks with target remote and other debuggers do too. With --serve that is
all debug does, and it says what to type in GDB.

Given a package, the current directory's if nothing is given, it builds it
as build does with --debug, which keeps the line tables and the variables'
places, and writes the ELF that holds them, which GDB reads, to the
package's name with .elf, or the file --elf names. Given a program built
already, an ELF from build --debug or a PSX-EXE, it debugs that, and given
a disc's cue sheet, that disc, with --elf naming the ELF of the program on
it, for where it starts: without one the machine is stopped at the BIOS's
first instruction.

The program runs in the emulator, in a window as run has it, on a disc
with its files as disc builds it, or with --headless with no window. The
debugger works the emulated machine itself: a step is one instruction, and
a breakpoint writes nothing into the program.

With --port the program is on a console, at the other end of the serial
cable, with the monitor at its prompt: the Net Yaroze boot disc's, or the
clean one. The package is built for the library the console has in memory
(--libps resident), uploaded as sio does it, and debugged through the
monitor's remote debugger, the one the Net Yaroze's own gdb used. --start
says how it is started:

  auto    go on the clean monitor, which yaroze asks the monitor about.
          Sony's monitor is first replaced with the clean one, uploaded
          over the cable, about 100KB, with Sony's library kept as the
          boot disc left it. The console then stays on the clean monitor
          until it is reset. With --take-over=false the program is
          started with rdb under Sony's monitor instead. This is the
          default.
  go      with the monitor's go command and a breakpoint at the first
          instruction. The clean monitor stops such a program for the
          debugger, there and whenever Control-C asks.
  rdb     with the monitor's rdb command, which Sony's monitor has too.
          The program cannot be stopped once it runs, short of a
          breakpoint or a fault.
  attach  nothing is uploaded: the program the clean monitor's go started
          earlier is stopped where it is.

  yaroze debug ./mygame
  yaroze debug --headless mygame.elf
  yaroze debug --port /dev/ttyUSB0,115200 ./mygame`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			defer f.close()
			arg := "."
			if len(args) == 1 {
				arg = args[0]
			}
			if f.port != "" {
				return f.debugSerial(cmd, arg, len(args) == 1)
			}
			return f.debugEmulator(cmd, arg)
		},
	}
	f.discFlags.register(cmd)
	fl := cmd.Flags()
	fl.Lookup("debug").Hidden = true // always on here
	fl.Lookup("elf").Usage = "the ELF to write when building a package, the package's name with .elf if not given, or the ELF of the program on a disc given"
	fl.StringVar(&f.listen, "listen", "localhost:1234", "the address to wait for the debugger on")
	fl.StringVarP(&f.port, "port", "p", "", "DEVICE[,BAUD]: debug on the console on this serial device, through its monitor, rather than in the emulator")
	fl.IntVarP(&f.baud, "baud", "B", 0, "the serial device's speed, found by asking the monitor if neither this nor --port gives one (115200 for --start attach, which can't ask)")
	fl.BoolVar(&f.raise, "raise-baud", true, "with --port, raise the line to 115200 bps for the session with the monitor's baud command, leaving the memory card's speed as it is")
	fl.StringVar(&f.start, "start", gdbserver.StartAuto, "with --port, how the program is started: auto, go, rdb or attach")
	fl.BoolVar(&f.takeOver, "take-over", true, "with --port and --start auto, replace Sony's monitor with the clean one, which can stop the program; false starts it with rdb under Sony's")
	// The window's flags, as run has them, less those for what debug does
	// its own way.
	f.play.AddFlags(fl)
	for _, name := range []string{"exe", "fast-start", "break"} {
		fl.Lookup(name).Hidden = true
	}
	fl.BoolVar(&f.headless, "headless", false, "run the emulator with no window")
	fl.BoolVar(&f.fast, "fast", false, "with --headless, run as fast as the host does rather than at a console's pace")
	fl.BoolVar(&f.packets, "packets", false, "print each packet to and from the debugger")
	fl.BoolVar(&f.serveOnly, "serve", false, "only wait for a debugger such as GDB, without debugging a Go program with Delve here")
	fl.StringVar(&f.dap, "dap", "", "for a Go program, serve Delve's debug adapter protocol on this address, for an editor, in place of its prompt")
	return cmd
}

// prepare makes arg into what to debug: a package built, into dir for what
// is not kept, or a program or a disc as it is. resident says the program
// is for a console's monitor, built over the library in its memory, with
// no disc.
func (f *discFlags) prepare(ctx context.Context, arg, dir string, resident bool) (*debugged, error) {
	d := &debugged{title: "yaroze debug - " + filepath.Base(arg)}
	ext := filepath.Ext(arg)
	if fi, err := os.Stat(arg); err != nil {
		return nil, err
	} else if fi.IsDir() {
		if !isBuildable(arg) {
			return nil, fmt.Errorf("%s has no Go package or C project to build", arg)
		}
		name, err := pkgName(arg)
		if err != nil {
			return nil, err
		}
		f.debug = true
		d.elf = cmp.Or(f.elf, name+".elf")
		d.file = d.elf
		d.title = "yaroze debug - " + name
		if resident {
			f.libps = "resident"
			if err := f.build(ctx, arg, "", d.elf); err != nil {
				return nil, err
			}
		} else {
			f.elf = d.elf
			if err := f.disc(ctx, arg, filepath.Join(dir, name+".bin"), io.Discard); err != nil {
				return nil, err
			}
			d.disc = filepath.Join(dir, name+".cue")
		}
	} else if strings.EqualFold(ext, ".cue") || strings.EqualFold(ext, ".zip") {
		if ok, err := project.ZipHasCue(arg); strings.EqualFold(ext, ".zip") && (err != nil || !ok) {
			return nil, cmp.Or(err, fmt.Errorf("%s holds no cue sheet", arg))
		}
		d.disc, d.elf = arg, f.elf
	} else {
		data, err := os.ReadFile(arg)
		if err != nil {
			return nil, err
		}
		d.file = arg
		// An ECOFF, as GCC 2.95.3 builds, has its symbols in a form current
		// debuggers cannot read: they read an ELF with DWARF made from it
		// instead, written beside it, and the program runs as it is.
		if f.elf == "" {
			if conv, err := debugELFOf(arg, data); err != nil {
				return nil, err
			} else if conv != "" {
				f.elf = conv
			}
		}
		switch {
		case resident && link.IsExecutable(data) && !link.IsPSXEXE(data):
			// Uploaded as it is, over the console's library.
			d.elf = cmp.Or(f.elf, arg)
		case link.IsPSXEXE(data):
			if d.exe, err = psx.Open(arg); err != nil {
				return nil, err
			}
			d.elf, d.entry = f.elf, d.exe.PC0
		case link.IsExecutable(data):
			if d.exe, err = link.Runnable(arg, f.loads...); err != nil {
				return nil, err
			}
			img, err := link.LoadImage(arg)
			if err != nil {
				return nil, err
			}
			d.elf, d.entry = cmp.Or(f.elf, arg), img.Entry
		default:
			return nil, fmt.Errorf("%s is not a package, a disc, a PSX-EXE, an ECOFF or an ELF", arg)
		}
	}
	// Where a program on a disc, or one a console starts, begins is in its
	// ELF, if what holds its symbols is one.
	if d.elf != "" && d.entry == 0 {
		if e, err := elf.Open(d.elf); err == nil {
			d.entry = uint32(e.Entry)
			e.Close()
		} else if d.disc != "" {
			return nil, err
		}
	}
	return d, nil
}

// serve waits for debuggers on the listen address and serves them t. A Go
// program is debugged with Delve here, and any other with GDB here, unless
// --serve says to only wait, having said what to type in GDB. options are
// more of GDB's arguments, before its target remote.
func (f *debugFlags) serve(ctx context.Context, t gdbserver.Target, d *debugged, where string, options ...string) error {
	l, err := net.Listen("tcp", f.listen)
	if err != nil {
		return err
	}
	defer l.Close()
	// The clean library's functions, for backtraces through it, when it is
	// the one in memory.
	if elf, done, err := libraryELF(ctx, t, d.elf); err != nil {
		return err
	} else if elf != d.elf {
		defer done()
		copied := *d
		copied.elf = elf
		d = &copied
	}
	s := gdbserver.New(t)
	// GDB or Delve here is the whole session: when it goes, by quit or
	// detach, a console goes back to its monitor. With --serve the
	// program is left running for the next debugger.
	s.EndOnDetach = !f.serveOnly
	s.Stdout = os.Stdout
	if f.packets {
		s.Logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, "gdb: "+format+"\n", args...) }
	}
	pc, _ := t.ReadRegister(ctx, gdbserver.RegPC)
	if !f.serveOnly && d.elf != "" && isGoProgram(d.elf) {
		return f.serveDelve(ctx, s, l, d, pc, where)
	}
	if !f.serveOnly && f.dap == "" {
		err := f.serveGDB(ctx, s, l, d, pc, where, options)
		if !errors.Is(err, toolchain.ErrNoGDB) {
			return err
		}
		fmt.Fprintf(os.Stderr, "yaroze: %v\n", err)
	}
	var shown strings.Builder
	for i := 0; i+1 < len(options); i += 2 {
		fmt.Fprintf(&shown, " %s '%s'", options[i], options[i+1])
	}
	fmt.Fprintf(os.Stderr, `yaroze: the program is stopped at %08x, %s
yaroze: waiting for a debugger on %s; in another terminal:

    gdb %s%s -ex 'target remote %s'

`, pc, where, l.Addr(), cmp.Or(d.elf, "PROGRAM.elf"), shown.String(), l.Addr())
	if d.elf == "" {
		fmt.Fprintln(os.Stderr, "yaroze: with no ELF given (--elf), GDB has no symbols or source lines")
	}
	err = s.Serve(ctx, l)
	if errors.Is(err, gdbserver.ErrKilled) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// debugEmulator debugs arg in the emulator.
func (f *debugFlags) debugEmulator(cmd *cobra.Command, arg string) error {
	ctx := cmd.Context()
	tmp, err := os.MkdirTemp("", "yaroze-debug-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	d, err := f.prepare(ctx, arg, tmp, false)
	if err != nil {
		return err
	}

	// attach makes the machine the debugger's, run to the program's first
	// instruction.
	attach := func(m *emu.Machine) (*gdbserver.Emulator, error) {
		e := gdbserver.NewEmulator(m)
		e.Fast = f.fast
		if d.entry != 0 && m.CPU.PC != d.entry {
			if err := e.RunTo(d.entry); err != nil {
				return nil, err
			}
		}
		return e, nil
	}
	if f.headless {
		bios := openbios.Image
		if f.play.BIOS != "" {
			if bios, err = os.ReadFile(f.play.BIOS); err != nil {
				return err
			}
		}
		m, err := emu.New(bios)
		if err != nil {
			return err
		}
		// What the BIOS prints as it boots, with --bios-log; the server
		// takes the output over once the program is stopped at its start.
		tty := ttyout.New(os.Stdout, f.play.BIOSLog)
		m.TTY = tty
		if d.disc != "" {
			disc, err := emu.OpenDisc(d.disc)
			if err != nil {
				return err
			}
			defer disc.Close()
			m.InsertDisc(disc)
		}
		if f.play.Card != "" {
			card, err := emu.OpenMemoryCard(f.play.Card)
			if err != nil {
				return err
			}
			m.InsertCard(1, card)
			defer func() { os.WriteFile(f.play.Card, card.Data(), 0o644) }()
		}
		if d.exe != nil {
			if err := m.SideloadEXE(d.exe, bootBudget); err != nil {
				return err
			}
			tty.Start()
		}
		e, err := attach(m)
		if err != nil {
			return err
		}
		return f.serve(ctx, e, d, "in the emulator")
	}

	play := f.play
	play.Disc, play.Title, play.Breaks = d.disc, d.title, nil
	if d.exe != nil {
		play.EXE = filepath.Join(tmp, "PROGRAM.EXE")
		if err := d.exe.WriteFile(play.EXE); err != nil {
			return err
		}
	}
	// The window has the main goroutine, and runs the machine's frames; the
	// server has its own, and closes the window when it is done.
	served := make(chan error, 1)
	play.Debug = func(m *emu.Machine) (func() error, error) {
		e, err := attach(m)
		if err != nil {
			return nil, err
		}
		e.Driven = true
		go func() { served <- f.serve(ctx, e, d, "in the emulator") }()
		return func() error {
			select {
			case err := <-served:
				served <- err
				return psxplay.ErrClose
			default:
			}
			e.RunFrame()
			return nil
		}, nil
	}
	if err := psxplay.Run(play); err != nil {
		return err
	}
	select {
	case err := <-served:
		return err
	default:
		return nil
	}
}

// debugSerial debugs on the console on the serial port: arg, uploaded,
// if given is set or the program is to be started, or the program there
// already.
func (f *debugFlags) debugSerial(cmd *cobra.Command, arg string, given bool) error {
	ctx := cmd.Context()
	d := &debugged{elf: f.elf}
	var prog *serial.Program
	if f.start != gdbserver.StartAttach && (given || f.start != gdbserver.StartRDB) {
		tmp, err := os.MkdirTemp("", "yaroze-debug-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if d, err = f.prepare(ctx, arg, tmp, true); err != nil {
			return err
		}
		if d.disc != "" {
			return errors.New("a disc cannot be uploaded to a console: give the program")
		}
		if prog, err = serial.OpenProgram(d.file); err != nil {
			return err
		}
	}

	// A program the clean monitor runs is reset by the Control-C that
	// finding the speed sends, so attach takes the speed a session leaves.
	attach := f.start == gdbserver.StartAttach
	port, device, baud, err := openConsole(ctx, f.port, f.baud, f.raise && !attach, !attach)
	if err != nil {
		return err
	}
	defer port.Close()
	if prog != nil {
		fmt.Fprintf(os.Stderr, "yaroze: uploading to %s at %d bps\n", device, baud)
	}
	opts := gdbserver.HSSOptions{Start: f.start, Log: os.Stderr}
	if f.takeOver {
		if opts.TakeOver, err = takeOverMonitor(baud); err != nil {
			return err
		}
	}
	t, err := gdbserver.StartHSS(ctx, port, prog, opts)
	if err != nil {
		return err
	}
	if f.start == gdbserver.StartAuto && !t.Stoppable() {
		fmt.Fprintln(os.Stderr, "yaroze: the monitor is Sony's, so the program runs until a breakpoint or a fault: Control-C cannot stop it")
	}
	// A register is a packet each way on the cable, and GDB reads them all
	// at each stop, which at 9600 bps takes longer than the two seconds it
	// waits for an answer by default.
	err = f.serve(ctx, t, d, "on the console at "+device, "-ex", "set remotetimeout 30")
	if t.Returned() {
		fmt.Fprintln(os.Stderr, "yaroze: the console is back at the clean monitor's prompt")
	}
	return err
}

// openConsole opens the serial device a console's monitor is on, as
// --port names it, DEVICE or DEVICE,BAUD, at the speed baud if that is not
// 0. With no speed given it is found by asking the monitor, if detect
// allows, which sends the monitor a Control-C, and is otherwise taken to be
// 115200 bps. With raise, a slower line is raised to that for the session.
// It returns the port, the device's name and the speed.
func openConsole(ctx context.Context, name string, baud int, raise, detect bool) (*serial.Port, string, int, error) {
	device := name
	if dev, b, ok := strings.Cut(name, ","); ok {
		device = dev
		if n, err := strconv.Atoi(b); err == nil && baud == 0 {
			baud = n
		}
	}
	detect = detect && baud == 0
	if baud == 0 {
		baud = serial.FastSpeed
	}
	port, err := serial.Open(device, baud)
	if err != nil {
		return nil, "", 0, err
	}
	if detect {
		if baud, err = port.DetectSpeed(ctx); err != nil {
			port.Close()
			return nil, "", 0, err
		}
	}
	if raise && baud < serial.FastSpeed {
		fmt.Fprintf(os.Stderr, "yaroze: raising the line from %d to %d bps for the session\n", baud, serial.FastSpeed)
		mon, err := serial.NewMonitor(ctx, port)
		if err == nil {
			err = mon.RaiseSpeed(ctx, serial.FastSpeed)
		}
		if err != nil {
			port.Close()
			return nil, "", 0, err
		}
		baud = serial.FastSpeed
	}
	return port, device, baud, nil
}

// debugELFOf writes the ELF with DWARF for the ECOFF program at path, whose
// contents are data, and returns its name: the program's with .elf added.
// It returns "" for a program that is no ECOFF.
func debugELFOf(path string, data []byte) (string, error) {
	f, err := ecoff.NewFile(bytes.NewReader(data))
	if err != nil {
		return "", nil
	}
	conv, err := ecoffelf.Convert(f)
	if err != nil {
		return "", fmt.Errorf("%s: making an ELF a debugger reads: %w", path, err)
	}
	out := path + ".elf"
	if err := os.WriteFile(out, conv, 0o644); err != nil {
		return "", err
	}
	return out, nil
}

// serveDelve debugs a Go program with Delve, in this process: its prompt
// in this terminal, or with --dap its debug adapter protocol for an editor.
// Delve reaches the program through the server on l, which another
// debugger can connect to as well, and ends it when it quits.
// serveGDB serves the debugger s on l while GDB runs here on d, until GDB
// ends.
func (f *debugFlags) serveGDB(ctx context.Context, s *gdbserver.Server, l net.Listener, d *debugged, pc uint32, where string, options []string) error {
	// Before serving, so that with no GDB to be had the program is served
	// for another.
	if _, _, err := toolchain.GDB(ctx, os.Stderr); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- s.Serve(ctx, l) }()
	addr := l.Addr().String()
	fmt.Fprintf(os.Stderr, "yaroze: the program is stopped at %08x, %s, and GDB debugs it; another GDB can connect on %s\n", pc, where, addr)
	if d.elf == "" {
		fmt.Fprintln(os.Stderr, "yaroze: with no ELF given (--elf), GDB has no symbols or source lines")
	}
	err := runGDB(ctx, s, addr, d.elf, options, os.Stdin, os.Stdout, os.Stderr)
	cancel()
	if serr := <-served; err == nil && serr != nil && !errors.Is(serr, gdbserver.ErrKilled) && !errors.Is(serr, context.Canceled) {
		err = serr
	}
	return err
}

func (f *debugFlags) serveDelve(ctx context.Context, s *gdbserver.Server, l net.Listener, d *debugged, pc uint32, where string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- s.Serve(ctx, l) }()
	addr := l.Addr().String()
	fmt.Fprintf(os.Stderr, "yaroze: the program is stopped at %08x, %s, and Delve debugs it; GDB can connect on %s too\n", pc, where, addr)
	var err error
	if f.dap != "" {
		var dl net.Listener
		if dl, err = net.Listen("tcp", f.dap); err == nil {
			err = serveDAP(ctx, dl, addr, d.elf)
		}
	} else {
		err = runDelve(ctx, addr, d.elf)
	}
	cancel()
	if serr := <-served; err == nil && serr != nil && !errors.Is(serr, gdbserver.ErrKilled) && !errors.Is(serr, context.Canceled) {
		err = serr
	}
	return err
}

// libraryProbe is how much of the library's memory libraryELF compares
// with the clean image's: enough that no other library starts the same.
const libraryProbe = 256

// libraryELF returns the ELF the debugger reads for a program built over the
// resident library (ecoffelf.OverLibrary): elf itself, or, when the library
// in t's memory is the clean image built in, a copy of elf with the image's
// functions (ecoffelf.LibrarySymbols), for this session only, which done
// removes. Under Sony's library the debugger gets elf as it is, with no
// names for the library's functions: internal/libps/CLEANROOM.md keeps
// those out of reach of anyone who writes the clean one.
func libraryELF(ctx context.Context, t gdbserver.Target, elf string) (string, func(), error) {
	none := func() {}
	if elf == "" {
		return elf, none, nil
	}
	data, err := os.ReadFile(elf)
	if err != nil || !ecoffelf.OverLibrary(data) {
		return elf, none, nil
	}
	funcs, err := link.LibraryFuncs()
	if err != nil || len(funcs) == 0 {
		return elf, none, err
	}
	mem, err := t.ReadMemory(ctx, link.LibraryStart, libraryProbe)
	if err != nil || !link.IsLibrary(mem) {
		return elf, none, nil
	}
	fs := make([]ecoffelf.Func, len(funcs))
	for i, f := range funcs {
		fs[i] = ecoffelf.Func{Name: f.Name, Addr: f.Addr, Size: f.Size}
	}
	out, err := ecoffelf.LibrarySymbols(data, fs)
	if err != nil {
		return elf, none, err
	}
	dir, err := os.MkdirTemp("", "yaroze-debug-")
	if err != nil {
		return elf, none, err
	}
	path := filepath.Join(dir, filepath.Base(elf))
	if err := os.WriteFile(path, out, 0o644); err != nil {
		os.RemoveAll(dir)
		return elf, none, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}
