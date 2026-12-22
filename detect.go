package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The detection model is D-FINE-S (Apache-2.0), pretrained on Objects365
// and then trained on the 80 COCO classes, as exported to ONNX by Hugging
// Face's onnx-community. It is downloaded on first use from a pinned
// revision and checked against modelSHA256.
const (
	modelName   = "dfine_s_obj2coco.onnx"
	modelURL    = "https://huggingface.co/onnx-community/dfine_s_obj2coco-ONNX/resolve/f69c4ca98cba7ca58aa15b3d4600867808fecf1b/onnx/model.onnx"
	modelSHA256 = "b9e2e76610053aeeac3b2f1f685d8f9a1182a93a338f624b6c8cb7fb390cb532"
	modelMB     = 42
	// modelInput is the longest side of the model's input, in pixels. The
	// model takes any size that is a multiple of 32, and was trained at 640.
	modelInput = 640

	ortAPIVersion = 23 // ONNX Runtime 1.23 or newer

	// Frames are analyzed in tiles so that small, distant objects keep
	// enough pixels. Tiles are scaled by tileScale, unless that would take
	// more than maxTiles, and are at most about maxTileInput pixels on
	// their longest side. Neighbouring tiles share tileOverlap of their
	// size, and a scaled-down overview of the whole region finds objects
	// too large for one tile. At most maxParallel analyses run at once.
	tileScale    = 0.5
	maxTileInput = 768
	maxTiles     = 4
	tileOverlap  = 0.1
	maxParallel  = 4

	detectInterval = 250 * time.Millisecond // how often a frame is analyzed
	minScore       = 0.5                    // confidence below which detections are dropped
	minBirdScore   = 0.6                    // the same for birds, often mistaken for garden ornaments
	nmsIoU         = 0.45                   // overlap above which boxes are merged

	boxesShownFor = time.Second // boxes stay up this long after the last run

	// Saved detection images are deleted after keepEventsFor, and the
	// oldest pruneFraction of them while they total more than the
	// max_detection_storage setting. Pruning runs at startup and every
	// pruneEvery, rereading the setting each time.
	keepEventsFor = 7 * 24 * time.Hour
	pruneFraction = 0.1
	pruneEvery    = 10 * time.Minute
)

// cocoNames are the model's classes, in output order.
var cocoNames = [80]string{
	"person", "bicycle", "car", "motorcycle", "airplane", "bus", "train", "truck", "boat", "traffic light",
	"fire hydrant", "stop sign", "parking meter", "bench", "bird", "cat", "dog", "horse", "sheep", "cow",
	"elephant", "bear", "zebra", "giraffe", "backpack", "umbrella", "handbag", "tie", "suitcase", "frisbee",
	"skis", "snowboard", "sports ball", "kite", "baseball bat", "baseball glove", "skateboard", "surfboard", "tennis racket", "bottle",
	"wine glass", "cup", "fork", "knife", "spoon", "bowl", "banana", "apple", "sandwich", "orange",
	"broccoli", "carrot", "hot dog", "pizza", "donut", "cake", "chair", "couch", "potted plant", "bed",
	"dining table", "toilet", "tv", "laptop", "mouse", "remote", "keyboard", "cell phone", "microwave", "oven",
	"toaster", "sink", "refrigerator", "book", "clock", "vase", "scissors", "teddy bear", "hair drier", "toothbrush",
}

// kind groups the classes peep reports. Other classes are ignored.
type kind int

const (
	kindNone kind = iota
	kindPerson
	kindVehicle
	kindAnimal
)

func classKind(class int) kind {
	switch cocoNames[class] {
	case "person":
		return kindPerson
	case "bicycle", "car", "motorcycle", "bus", "truck":
		return kindVehicle
	case "bird", "cat", "dog", "horse", "sheep", "cow", "bear":
		return kindAnimal
	}
	return kindNone
}

// kindColors are the box colours for each kind.
var kindColors = map[kind]color.RGBA{
	kindPerson:  {255, 64, 64, 255},
	kindVehicle: {64, 200, 255, 255},
	kindAnimal:  {255, 200, 0, 255},
}

// detection is one object found in a frame, in frame pixel coordinates.
type detection struct {
	class          int
	score          float32
	x0, y0, x1, y1 float32
	cut            bool // touches the edge of a tile inside the region: maybe a piece of an object
}

