package main

import (
	"image"
	"math"
	"time"
)

// Frames in which nothing moves are not analyzed, which saves running the
// model several times a second on an empty street. Motion is measured on
// a small greyscale thumbnail of the detection region, motionWidth cells
// across, against a background that follows the scene slowly (by
// motionAlpha each frame). A cell has changed when its brightness differs
// from the background's by more than motionDiff, out of 255, after taking
// out the change in the region as a whole, so that the camera adjusting
// its exposure or switching to infrared is not motion. At least
// motionCells must change. Even without motion, a frame is analyzed
// every idleAnalyze, and every frame is while objects are in view.
const (
	motionWidth = 160
	motionAlpha = 0.05
	motionDiff  = 10
	motionCells = 3
	idleAnalyze = 5 * time.Second
)

// motionGate tells whether anything moved in a region of the frame.
type motionGate struct {
	region image.Rectangle
	w, h   int
	bg     []float32 // the background brightness of each cell
	cur    []float32
}

func newMotionGate(region image.Rectangle) *motionGate {
	w := min(motionWidth, region.Dx())
	h := max(1, int(math.Round(float64(w)*float64(region.Dy())/float64(region.Dx()))))
	h = min(h, region.Dy())
	return &motionGate{region: region, w: w, h: h, cur: make([]float32, w*h)}
}

// moved compares an NV12 frame with the background, then updates the
// background. The first frame always counts as motion.
func (m *motionGate) moved(frame []byte, g frameGeom) bool {
	m.thumbnail(frame, g)
	if m.bg == nil {
		m.bg = append([]float32(nil), m.cur...)
		return true
	}
	var mean float32
	for i, c := range m.cur {
		mean += c - m.bg[i]
	}
	mean /= float32(len(m.cur))
	changed := 0
	for i, c := range m.cur {
		if d := c - m.bg[i] - mean; d > motionDiff || d < -motionDiff {
			changed++
		}
		m.bg[i] += motionAlpha * (c - m.bg[i])
	}
	return changed >= motionCells
}

// thumbnail averages the luma of each cell into m.cur, sampling every
// other pixel and row, which is plenty for cells many pixels wide.
func (m *motionGate) thumbnail(frame []byte, g frameGeom) {
	r := m.region
	for cy := range m.h {
		y0, y1 := r.Min.Y+cy*r.Dy()/m.h, r.Min.Y+(cy+1)*r.Dy()/m.h
		for cx := range m.w {
			x0, x1 := r.Min.X+cx*r.Dx()/m.w, r.Min.X+(cx+1)*r.Dx()/m.w
			sum, n := 0, 0
			for y := y0; y < y1; y += 2 {
				row := frame[y*g.padW:]
				for x := x0; x < x1; x += 2 {
					sum += int(row[x])
					n++
				}
			}
			m.cur[cy*m.w+cx] = float32(sum) / float32(max(n, 1))
		}
	}
}
