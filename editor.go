package main

import (
	"fmt"
	"image"
	"math"
	"os"
	"time"

	"github.com/Zyko0/go-sdl3/sdl"
)

// editMode is what the mouse is drawing in the video window, if anything.
type editMode int

const (
	editNone   editMode = iota
	editRegion          // the part of the frame detection looks at
	editZones           // the alert zones
)

// regionEditor is the state of drawing the detection region.
type regionEditor struct {
	draft    image.Rectangle // the region as drawn so far, in frame pixels
	dragging bool
	from     image.Point // where the drag started
}

// zoneEditor is the state of drawing alert zones.
type zoneEditor struct {
	zones   []alertZone  // the finished zones
	current [][2]float64 // the corners of the zone being drawn, as fractions
}

// zoneColor is the colour alert zones are drawn in.
var zoneColor = sdl.FColor{R: 1, G: 0.3, B: 0.8, A: 1}

// frameFull is the whole frame, in frame pixels.
func (p *player) frameFull() image.Rectangle {
	return image.Rect(0, 0, p.geom.width, p.geom.height)
}

// framePoint converts a mouse position in the window to frame pixels,
// clamped to the frame.
func (p *player) framePoint(wx, wy float32) image.Point {
	x, y, err := p.renderer.RenderCoordinatesFromWindow(wx, wy)
	if err != nil {
		return image.Point{}
	}
	return image.Pt(
		int(clampF(x, 0, float32(p.geom.width))),
		int(clampF(y, 0, float32(p.geom.height))),
	)
}

// startRegionEdit starts drawing the detection region, from the current one.
func (p *player) startRegionEdit() {
	p.editing = editRegion
	p.region = regionEditor{draft: regionRect(p.detection.Region, p.geom)}
}

// startZoneEdit starts drawing alert zones, from the current ones.
func (p *player) startZoneEdit() {
	p.editing = editZones
	p.zoneEdit = zoneEditor{zones: append([]alertZone(nil), p.detection.Zones...)}
}

// editEvent handles an event while editing and reports whether it was used.
func (p *player) editEvent(ev *sdl.Event) bool {
	if p.editing == editNone {
		return false
	}
	if ev.Type == sdl.EVENT_KEY_DOWN && ev.KeyboardEvent().Key == sdl.K_ESCAPE {
		p.editing = editNone
		p.showToast("Unchanged", time.Now())
		return true
	}
	if p.editing == editZones {
		return p.zoneEvent(ev)
	}
	return p.regionEvent(ev)
}

// regionEvent handles an event while drawing the detection region.
func (p *player) regionEvent(ev *sdl.Event) bool {
	switch ev.Type {
	case sdl.EVENT_KEY_DOWN:
		switch ev.KeyboardEvent().Key {
		case sdl.K_RETURN, sdl.K_KP_ENTER:
			p.finishRegionEdit()
			return true
		case sdl.K_BACKSPACE:
			p.region.draft = p.frameFull()
			return true
		}
	case sdl.EVENT_MOUSE_BUTTON_DOWN:
		if m := ev.MouseButtonEvent(); sdl.MouseButtonFlags(m.Button) == sdl.BUTTON_LEFT {
			p.region.dragging, p.region.from = true, p.framePoint(m.X, m.Y)
			return true
		}
	case sdl.EVENT_MOUSE_MOTION:
		if p.region.dragging {
			m := ev.MouseMotionEvent()
			p.region.draft = image.Rectangle{p.region.from, p.framePoint(m.X, m.Y)}.Canon()
			return true
		}
	case sdl.EVENT_MOUSE_BUTTON_UP:
		if p.region.dragging {
			m := ev.MouseButtonEvent()
			p.region.draft = image.Rectangle{p.region.from, p.framePoint(m.X, m.Y)}.Canon()
			p.region.dragging = false
			return true
		}
	}
	return false
}