func (d detection) label() string {
	return fmt.Sprintf("%s %.0f%%", cocoNames[d.class], d.score*100)
}

// detector analyzes frames in the background. Frames are handed over with
// submit, at most every detectInterval and never while one is in progress,
// so playback never waits for it.
type detector struct {
	camera string
	quiet  atomic.Bool // save detections without notifying
	geom   frameGeom
	matrix yuvMatrix

	eng engine // runs the model

	frames     chan []byte // frames waiting to be analyzed
	free       chan []byte // spare frame buffers
	lastSubmit time.Time

	plan  atomic.Pointer[tilePlan] // where in the frame to look
	zones atomic.Pointer[[]zonePoly]
	clips *clipRing // set before the first frame; nil if clips are off
	track tracker

	lastAnalysis time.Time    // when the model last ran
	analyzed     atomic.Int64 // frames analyzed
	skipped      atomic.Int64 // frames not analyzed as nothing moved

	mu     sync.Mutex
	latest []detection
	at     time.Time
	took   time.Duration

	done chan struct{}
}

// newDetector loads the model, downloading it if needed, to run on device
// (see newEngine). It looks for objects within region of the frame.
func newDetector(camera string, geom frameGeom, matrix yuvMatrix, region image.Rectangle, device string) (*detector, error) {
	modelPath, err := ensureModel()
	if err != nil {
		return nil, err
	}
	eng, err := newEngine(device, modelPath, planTiles(region))
	if err != nil {
		return nil, err
	}
	d := &detector{camera: camera, geom: geom, matrix: matrix, eng: eng}
	d.setRegion(region)
	d.frames = make(chan []byte, 1)
	d.free = make(chan []byte, 1)
	d.free <- make([]byte, geom.frameLen())
	d.done = make(chan struct{})
	go d.run()
	return d, nil
}

func (d *detector) close() {
	close(d.frames)
	<-d.done
	d.eng.close()
}

// device names what the model runs on, e.g. "GPU".
func (d *detector) device() string { return d.eng.name() }

// submit hands a copy of an NV12 frame to the detector if it is due for
// one and idle.
func (d *detector) submit(frame []byte, now time.Time) {
	if now.Sub(d.lastSubmit) < detectInterval {
		return
	}
	select {
	case buf := <-d.free:
		copy(buf, frame)
		d.frames <- buf
		d.lastSubmit = now
	default: // still busy with the previous frame
	}
}

// current returns the latest detections, or nil once they are stale.
func (d *detector) current(now time.Time) []detection {
	d.mu.Lock()
	defer d.mu.Unlock()
	if now.Sub(d.at) > boxesShownFor {
		return nil
	}
	return d.latest
}

// lastDuration is how long the most recent analysis took.
func (d *detector) lastDuration() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.took
}

func (d *detector) run() {
	defer close(d.done)
	for buf := range d.frames {
		start := time.Now()
		if !d.due(buf, start) {
			d.skipped.Add(1)
			d.free <- buf
			continue
		}
		d.analyzed.Add(1)
		d.lastAnalysis = start
		dets, err := d.analyze(buf)
		if err != nil {
			fmt.Fprintf(os.Stderr, "peep: detection: %v\n", err)
		}
		now := time.Now()
		d.mu.Lock()
		d.latest, d.at, d.took = dets, now, now.Sub(start)
		d.mu.Unlock()
		if zones := d.zones.Load(); zones != nil {
			d.track.zones = *zones
		}
		if ev := d.track.update(dets, now); ev != nil {
			d.announce(buf, ev, dets, now)
		}
		d.free <- buf
	}
}

// due reports whether a frame should be analyzed: when something moved,
// something was in view at the last analysis, objects are waiting to be
// announced, or none has run for idleAnalyze.
func (d *detector) due(frame []byte, now time.Time) bool {
	moved := d.plan.Load().gate.moved(frame, d.geom)
	d.mu.Lock()
	inView := len(d.latest) > 0
	d.mu.Unlock()
	return moved || inView || len(d.track.pending) > 0 || now.Sub(d.lastAnalysis) >= idleAnalyze
}

// counts returns how many frames have been analyzed and skipped.
func (d *detector) counts() (analyzed, skipped int64) {
	return d.analyzed.Load(), d.skipped.Load()
}

// setZones sets the alert zones, in frame pixels.
func (d *detector) setZones(zones []zonePoly) {
	d.zones.Store(&zones)
}

