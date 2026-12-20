// The program the profiler's tests sample. Each frame it does three things
// a profile tells apart: work, a loop of plain instructions, transform,
// which runs the GTE, and boxes over the whole screen, which the GPU takes
// time to draw. Then it waits for the next frame.
//
// It is linked with its stack below the top 128K of memory (target.json),
// where yaroze profile keeps a profile's counts.
package main

import "go.chrisrx.dev/psx/yaroze"

var screen = yaroze.Screen{Background: yaroze.Color{R: 20, G: 20, B: 60}}

var sum uint32

//go:noinline
func work(n int) {
	for i := range n {
		sum += uint32(i) ^ sum>>3
	}
}

var (
	points [64]yaroze.SVECTOR
	shown  [64]uint32
)

//go:noinline
func transform(n int) {
	for range n {
		for i := range points {
			yaroze.RotTransPers(&points[i], &shown[i])
		}
	}
}

// boxes are drawn over one another, each the screen's size.
var boxes [4]yaroze.Box

func main() {
	println("profile: start")
	screen.Open()
	bounds := screen.Bounds()
	for i := range boxes {
		boxes[i].SetRect(bounds)
		boxes[i].Color = yaroze.Color{R: uint8(40 * i), G: 80, B: 160}
	}
	for frame := range screen.Frames() {
		work(15000)
		transform(40)
		for i := range boxes {
			boxes[i].Draw(frame, 0)
		}
	}
}