// finishRegionEdit saves the region drawn and makes detection use it.
func (p *player) finishRegionEdit() {
	p.editing = editNone
	r := p.region.draft
	if r.Dx() < 32 || r.Dy() < 32 || r == p.frameFull() {
		p.detection.Region = nil
	} else {
		w, h := float64(p.geom.width), float64(p.geom.height)
		p.detection.Region = &[4]float64{
			float64(r.Min.X) / w, float64(r.Min.Y) / h,
			float64(r.Max.X) / w, float64(r.Max.Y) / h,
		}
	}
	region := regionRect(p.detection.Region, p.geom)
	if p.det != nil {
		p.det.setRegion(region)
	}
	msg := "Detecting in the whole frame"
	if p.detection.Region != nil {
		msg = fmt.Sprintf("Detecting in the area drawn (%d tiles)", len(planTiles(region)))
	}
	p.showToast(msg, time.Now())
	p.saveDetection()
}

// zoneEvent handles an event while drawing alert zones.
func (p *player) zoneEvent(ev *sdl.Event) bool {
	z := &p.zoneEdit
	switch ev.Type {
	case sdl.EVENT_KEY_DOWN:
		switch ev.KeyboardEvent().Key {
		case sdl.K_RETURN, sdl.K_KP_ENTER:
			switch {
			case len(z.current) >= 3:
				z.zones = append(z.zones, alertZone{Points: z.current})
				z.current = nil
			case len(z.current) == 0:
				p.finishZoneEdit()
			}
			return true
		case sdl.K_BACKSPACE:
			if n := len(z.current); n > 0 {
				z.current = z.current[:n-1]
			} else if n := len(z.zones); n > 0 {
				z.zones = z.zones[:n-1]
			}
			return true
		case sdl.K_C:
			z.zones, z.current = nil, nil
			return true
		}
	case sdl.EVENT_MOUSE_BUTTON_DOWN:
		if m := ev.MouseButtonEvent(); sdl.MouseButtonFlags(m.Button) == sdl.BUTTON_LEFT {
			pt := p.framePoint(m.X, m.Y)
			z.current = append(z.current, [2]float64{
				float64(pt.X) / float64(p.geom.width), float64(pt.Y) / float64(p.geom.height),
			})
			return true
		}
	}
	return false
}

// finishZoneEdit saves the zones drawn and makes detection use them. Zones
// keep the names they had, which can be changed in cameras.json.
func (p *player) finishZoneEdit() {
	p.editing = editNone
	zones := p.zoneEdit.zones
	for i := range zones {
		if zones[i].Name == "" {
			zones[i].Name = fmt.Sprintf("zone %d", i+1)
		}
	}
	p.detection.Zones = zones
	if p.det != nil {
		p.det.setZones(zonePolys(zones, p.geom))
	}
	msg := "No alert zones: notifying for everything"
	if len(zones) > 0 {
		msg = fmt.Sprintf("Notifying only in %d alert zone(s)", len(zones))
	}
	p.showToast(msg, time.Now())
	p.saveDetection()
}

// saveDetection saves the camera's detection settings.
func (p *player) saveDetection() {
	if err := saveCameraDetection(p.camera, p.detection); err != nil {
		fmt.Fprintf(os.Stderr, "peep: saving detection settings: %v\n", err)
	}
}

// drawRegionEdit shows the region being drawn, dimming the rest of the frame,
// with the tiles it will be analyzed in.
func (p *player) drawRegionEdit() {
	r := p.renderer
	full, reg := p.frameFull(), p.region.draft
	r.SetDrawBlendMode(sdl.BLENDMODE_BLEND)
	r.SetDrawColor(0, 0, 0, 160)
	for _, out := range []image.Rectangle{
		image.Rect(full.Min.X, full.Min.Y, full.Max.X, reg.Min.Y),
		image.Rect(full.Min.X, reg.Max.Y, full.Max.X, full.Max.Y),
		image.Rect(full.Min.X, reg.Min.Y, reg.Min.X, reg.Max.Y),
		image.Rect(reg.Max.X, reg.Min.Y, full.Max.X, reg.Max.Y),
	} {
		if !out.Empty() {
			r.RenderFillRect(frect(out))
		}
	}
	r.SetDrawBlendMode(sdl.BLENDMODE_NONE)
	if reg.Dx() >= 32 && reg.Dy() >= 32 {
		thick := max(1, p.screenScale())
		r.SetDrawColor(255, 255, 255, 255)
		for _, t := range planTiles(reg) {
			if !t.whole {
				p.outline(t.src, thick)
			}
		}
		r.SetDrawColor(255, 200, 0, 255)
		p.outline(reg, 2*thick)
	}
	p.drawBadge("drag: area  enter: save  bksp: all  esc: cancel", false)
}

