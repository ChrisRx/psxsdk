# Clean-room rules for internal/libps

The library moved from `exp/cleanlib` to `internal/libps` on 2026-11-18, so
older specs and commits name the old path.

`internal/libps` is a reimplementation of the Net Yaroze resident library
(`libps.exe`) written without reference to Sony's code or to anything
derived from reading it. Its purpose is to let the repository drop the
embedded Sony image and the decompiled library entirely. That only works
if the people and agents writing it never see the original's code.

Work is split in two:

- The **spec side** writes `spec/*.md`: what each function does, as the
  manuals describe it and as the resident library was observed to behave
  from outside (black-box probes: calling its functions in the emulator and
  recording arguments, results, memory, GPU commands and kernel calls).
  Specs describe behavior, never how the original is written.
- The **implementation side** writes the Go (and any assembly or C) in
  `internal/libps`, from the specs and the allowed sources below only.

## Allowed sources (implementation side)

- `internal/libps/spec/*.md` and this file.
- Sony's public manuals in `docs/manuals/` (the Library Reference
  `030-1997-libraryref.pdf`, the User Guide `020-1997-userguide.pdf`, the
  file format manual `040-1997-fileformat.pdf`, and the `.md` pages).
- Public hardware documentation of the PlayStation (GPU, SPU, GTE, CD,
  DMA, interrupts, timers, the kernel's A/B/C function tables), such as
  the No$PSX / psx-spx specifications, from your own knowledge.
- Public C library sources and their behavior, such as 4.3BSD's printf, from your
  own knowledge, as a guess to test: Sony's results decide what the spec says.
- This repository's emulator, `emu/`, which models the hardware.
- The `yaroze` package's declarations (`yaroze/*.go` and `yaroze/libps.txt`):
  they are the library's public interface, from Sony's headers.
- Kernel call trampolines and C storage in
  `internal/toolchain/yaroze/bios.S` and `libps-data.c` beside it, the
  runtime's hooks in `runtime.c`, and the TinyGo runtime.
- The static build's target file, which `internal/toolchain/target.go`
  writes, the start-up you write for it, `internal/toolchain/yaroze/clean.S`,
  and the link script `yaroze.ld`. (`start.S` includes yours under
  `LIBPS_CLEAN`. Sony's start-up, `playstation-yaroze.S`, left the tree
  and stays off limits in history.)
- Black-box tests: running programs or calling resident functions in the
  emulator and comparing observable results (`tests/`, `emu/emutest`).
  Reading the values of the library's public variables (those declared
  in `yaroze/`) in a reference run counts, looked up by exact name; never
  list, profile or disassemble the reference's functions, and never
  look up which of Sony's symbols an address falls in (from
  `internal/toolchain/yaroze/symusr.S`, a link map or a disassembler's
  labels): a stalled or traced PC inside Sony's library stays an
  address. A tool must not read the instruction at the PC on Sony's side,
  even to decide what to log: `ARCHIVE_BUS` and `PROBE_BUS` show the I/O
  registers and the GTE from outside. Never save a dump of RAM that holds Sony's library. Build probes
  against Sony's own library with `image/probe.sh`, which lays the probe
  over the private copy of Sony's image (`yaroze disc --libps resident`
  with `PSX_LIBPS_IMAGE` set to it), not a `-ref` build: the reference
  discs exist for TestClean, and `refs.sh` builds them in a worktree of
  `sony-reference`. A plain `go run ./cmd/yaroze disc` links the clean
  library statically, and `--libps resident` alone lays the program over
  the clean image, so neither is a build against Sony's library.
- Anything else in the repository not listed below.

## Off limits (implementation side)

Sony's code left this tree at step 3 of replacing the image. The local branch
`sony-reference` holds what it was, and a private copy of the image outside the
repository (spec 15) is what comparisons run against. All of that is off limits, as
are the paths below where they survive, including under other names in git history.

Never open, search, grep, diff or otherwise read these, or ask anyone to
summarize them:

- `tools/libpsdis/` and any disassembly or listing it produced.
- Sony's resident image: the private copy that `PSX_SONY_LIBPS` names
  (`image/regress.sh`, `probe.sh`, `archive.sh` and `terra.sh` read it), the
  copies they unpack into `.build/cleanimage/`, and any dump of its bytes.
  `link/libps.exe.gz` is no longer Sony's: it is the clean image, built from
  this library by `task image`, and fine to build and read. Its history in
  git, from when it was Sony's, is off limits.
- `internal/toolchain/yaroze/symusr-orig.S`, and in history the same file as
  `internal/toolchain/_tinygo/targets/playstation-yaroze-symusr-orig.S`.
- Files that left the tree, in git history (`git log -p`, `git show`,
  `git diff` touching them): `exp/libps/` (the decompiled library) with
  `exp/libps/image/` and its tooling, `tests/zz_image_test.go`, and in
  `internal/toolchain/_tinygo/targets/`, `playstation-yaroze-libps.S`,
  `playstation-yaroze.S` and `playstation-yaroze-libps-gte.S`.
