package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClipSegments(t *testing.T) {
	base := time.Now()
	var segs []segment
	for i := range 6 { // ending at 2, 4, ..., 12 seconds
		segs = append(segs, segment{path: strconv.Itoa(i), end: base.Add(time.Duration(2*(i+1)) * time.Second)})
	}
	sec := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	for _, tc := range []struct {
		from, to float64
		want     []string
	}{
		{5, 7, []string{"2", "3"}}, // 4-6 and 6-8
		{0, 1, []string{"0"}},      // the first, whose start is unknown
		{3, 100, []string{"1", "2", "3", "4", "5"}},
		{20, 30, nil},
	} {
		if got := clipSegments(segs, sec(tc.from), sec(tc.to)); !slices.Equal(got, tc.want) {
			t.Errorf("clipSegments(%v, %v) = %v; want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

// TestSaveClip records a ring from a 20 second video with ffmpeg, as peep
// does from a camera, and joins a clip from it.
func TestSaveClip(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("needs ffmpeg")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=20",
		"-c:v", "libx264", "-g", "25", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Skipf("cannot encode a test video: %v: %s", err, out)
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	r, err := newClipRing("h264")
	if err != nil {
		t.Fatal(err)
	}
	defer r.remove()
	args := append([]string{"-v", "error", "-i", src}, r.outputArgs()...)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("recording ring: %v: %s", err, out)
	}
	// Written all at once; pretend it was live, 2 seconds a segment,
	// finishing 30 seconds ago.
	segs := r.segments()
	if len(segs) != 10 {
		t.Fatalf("%d segments; want 10", len(segs))
	}
	slices.SortFunc(segs, func(a, b segment) int { return strings.Compare(a.path, b.path) })
	base := time.Now().Add(-50 * time.Second)
	for i, s := range segs {
		end := base.Add(time.Duration(2*(i+1)) * time.Second)
		os.Chtimes(s.path, end, end)
	}
	clip := filepath.Join(dir, "event.mp4")
	// From 4 to 18 seconds: segments 2 to 8, 14 seconds.
	if err := r.saveClip(base.Add(10*time.Second), clip); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", clip).Output()
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64); d < 13.5 || d > 14.5 {
		t.Errorf("clip is %v seconds; want 14", d)
	}
	if _, err := os.Stat(strings.TrimSuffix(clip, ".mp4") + ".part.mp4"); err == nil {
		t.Error("partial file left behind")
	}
}