// drawZoneEdit shows the zones drawn so far and the one being drawn.
func (p *player) drawZoneEdit() {
	thick := 2 * max(1, p.screenScale())
	for _, z := range p.zoneEdit.zones {
		p.drawPolyline(z.Points, true, thick, zoneColor)
	}
	cur := p.zoneEdit.current
	p.drawPolyline(cur, false, thick, sdl.FColor{R: 1, G: 1, B: 1, A: 1})
	p.renderer.SetDrawColor(255, 255, 255, 255)
	for _, pt := range cur {
		x, y := float32(pt[0])*float32(p.geom.width), float32(pt[1])*float32(p.geom.height)
		p.renderer.RenderFillRect(&sdl.FRect{X: x - 2*thick, Y: y - 2*thick, W: 4 * thick, H: 4 * thick})
	}
	p.drawBadge("click: corner  enter: close/save  bksp: undo  c: clear", false)
}

// drawZones outlines the alert zones.
func (p *player) drawZones() {
	for _, z := range p.detection.Zones {
		p.drawPolyline(z.Points, true, max(1, p.screenScale()), zoneColor)
	}
}

// drawPolyline draws lines thick frame pixels wide through pts, given as
// fractions of the frame, back to the first if closed.
func (p *player) drawPolyline(pts [][2]float64, closed bool, thick float32, c sdl.FColor) {
	w, h := float64(p.geom.width), float64(p.geom.height)
	n := len(pts)
	if !closed {
		n--
	}
	var verts []sdl.Vertex
	var idx []int32
	for i := 0; i < n; i++ {
		a, b := pts[i], pts[(i+1)%len(pts)]
		ax, ay, bx, by := a[0]*w, a[1]*h, b[0]*w, b[1]*h
		l := math.Hypot(bx-ax, by-ay)
		if l == 0 {
			continue
		}
		// Offsets across the line, half the thickness each way.
		nx, ny := float32(-(by-ay)/l)*thick/2, float32((bx-ax)/l)*thick/2
		base := int32(len(verts))
		for _, v := range [][2]float32{
			{float32(ax) + nx, float32(ay) + ny}, {float32(ax) - nx, float32(ay) - ny},
			{float32(bx) + nx, float32(by) + ny}, {float32(bx) - nx, float32(by) - ny},
		} {
			verts = append(verts, sdl.Vertex{Position: sdl.FPoint{X: v[0], Y: v[1]}, Color: c})
		}
		idx = append(idx, base, base+1, base+2, base+1, base+3, base+2)
	}
	if len(verts) > 0 {
		p.renderer.RenderGeometry(nil, verts, idx)
	}
}

// outline draws the edges of rect, thick frame pixels wide, in the current
// draw colour.
func (p *player) outline(rect image.Rectangle, thick float32) {
	x0, y0 := float32(rect.Min.X), float32(rect.Min.Y)
	w, h := float32(rect.Dx()), float32(rect.Dy())
	p.renderer.RenderFillRects([]sdl.FRect{
		{X: x0, Y: y0, W: w, H: thick},
		{X: x0, Y: y0 + h - thick, W: w, H: thick},
		{X: x0, Y: y0, W: thick, H: h},
		{X: x0 + w - thick, Y: y0, W: thick, H: h},
	})
}

func frect(r image.Rectangle) *sdl.FRect {
	return &sdl.FRect{X: float32(r.Min.X), Y: float32(r.Min.Y), W: float32(r.Dx()), H: float32(r.Dy())}
}