// setRegion makes later analyses look within region of the frame.
func (d *detector) setRegion(region image.Rectangle) {
	d.plan.Store(newTilePlan(region))
}

// analyze runs the model on each tile of an NV12 frame, at the same time,
// and merges what they find.
func (d *detector) analyze(frame []byte) ([]detection, error) {
	p := d.plan.Load()
	found := make([][]detection, len(p.tiles))
	errs := make([]error, len(p.tiles))
	sem := make(chan struct{}, d.eng.parallel())
	var wg sync.WaitGroup
	for i, t := range p.tiles {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			found[i], errs[i] = d.analyzeTile(frame, t, p.tensors[i], p.region)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return mergeDetections(slices.Concat(found...)), nil
}

// analyzeTile runs the model on one tile, using tensor for its input.
func (d *detector) analyzeTile(frame []byte, t tile, tensor []float32, region image.Rectangle) ([]detection, error) {
	prepareTile(tensor, frame, d.geom, d.matrix, t)
	logits, boxes, err := d.eng.run(tensor, t.w, t.h)
	if err != nil {
		return nil, err
	}
	return decodeDFINE(logits, boxes, minScore, t, region), nil
}

// tile is a part of the frame that the model analyzes on its own.
type tile struct {
	src   image.Rectangle // in frame pixels
	w, h  int             // the model input it is scaled to, multiples of 32
	whole bool            // the overview of the whole region
}

// tilePlan is how a region of the frame is analyzed, with an input buffer
// for each tile.
type tilePlan struct {
	region  image.Rectangle
	tiles   []tile
	tensors [][]float32
	gate    *motionGate // only used by the detector's goroutine
}

func newTilePlan(region image.Rectangle) *tilePlan {
	p := &tilePlan{region: region, tiles: planTiles(region), gate: newMotionGate(region)}
	for _, t := range p.tiles {
		p.tensors = append(p.tensors, make([]float32, 3*t.w*t.h))
	}
	return p
}

// planTiles divides region into tiles, keeping their aspect ratio. A region
// small enough to be analyzed at tileScale or better in one go is one tile.
// Otherwise it is split into a grid of overlapping tiles analyzed at
// tileScale, or less if that would need more than maxTiles, plus an
// overview of the whole region.
func planTiles(region image.Rectangle) []tile {
	w, h := float64(region.Dx()), float64(region.Dy())
	overviewScale := modelInput / max(w, h)
	overview := tile{src: region, w: round32(w * overviewScale), h: round32(h * overviewScale), whole: true}
	if overviewScale >= tileScale {
		return []tile{overview}
	}
	s := tileScale
	nx, ny := 0, 0
	for {
		nx, ny = int(math.Ceil(w*s/maxTileInput)), int(math.Ceil(h*s/maxTileInput))
		if nx*ny <= maxTiles {
			break
		}
		s *= 0.9
	}
	cut := func(lo, size, n, i int) (int, int) {
		a, b := lo+i*size/n, lo+(i+1)*size/n
		o := int(tileOverlap * float64(size) / float64(n))
		if i > 0 {
			a -= o
		}
		if i < n-1 {
			b += o
		}
		return a, b
	}
	var tiles []tile
	for j := range ny {
		y0, y1 := cut(region.Min.Y, region.Dy(), ny, j)
		for i := range nx {
			x0, x1 := cut(region.Min.X, region.Dx(), nx, i)
			tiles = append(tiles, tile{
				src: image.Rect(x0, y0, x1, y1),
				w:   round32(float64(x1-x0) * s), h: round32(float64(y1-y0) * s),
			})
		}
	}
	return append(tiles, overview)
}

// regionRect is the region of a frame of geometry g given as fractions by
// r, or the whole frame for nil or a region too small to analyze.
func regionRect(r *[4]float64, g frameGeom) image.Rectangle {
	full := image.Rect(0, 0, g.width, g.height)
	if r == nil {
		return full
	}
	w, h := float64(g.width), float64(g.height)
	rect := image.Rect(int(r[0]*w), int(r[1]*h), int(r[2]*w), int(r[3]*h)).Intersect(full)
	if rect.Dx() < 32 || rect.Dy() < 32 {
		return full
	}
	return rect
}

// round32 rounds a size to the nearest multiple of 32, at least 32.
func round32(v float64) int { return max(32, int(math.Round(v/32))*32) }

// prepareTile scales a tile of an NV12 frame to the tile's model input, as
// RGB planes from 0 to 1, averaging the luma under each input pixel.
func prepareTile(dst []float32, frame []byte, g frameGeom, m yuvMatrix, t tile) {
	plane := t.w * t.h
	uv := frame[g.padW*g.padH:]
	sw, sh := t.src.Dx(), t.src.Dy()
	for y := range t.h {
		sy0 := t.src.Min.Y + y*sh/t.h
		sy1 := max(t.src.Min.Y+(y+1)*sh/t.h, sy0+1)
		for x := range t.w {
			sx0 := t.src.Min.X + x*sw/t.w
			sx1 := max(t.src.Min.X+(x+1)*sw/t.w, sx0+1)
			var sum, n int
			for sy := sy0; sy < sy1; sy++ {
				row := frame[sy*g.padW:]
				for sx := sx0; sx < sx1; sx++ {
					sum += int(row[sx])
				}
				n += sx1 - sx0
			}
			cx, cy := (sx0+sx1)/2/2, (sy0+sy1)/2/2
			c := uv[cy*g.padW+cx*2:]
			r, gg, b := m.rgb(uint8(sum/n), c[0], c[1])
			i := y*t.w + x
			dst[i], dst[plane+i], dst[2*plane+i] = float32(r)/255, float32(gg)/255, float32(b)/255
		}
	}
}

// decodeDFINE turns D-FINE's queries for tile t, each with 80 class logits
// and a box (cx, cy, w, h as fractions of the tile), into detections in
// frame coordinates. Boxes that touch an edge the tile shares with another
// are marked as cut, as they may be part of a larger object.
func decodeDFINE(logits, boxes []float32, minScore float32, t tile, region image.Rectangle) []detection {
	n := len(cocoNames)
	ox, oy := float32(t.src.Min.X), float32(t.src.Min.Y)
	fw, fh := float32(t.src.Dx()), float32(t.src.Dy())
	mx, my := fw/100, fh/100 // how near an edge counts as touching it
	var cands []detection
	for q := range len(boxes) / 4 {
		best, class := float32(math.Inf(-1)), 0
		for c, l := range logits[q*n : (q+1)*n] {
			if l > best {
				best, class = l, c
			}
		}
		score := float32(1 / (1 + math.Exp(-float64(best))))
		if score < minScore || classKind(class) == kindNone ||
			cocoNames[class] == "bird" && score < minBirdScore {
			continue
		}
		b := boxes[q*4 : q*4+4]
		cx, cy, w, h := b[0]*fw, b[1]*fh, b[2]*fw, b[3]*fh
		d := detection{
			class: class, score: score,
			x0: ox + clampF(cx-w/2, 0, fw), y0: oy + clampF(cy-h/2, 0, fh),
			x1: ox + clampF(cx+w/2, 0, fw), y1: oy + clampF(cy+h/2, 0, fh),
		}
		if !t.whole {
			d.cut = t.src.Min.X > region.Min.X && d.x0 < ox+mx ||
				t.src.Max.X < region.Max.X && d.x1 > ox+fw-mx ||
				t.src.Min.Y > region.Min.Y && d.y0 < oy+my ||
				t.src.Max.Y < region.Max.Y && d.y1 > oy+fh-my
		}
		cands = append(cands, d)
	}
	return cands
}

// mergeDetections combines what the tiles found. Of boxes overlapping by
// more than nmsIoU, only the most confident is kept, whatever the class, so
// one pickup is not reported as a truck and a car. Whole boxes are
// preferred to cut ones, and a cut box mostly inside another of its kind is
// a piece of that object. Pieces of an object that no tile saw whole are
// joined.
func mergeDetections(cands []detection) []detection {
	slices.SortFunc(cands, func(a, b detection) int {
		if a.cut != b.cut {
			if a.cut {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.score, a.score)
	})
	var kept []detection
	for _, c := range cands {
		if !slices.ContainsFunc(kept, func(k detection) bool {
			return overlap(k, c) > nmsIoU ||
				c.cut && classKind(k.class) == classKind(c.class) && within(c, k) > 0.6
		}) {
			kept = append(kept, c)
		}
	}
	for joined := true; joined; {
		joined = false
		for i := 0; i < len(kept) && !joined; i++ {
			for j := i + 1; j < len(kept); j++ {
				a, b := kept[i], kept[j]
				if a.cut && b.cut && classKind(a.class) == classKind(b.class) && overlap(a, b) > 0 {
					if b.score > a.score {
						a.class, a.score = b.class, b.score
					}
					a.x0, a.y0, a.x1, a.y1 = min(a.x0, b.x0), min(a.y0, b.y0), max(a.x1, b.x1), max(a.y1, b.y1)
					kept[i] = a
					kept = slices.Delete(kept, j, j+1)
					joined = true
					break
				}
			}
		}
	}
	return kept
}

// within is the fraction of a's area that is inside b.
func within(a, b detection) float32 {
	iw := min(a.x1, b.x1) - max(a.x0, b.x0)
	ih := min(a.y1, b.y1) - max(a.y0, b.y0)
	area := (a.x1 - a.x0) * (a.y1 - a.y0)
	if iw <= 0 || ih <= 0 || area <= 0 {
		return 0
	}
	return iw * ih / area
}

// overlap is the intersection over union of two boxes.
func overlap(a, b detection) float32 {
	iw := min(a.x1, b.x1) - max(a.x0, b.x0)
	ih := min(a.y1, b.y1) - max(a.y0, b.y0)
	if iw <= 0 || ih <= 0 {
		return 0
	}
	inter := iw * ih
	return inter / ((a.x1-a.x0)*(a.y1-a.y0) + (b.x1-b.x0)*(b.y1-b.y0) - inter)
}

func clampF(v, lo, hi float32) float32 { return max(lo, min(v, hi)) }

// announce saves the frame with its boxes and shows a notification that
// the objects of ev have appeared, unless it is quiet or ev is not worth one.
func (d *detector) announce(frame []byte, ev *event, dets []detection, now time.Time) {
	path, thumb, err := d.saveEvent(frame, ev.objs, dets, now)
	if err != nil {
		fmt.Fprintf(os.Stderr, "peep: saving detection: %v\n", err)
		return
	}
	summary := eventSummary(ev.objs)
	where := d.camera
	if ev.zone != "" {
		where += " · " + ev.zone
	}
	body := fmt.Sprintf("%s · %s · %.0f%% confident", where, now.Format("15:04:05"), ev.objs[0].score*100)
	outside := ""
	if !ev.notify {
		outside = " outside the alert zones"
	} else if ev.zone != "" {
		outside = " in " + ev.zone
	}
	fmt.Fprintf(os.Stderr, "peep: %s%s (%s)\n", strings.ToLower(summary[:1])+summary[1:], outside, path)
	clip := ""
	if d.clips != nil {
		clip = strings.TrimSuffix(path, ".jpg") + ".mp4"
		go func() {
			if err := d.clips.saveClip(now, clip); err != nil {
				fmt.Fprintf(os.Stderr, "peep: saving clip: %v\n", err)
			}
		}()
	}
	if d.quiet.Load() || !ev.notify {
		return
	}
	err = notifyImage(notification{image: path, thumb: thumb, clip: clip, summary: summary, body: body, category: "device"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "peep: detection notification: %v\n", err)
	}
}

// saveEvent writes the full frame, with the detections outlined and
// labelled, as a JPEG in the events directory, named after objs, and a
// thumbnail around objs beside it. The thumbnail is "" if it could not be
// written.
func (d *detector) saveEvent(frame []byte, objs, dets []detection, now time.Time) (path, thumb string, err error) {
	dir, err := eventsDir()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	img := nv12ToRGBA(frame, d.geom, d.matrix)
	for _, det := range dets {
		drawDetection(img, det, d.geom.width)
	}
	base := filepath.Join(dir, fmt.Sprintf("%s-%s-%s", now.Format("2006-01-02-15-04-05"), safeName(d.camera), eventClasses(objs)))
	if err := writeJPEG(base+".jpg", img); err != nil {
		return "", "", err
	}
	if err := saveThumb(base+".thumb.jpg", img, objs); err != nil {
		fmt.Fprintf(os.Stderr, "peep: saving detection thumbnail: %v\n", err)
		return base + ".jpg", "", nil
	}
	return base + ".jpg", base + ".thumb.jpg", nil
}

// safeName makes a camera name safe for use in a file name.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == os.PathSeparator || r < ' ' {
			return '_'
		}
		return r
	}, s)
}

