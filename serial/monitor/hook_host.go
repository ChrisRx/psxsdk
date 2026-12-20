//go:build !yaroze

package main

// On a host the monitor only compiles, for go vet: there is no kernel to
// hook or program to run.

func flushCache()              {}
func run(pc, gp, sp uint32)    {}
func installHook()             {}
func installVector()           {}
func setWatching(uint32)       {}
func isWatching() bool         { return false }
func showScreen()              {}
func screenTick()              {}
func statusTick()              {}
func resume()                  {}
func startAddr() uint32        { return 0 }
func peek(uint32) (byte, bool) { return 0, true }
func poke(uint32, byte) bool   { return true }
func installDebugVector()      {}
func writeBDA(uint32)          {}
func writeBDAM(uint32)         {}
func writeDCIC(uint32)         {}
func readDCIC() uint32         { return 0 }
func currentSR() uint32        { return 0 }
func funcAddr[F any](F) uint32 { return 0 }
