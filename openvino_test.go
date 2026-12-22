//go:build linux

package main

import (
	"image"
	"math"
	"os"
	"testing"
	"time"
)

// TestOpenVINO compares OpenVINO with ONNX Runtime on the frame in
// PEEP_DETECT_TEST and times each device. It needs OpenVINO, and its GPU
// plugin for the GPU.
func TestOpenVINO(t *testing.T) {
	img := os.Getenv("PEEP_DETECT_TEST")
	if img == "" {
		t.Skip("set PEEP_DETECT_TEST to an image to run")
	}
	path, err := ensureModel()
	if err != nil {
		t.Fatal(err)
	}
	c, err := newOVCore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	devs, err := c.devices()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("devices: %v", devs)

	geom, frame := loadTestFrame(t, img)
	region := image.Rect(0, 0, geom.width, geom.height)
	d, err := newDetector("test", geom, bt709, region, "cpu")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	cacheDir := t.TempDir()
	for _, tl := range planTiles(region) {
		tensor := make([]float32, 3*tl.w*tl.h)
		prepareTile(tensor, frame, geom, bt709, tl)
		want, err := d.analyzeTile(frame, tl, tensor, region)
		if err != nil {
			t.Fatal(err)
		}
		for _, dev := range devs {
			start := time.Now()
			net, err := c.compile(dev, tl.h, tl.w, cacheDir)
			if err != nil {
				t.Errorf("%s: %v", dev, err)
				continue
			}
			compiled := time.Since(start)
			logits, boxes, err := net.run(tensor)
			if err != nil {
				t.Fatalf("%s: %v", dev, err)
			}
			const runs = 10
			start, cpu0 := time.Now(), cpuTime()
			for range runs {
				net.run(tensor)
			}
			took, cpu := time.Since(start)/runs, (cpuTime()-cpu0)/runs
			got := decodeDFINE(logits, boxes, minScore, tl, region)
			t.Logf("%s %dx%d: compiled in %v; %v a run, %v CPU; %d found, ONNX Runtime %d",
				dev, tl.w, tl.h, compiled.Round(time.Millisecond), took.Round(time.Millisecond), cpu.Round(time.Millisecond), len(got), len(want))
			for i := range min(len(got), len(want)) {
				g, w := got[i], want[i]
				if g.class != w.class || math.Abs(float64(g.score-w.score)) > 0.05 || math.Abs(float64(g.x0-w.x0)) > 8 {
					t.Logf("  differs: %s at %.0f,%.0f vs %s at %.0f,%.0f", g.label(), g.x0, g.y0, w.label(), w.x0, w.y0)
				}
			}
			net.close()
		}
	}
}
