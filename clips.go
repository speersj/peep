package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// With the save_clips setting, ffmpeg also copies the stream, without
// decoding it, into a ring of short segment files in memory (the runtime
// directory, which is normally a tmpfs). When something is announced, the
// segments from clipBefore it to clipAfter it are joined into a video
// beside the saved frame. Segments end on keyframes, so clips can start a
// little earlier and end a little later than asked.
const (
	clipBefore  = 6 * time.Second
	clipAfter   = 8 * time.Second
	segmentTime = 2 // seconds per segment, at least
	ringSize    = 12
	clipTimeout = time.Minute // for joining segments
)

// clipRing is the directory ffmpeg writes segments into.
type clipRing struct {
	dir   string
	codec string // the stream's codec, as ffprobe names it
}

// newClipRing makes a directory for the segments of this process.
func newClipRing(codec string) (*clipRing, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "peep-clips-")
	if err != nil {
		return nil, err
	}
	return &clipRing{dir: dir, codec: codec}, nil
}

// remove deletes the segments.
func (r *clipRing) remove() { os.RemoveAll(r.dir) }

// outputArgs are the ffmpeg output options and file that write the ring.
// They go after the input and before the output of decoded frames.
func (r *clipRing) outputArgs() []string {
	return []string{
		"-map", "0:v:0", "-c:v", "copy",
		"-f", "segment", "-segment_time", fmt.Sprint(segmentTime),
		"-segment_wrap", fmt.Sprint(ringSize), "-reset_timestamps", "1",
		"-segment_format", "mpegts",
		filepath.Join(r.dir, "seg%02d.ts"),
	}
}

// segment is one file of the ring and when it was last written to.
type segment struct {
	path string
	end  time.Time
}

// segments lists the ring's files, oldest first.
func (r *clipRing) segments() []segment {
	entries, _ := os.ReadDir(r.dir)
	var segs []segment
	for _, e := range entries {
		if info, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".ts") {
			segs = append(segs, segment{filepath.Join(r.dir, e.Name()), info.ModTime()})
		}
	}
	slices.SortFunc(segs, func(a, b segment) int { return a.end.Compare(b.end) })
	return segs
}

// clipSegments picks, from segments oldest first, those holding any video
// from from to to. Each segment starts where the one before it ended.
func clipSegments(segs []segment, from, to time.Time) []string {
	var out []string
	for i, s := range segs {
		startsBefore := i == 0 || segs[i-1].end.Before(to)
		if s.end.After(from) && startsBefore {
			out = append(out, s.path)
		}
	}
	return out
}

// saveClip waits until clipAfter past at, then joins the segments around
// at into an MP4 video at path. It is written under another name and
// renamed, so the file is complete once it exists.
func (r *clipRing) saveClip(at time.Time, path string) error {
	time.Sleep(time.Until(at.Add(clipAfter)))
	segs := clipSegments(r.segments(), at.Add(-clipBefore), at.Add(clipAfter))
	if len(segs) == 0 {
		return fmt.Errorf("no video was recorded around %s", at.Format(time.TimeOnly))
	}
	list := filepath.Join(r.dir, fmt.Sprintf("clip-%d.txt", at.UnixNano()))
	var b strings.Builder
	for _, s := range segs {
		fmt.Fprintf(&b, "file '%s'\n", strings.ReplaceAll(s, "'", `'\''`))
	}
	if err := os.WriteFile(list, []byte(b.String()), 0o600); err != nil {
		return err
	}
	defer os.Remove(list)

	tmp := strings.TrimSuffix(path, ".mp4") + ".part.mp4"
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "concat", "-safe", "0", "-i", list, "-c", "copy", "-movflags", "+faststart"}
	if r.codec == "hevc" {
		args = append(args, "-tag:v", "hvc1") // so that more players accept it
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffmpeg", append(args, tmp)...).CombinedOutput()
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("joining clip: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return os.Rename(tmp, path)
}