// drawBox outlines det on img.
func drawBox(img *image.RGBA, det detection, c color.RGBA, thick int) {
	r := image.Rect(int(det.x0), int(det.y0), int(det.x1), int(det.y1)).Intersect(img.Rect)
	for _, edge := range []image.Rectangle{
		image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+thick),
		image.Rect(r.Min.X, r.Max.Y-thick, r.Max.X, r.Max.Y),
		image.Rect(r.Min.X, r.Min.Y, r.Min.X+thick, r.Max.Y),
		image.Rect(r.Max.X-thick, r.Min.Y, r.Max.X, r.Max.Y),
	} {
		edge = edge.Intersect(img.Rect)
		for y := edge.Min.Y; y < edge.Max.Y; y++ {
			for x := edge.Min.X; x < edge.Max.X; x++ {
				img.SetRGBA(x, y, c)
			}
		}
	}
}

// eventsDir holds the images saved for detections.
func eventsDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "peep", "detections"), nil
}

// pruneEventsPeriodically prunes the detection images now and then every
// pruneEvery until ctx is done.
func pruneEventsPeriodically(ctx context.Context) {
	dir, err := eventsDir()
	if err != nil {
		return
	}
	tick := time.NewTicker(pruneEvery)
	defer tick.Stop()
	for {
		if _, err := pruneEvents(dir, keepEventsFor, maxDetectionBytes(), time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "peep: pruning %s: %v\n", dir, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pruneEvents deletes files in dir older than maxAge, then, while the rest
// total more than maxBytes, the oldest pruneFraction of them (at least one).
// It returns how many files it deleted. A missing dir is not an error.
func pruneEvents(dir string, maxAge time.Duration, maxBytes int64, now time.Time) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	type file struct {
		path string
		size int64
		mod  time.Time
	}
	var files []file
	var total int64
	deleted := 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		f := file{filepath.Join(dir, e.Name()), info.Size(), info.ModTime()}
		if now.Sub(f.mod) > maxAge {
			if os.Remove(f.path) == nil {
				deleted++
			}
			continue
		}
		files = append(files, f)
		total += f.size
	}
	slices.SortFunc(files, func(a, b file) int { return a.mod.Compare(b.mod) })
	for total > maxBytes && len(files) > 0 {
		n := max(1, int(float64(len(files))*pruneFraction))
		for _, f := range files[:n] {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return deleted, err
			}
			deleted++
			total -= f.size
		}
		files = files[n:]
	}
	return deleted, nil
}

