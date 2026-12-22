package main

import (
	"image"
	"math/rand/v2"
	"testing"
)

// testScene is an NV12 frame of a textured scene, brightened by bright,
// with a block of side size at x, y if size > 0.
func testScene(g frameGeom, bright, x, y, size int) []byte {
	f := make([]byte, g.frameLen())
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range g.padW * g.padH {
		f[i] = byte(60 + rng.IntN(80) + bright)
	}
	for yy := y; yy < y+size; yy++ {
		for xx := x; xx < x+size; xx++ {
			f[yy*g.padW+xx] = 250
		}
	}
	for i := g.padW * g.padH; i < len(f); i++ {
		f[i] = 128
	}
	return f
}

func TestMotionGate(t *testing.T) {
	g := planGeom(2560, 1440, maxCaptureDim)
	m := newMotionGate(image.Rect(0, 0, g.width, g.height))
	if !m.moved(testScene(g, 0, 0, 0, 0), g) {
		t.Fatal("first frame is not motion")
	}
	if m.moved(testScene(g, 0, 0, 0, 0), g) {
		t.Error("the same frame again is motion")
	}
	if m.moved(testScene(g, 30, 0, 0, 0), g) {
		t.Error("an exposure change is motion")
	}
	// A distant person, about 40x40 pixels at 2560 wide.
	if !m.moved(testScene(g, 30, 1200, 300, 40), g) {
		t.Error("a small object appearing is not motion")
	}
	// Outside the region, it is not seen.
	band := newMotionGate(image.Rect(0, 0, g.width, 200))
	band.moved(testScene(g, 0, 0, 0, 0), g)
	if band.moved(testScene(g, 0, 1200, 300, 40), g) {
		t.Error("motion outside the region counted")
	}
}

// An object that stops moving becomes part of the background.
func TestMotionGateSettles(t *testing.T) {
	g := planGeom(1280, 720, maxCaptureDim)
	m := newMotionGate(image.Rect(0, 0, g.width, g.height))
	m.moved(testScene(g, 0, 0, 0, 0), g)
	parked := testScene(g, 0, 600, 300, 60)
	for i := range 200 {
		if !m.moved(parked, g) {
			if i < 5 {
				t.Fatalf("settled after only %d frames", i)
			}
			return
		}
	}
	t.Error("a still object never became background")
}
