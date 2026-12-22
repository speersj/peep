package main

import (
	"fmt"
	"image"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDecodeDFINE(t *testing.T) {
	const queries = 6
	logits := make([]float32, queries*80)
	for i := range logits {
		logits[i] = -10 // sigmoid ~0
	}
	boxes := make([]float32, queries*4)
	set := func(q, class int, logit float32, cx, cy, w, h float32) {
		logits[q*80+class] = logit
		copy(boxes[q*4:], []float32{cx, cy, w, h})
	}
	set(0, 0, 2, 0.25, 0.5, 0.1, 0.2)   // person, sigmoid(2) = 0.881
	set(1, 7, 1, 0.75, 0.5, 0.2, 0.2)   // truck, 0.731
	set(2, 2, 0.5, 0.75, 0.5, 0.2, 0.2) // the same vehicle as a car: merged
	set(3, 56, 5, 0.5, 0.5, 0.1, 0.1)   // a chair: not reported
	set(4, 14, 0.2, 0.1, 0.1, 0.1, 0.1) // a bird at 0.55: too unsure
	set(5, 14, 1, 0.9, 0.1, 0.1, 0.1)   // a bird at 0.731: reported

	frame := image.Rect(0, 0, 1280, 720)
	dets := mergeDetections(decodeDFINE(logits, boxes, 0.5, tile{src: frame, whole: true}, frame))
	if len(dets) != 3 || dets[0].class != 0 || dets[1].class != 7 || dets[2].class != 14 {
		t.Fatalf("got %+v; want a person, a truck and a bird", dets)
	}
	p := dets[0]
	if abs32(p.x0-256) > 0.5 || abs32(p.y0-288) > 0.5 || abs32(p.x1-384) > 0.5 || abs32(p.y1-432) > 0.5 {
		t.Errorf("person box %+v; want 256,288-384,432", p)
	}
	if abs32(p.score-0.881) > 0.001 {
		t.Errorf("score = %v; want 0.881", p.score)
	}
}

func abs32(v float32) float32 { return max(v, -v) }

func TestMergeDetections(t *testing.T) {
	a := detection{class: 0, score: 0.9, x0: 0, y0: 0, x1: 10, y1: 10}
	b := detection{class: 0, score: 0.8, x0: 1, y0: 1, x1: 11, y1: 11} // overlaps a
	c := detection{class: 2, score: 0.7, x0: 1, y0: 1, x1: 11, y1: 11} // same object, other class
	d := detection{class: 0, score: 0.6, x0: 50, y0: 50, x1: 60, y1: 60}
	got := mergeDetections([]detection{d, b, c, a})
	if len(got) != 2 || got[0] != a || got[1] != d {
		t.Fatalf("merged = %+v; want [a d]", got)
	}

	// A truck seen whole in the overview and cut in two by tiles: the
	// pieces are dropped, even though more confident.
	truck := detection{class: 7, score: 0.8, x0: 100, y0: 100, x1: 500, y1: 300}
	left := detection{class: 7, score: 0.9, x0: 100, y0: 100, x1: 330, y1: 300, cut: true}
	right := detection{class: 2, score: 0.85, x0: 270, y0: 100, x1: 500, y1: 300, cut: true}
	if got := mergeDetections([]detection{left, right, truck}); len(got) != 1 || got[0] != truck {
		t.Fatalf("merged = %+v; want only the whole truck", got)
	}
	// Without the overview, the pieces are joined.
	got = mergeDetections([]detection{left, right})
	want := detection{class: 7, score: 0.9, x0: 100, y0: 100, x1: 500, y1: 300, cut: true}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("merged = %+v; want %+v", got, want)
	}
	// A person in front of the truck is kept.
	person := detection{class: 0, score: 0.7, x0: 200, y0: 150, x1: 240, y1: 290, cut: true}
	if got := mergeDetections([]detection{truck, person}); len(got) != 2 {
		t.Fatalf("merged = %+v; want the truck and the person", got)
	}
}

func TestPlanTiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		region image.Rectangle
		tiles  int // besides the overview
	}{
		{"small frame", image.Rect(0, 0, 640, 360), 0},
		{"1080p", image.Rect(0, 0, 1280, 720), 0},
		{"1440p", image.Rect(0, 0, 2560, 1440), 2},
		{"road band", image.Rect(0, 250, 2560, 950), 2},
		{"4K", image.Rect(0, 0, 3840, 2160), 4},
		{"crop", image.Rect(1000, 200, 1800, 600), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tiles := planTiles(tc.region)
			if len(tiles) != max(1, tc.tiles+1) {
				t.Fatalf("got %d tiles; want %d and the overview: %+v", len(tiles), tc.tiles, tiles)
			}
			cover := image.Rectangle{}
			for _, tl := range tiles {
				if tl.w%32 != 0 || tl.h%32 != 0 || max(tl.w, tl.h) > maxTileInput {
					t.Errorf("tile input %dx%d is not a multiple of 32 or too large", tl.w, tl.h)
				}
				if !tl.src.In(tc.region) {
					t.Errorf("tile %v outside region %v", tl.src, tc.region)
				}
				// Aspect ratio is kept to within rounding.
				src, in := float64(tl.src.Dx())/float64(tl.src.Dy()), float64(tl.w)/float64(tl.h)
				if math.Abs(src/in-1) > 0.1 {
					t.Errorf("tile %v scaled to %dx%d", tl.src, tl.w, tl.h)
				}
				if !tl.whole {
					cover = cover.Union(tl.src)
					if s := float64(tl.w) / float64(tl.src.Dx()); s < tileScale*0.9 && tc.tiles < maxTiles {
						t.Errorf("tile %v scaled by %.2f", tl.src, s)
					}
				}
			}
			if last := tiles[len(tiles)-1]; !last.whole || last.src != tc.region {
				t.Errorf("last tile %+v is not the overview", last)
			}
			if tc.tiles > 0 && cover != tc.region {
				t.Errorf("tiles cover %v; want %v", cover, tc.region)
			}
		})
	}
}

// A box at a tile's edge inside the region may be part of a larger object;
// one at the region's edge is not.
func TestDecodeMarksCut(t *testing.T) {
	logits := make([]float32, 2*80)
	for i := range logits {
		logits[i] = -10
	}
	logits[0], logits[80] = 3, 3 // two people
	boxes := []float32{
		0.95, 0.5, 0.1, 0.4, // at the tile's right edge, inside the region
		0.05, 0.5, 0.1, 0.4, // at its left edge, the region's edge
	}
	region := image.Rect(0, 0, 2000, 500)
	tl := tile{src: image.Rect(0, 0, 1100, 500)}
	dets := decodeDFINE(logits, boxes, 0.5, tl, region)
	if len(dets) != 2 || !dets[0].cut || dets[1].cut {
		t.Fatalf("got %+v; want the first cut and the second whole", dets)
	}
	tl.whole = true
	for _, d := range decodeDFINE(logits, boxes, 0.5, tl, region) {
		if d.cut {
			t.Errorf("overview box marked cut: %+v", d)
		}
	}
}

func TestRegionRect(t *testing.T) {
	g := planGeom(2560, 1440, maxCaptureDim)
	if got := regionRect(nil, g); got != image.Rect(0, 0, 2560, 1440) {
		t.Errorf("nil region = %v", got)
	}
	if got := regionRect(&[4]float64{0, 0.25, 1, 0.5}, g); got != image.Rect(0, 360, 2560, 720) {
		t.Errorf("band = %v", got)
	}
	if got := regionRect(&[4]float64{0.5, 0.5, 0.505, 0.505}, g); got != image.Rect(0, 0, 2560, 1440) {
		t.Errorf("tiny region = %v; want the whole frame", got)
	}
	if got := regionRect(&[4]float64{-1, 0.5, 2, 2}, g); got != image.Rect(0, 720, 2560, 1440) {
		t.Errorf("out-of-range region = %v", got)
	}
}

// loadTestFrame converts an image to an NV12 frame as ffmpeg would deliver
// it from a camera.
func loadTestFrame(t *testing.T, img string) (frameGeom, []byte) {
	t.Helper()
	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "default=noprint_wrappers=1", img).Output()
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseProbe(string(probe))
	if err != nil {
		t.Fatal(err)
	}
	geom := planGeom(info.width, info.height, maxCaptureDim)
	frame, err := exec.Command("ffmpeg", "-v", "error", "-i", img,
		"-vf", "scale=out_color_matrix=bt709:out_range=tv,"+geom.filter,
		"-f", "rawvideo", "-pix_fmt", "nv12", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	return geom, frame
}

// testRegion is the region given as fractions left,top,right,bottom in
// PEEP_DETECT_REGION, or the whole frame.
func testRegion(t *testing.T, g frameGeom) image.Rectangle {
	env := os.Getenv("PEEP_DETECT_REGION")
	if env == "" {
		return regionRect(nil, g)
	}
	var r [4]float64
	if _, err := fmt.Sscanf(env, "%g,%g,%g,%g", &r[0], &r[1], &r[2], &r[3]); err != nil {
		t.Fatalf("PEEP_DETECT_REGION: %v", err)
	}
	return regionRect(&r, g)
}

// testDevice is what to run detection on: PEEP_DETECT_DEVICE, or the CPU.
func testDevice() string {
	if d := os.Getenv("PEEP_DETECT_DEVICE"); d != "" {
		return d
	}
	return "cpu"
}