- `~/src/ChrisRx/psxsdk-sony/`, which holds Sony's image, its SDK fixtures and the notes on the decompile, and `docs/architecture/libps-go.md` in history.
- Profiles of the reference builds (`TestCleanProfile` on a `-ref` or
  `-sony` build): their symbols name the decompiled library's functions.
  `TestCleanStart` on a Sony build reads instructions at the PC: run it on
  clean builds only.
- `.build/image/`, `.build/archive/` and any other build output of the library image prototype. `.build/instr/` and what
  `libpsdis score` writes: a score to climb would steer the work toward Sony's code.
- `internal/libps/image/gen.py`, `internal/libps/image/sonyfont.py`, and the `.ld`,
  `.S`, `.json`, `exports.txt`, `map1.txt` and `sony-cleanfont.exe` files in
  `.build/cleanimage/`: they carry the resident address table or Sony's bytes. This
  covers your own tools too: never write one that reads them, even if it prints only
  names. To name a call, use `entryNames` in `image/probetest`, which reads the public
  entry points from the list the spec side writes, `.build/cleanimage/entries.txt`. Run `internal/libps/image/make.sh` and `regress.sh`, and edit
  `image/main.go` and `image/clib.S` where a spec says to. `.build/cleanimage/missing.txt` and the
  symbols of `.build/cleanimage/image.elf`, which are the clean library's, are
  fine, but a PC in Sony's image on the `-cimg` side stays an address.
  `image/pins.txt` is fine too: it fixes where the sections on the interrupt,
  VSync and image call paths go, so that a change of size elsewhere doesn't move
  them (spec 52). If `make.sh` stops because a pinned section no longer fits, don't
  edit the file: report it, and the spec side gives the section a new place.
- In `.build/carchive/`, the discs, `.bin` and `ZBOOT.EXE` files of the
  `NAME-sony` and `NAME-clean` directories: Sony's image is in them, and on the
  clean side they hold the original programs, whose code is not to be read either.
  The same goes for `prog.elf` in any `.build/*-sony*` or `.build/*-cimg*` directory, `-cimg-clean` included:
  don't run `nm` or a disassembler over them, even into a count. The spec side's checkout runs a local guard hook that refuses such commands; it is not part of the repository.
  For a probe's own addresses (where its loops sit in the cache), run `image/probe.sh` with
  `PROBE_SYMS=1`: it writes `syms.txt` beside each `out`, the probe's `main.` functions and nothing else.
  `summary.txt`, `first.txt`, `first/`, `calls/`, `text.txt`, `test.log`, `costs.txt`, `syms.txt` and `show.png` are fine.
- `~/src/ChrisRx/libps-go-backup/`, `~/.claude/`, and any scratch files of
  other sessions.
- A debugger on a program running over Sony's library: `yaroze debug` or any
  other, in the emulator with `PSX_LIBPS_IMAGE` naming Sony's image or on a
  console under the boot disc's library. It reads the library's memory and
  instructions and names where a stop is, which the rules above forbid. Over
  the clean library a debugger is fine: `yaroze debug` gives it the clean
  image's functions only when that image is the one in memory
  (`link.LibraryFuncs`), and never names anything in Sony's.
- A profiler on a program running over Sony's library: `yaroze profile` on
  a console under the boot disc's library, or in the emulator with Sony's
  image in memory (`TestMonitorProfileTakeOver`, which needs Sony's BIOS and
  the boot disc). Its report is a profile of the reference: it says where
  the time goes inside Sony's library, reads the library's instructions
  around those places to find where its functions start and end, and says
  which of them call which (`internal/prof/scan.go`). The same goes for a
  report someone else made that way, and for notes taken from one. Over the
  clean library a profile is fine: its functions come from the clean image's
  own table, and nothing is read from memory. The scan itself is written
  from the CPU's instruction set alone, and tested on the clean image and on
  programs of our own: keep it so, and never tune it by looking at what it
  finds in Sony's.

If a question can only be answered by looking at one of these, stop and
ask the spec side for a spec of the behavior instead.

Searching counts as reading. Never run a search over the whole
repository: a grep from the root prints lines from the files above.
Search only the directories you need (`internal/libps`, `yaroze`, `emu`,
`tests`, `docs/manuals`), or
exclude every path above explicitly. If a search does print a line from
one of them anyway, base nothing on it and report the slip.

## How work is checked

Each piece has acceptance tests: programs whose pictures, printed output
or recorded behavior must match a reference. The reference is the same
program built against the decompiled library with that library's own
font, never Sony's (the `-ref` discs, which `refs.sh` builds in a worktree
of `sony-reference`), or Sony's resident library observed in
the emulator. Matching a reference's behavior is the goal; reading how it
gets there is not allowed.

## Building

`internal/libps/build.sh NAME DIR` builds the main package in `DIR` against
the clean library onto `.build/NAME/NAME.cue` (with `prog.elf` beside it,
for symbols). Run it from the repository root. Spec 15 covers building the
library as the resident image.