// ensureModel returns the path to the detection model, downloading and
// verifying it on first use.
func ensureModel() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "peep", "models", modelName)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "peep: downloading the detection model (%d MB) to %s\n", modelMB, path)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading model: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading model: %s", resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".model-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("downloading model: %w", err)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); sum != modelSHA256 {
		return "", errors.New("downloaded model failed its checksum; not using it")
	}
	return path, os.Rename(tmp.Name(), path)
}

// yuvMatrix converts limited-range YCbCr to RGB.
type yuvMatrix struct{ rv, gu, gv, bu float32 }

var (
	bt601 = yuvMatrix{1.402, 0.344136, 0.714136, 1.772}
	bt709 = yuvMatrix{1.5748, 0.187324, 0.468124, 1.8556}
)

// streamMatrix picks the matrix for ffprobe's color_space, as
// streamColorspace does for the renderer.
func streamMatrix(colorSpace string) yuvMatrix {
	switch colorSpace {
	case "smpte170m", "bt470bg", "fcc":
		return bt601
	}
	return bt709
}

func (m yuvMatrix) rgb(y, u, v uint8) (uint8, uint8, uint8) {
	yy := (float32(y) - 16) * (255.0 / 219)
	uu := (float32(u) - 128) * (255.0 / 224)
	vv := (float32(v) - 128) * (255.0 / 224)
	return clamp8(yy + m.rv*vv), clamp8(yy - m.gu*uu - m.gv*vv), clamp8(yy + m.bu*uu)
}

func clamp8(v float32) uint8 { return uint8(clampF(v+0.5, 0, 255)) }

// nv12ToRGBA converts a whole NV12 frame, without its padding.
func nv12ToRGBA(frame []byte, g frameGeom, m yuvMatrix) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, g.width, g.height))
	uv := frame[g.padW*g.padH:]
	for y := range g.height {
		row, crow := frame[y*g.padW:], uv[(y/2)*g.padW:]
		for x := range g.width {
			r, gg, b := m.rgb(row[x], crow[x&^1], crow[x|1])
			o := img.PixOffset(x, y)
			img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = r, gg, b, 255
		}
	}
	return img
}