// TestDetectorOnFrame runs the real model on an image, so it needs ONNX
// Runtime, ffmpeg and the model (downloaded on first use). Run it with
// PEEP_DETECT_TEST=<image> and PEEP_DETECT_EXPECT=<class>, e.g. truck.
func TestDetectorOnFrame(t *testing.T) {
	img := os.Getenv("PEEP_DETECT_TEST")
	if img == "" {
		t.Skip("set PEEP_DETECT_TEST to an image to run")
	}
	geom, frame := loadTestFrame(t, img)
	d, err := newDetector("test", geom, bt709, testRegion(t, geom), testDevice())
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	start := time.Now()
	dets, err := d.analyze(frame)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("analyzed in %v", time.Since(start))
	found := false
	for _, det := range dets {
		t.Logf("%s at %.0f,%.0f-%.0f,%.0f", det.label(), det.x0, det.y0, det.x1, det.y1)
		found = found || cocoNames[det.class] == os.Getenv("PEEP_DETECT_EXPECT")
	}
	if want := os.Getenv("PEEP_DETECT_EXPECT"); want != "" && !found {
		t.Errorf("no %s detected", want)
	}
}

// TestDetectDir runs the model over every image in PEEP_DETECT_DIR and
// prints what it finds in each and how long each took, to compare changes
// to detection. Images must all be the same size.
func TestDetectDir(t *testing.T) {
	dir := os.Getenv("PEEP_DETECT_DIR")
	if dir == "" {
		t.Skip("set PEEP_DETECT_DIR to a folder of images to run")
	}
	var imgs []string
	for _, pat := range []string{"*.png", "*.jpg"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		imgs = append(imgs, m...)
	}
	slices.Sort(imgs)
	if len(imgs) == 0 {
		t.Fatalf("no images in %s", dir)
	}
	var d *detector
	counts := map[string]int{}
	var total, cpu time.Duration
	for _, img := range imgs {
		geom, frame := loadTestFrame(t, img)
		if d == nil {
			var err error
			if d, err = newDetector("test", geom, bt709, testRegion(t, geom), testDevice()); err != nil {
				t.Fatal(err)
			}
			defer d.close()
			d.analyze(frame) // warm up
		}
		start, cpuStart := time.Now(), cpuTime()
		dets, err := d.analyze(frame)
		if err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		total += took
		cpu += cpuTime() - cpuStart
		var labels []string
		for _, det := range dets {
			labels = append(labels, fmt.Sprintf("%s(%.0fx%.0f)", det.label(), det.x1-det.x0, det.y1-det.y0))
			counts[cocoNames[det.class]]++
		}
		t.Logf("%s %4dms %s", filepath.Base(img), took.Milliseconds(), strings.Join(labels, ", "))
	}
	t.Logf("%d images, %v each on average, using %.1f cores; found %v",
		len(imgs), total/time.Duration(len(imgs)), cpu.Seconds()/total.Seconds(), counts)
}

// cpuTime is the CPU time this process has used, not counting children
// such as ffmpeg.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func TestPruneEvents(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	write := func(name string, size int, age time.Duration) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	// 20 files of 100 bytes, f00 the oldest, plus one past the age limit.
	for i := range 20 {
		write(fmt.Sprintf("f%02d.jpg", i), 100, time.Duration(20-i)*time.Hour)
	}
	write("ancient.jpg", 100, 8*24*time.Hour)

	// Under the size limit: only the old file goes.
	if n, err := pruneEvents(dir, 7*24*time.Hour, 5000, now); err != nil || n != 1 {
		t.Fatalf("pruneEvents = %d, %v; want 1 aged out", n, err)
	}
	// 2000 bytes over a 1900 limit: the oldest 10% (2 files) go.
	if n, err := pruneEvents(dir, 7*24*time.Hour, 1900, now); err != nil || n != 2 {
		t.Fatalf("pruneEvents = %d, %v; want 2", n, err)
	}
	for _, gone := range []string{"f00.jpg", "f01.jpg", "ancient.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s still exists", gone)
		}
	}
	// Far over the limit: rounds of 10% repeat until under it.
	if _, err := pruneEvents(dir, 7*24*time.Hour, 500, now); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) > 5 || len(entries) == 0 {
		t.Fatalf("%d files left; want at most 5 (500 bytes) and the newest kept", len(entries))
	}
	if _, err := os.Stat(filepath.Join(dir, "f19.jpg")); err != nil {
		t.Error("newest file was deleted")
	}
	// A missing directory is fine.
	if _, err := pruneEvents(filepath.Join(dir, "nope"), time.Hour, 1, now); err != nil {
		t.Errorf("missing dir: %v", err)
	}
}
