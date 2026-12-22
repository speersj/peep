package main

import "github.com/Zyko0/go-sdl3/sdl"

// helpSection is a group of keyboard shortcuts shown in the help overlay.
type helpSection struct {
	title string
	keys  [][2]string // key, what it does
}

// helpSections lists the shortcuts that apply in mode, the ones for the
// drawing in progress first. The debug font only has ASCII.
func helpSections(mode editMode) []helpSection {
	quit := "esc, q"
	var sections []helpSection
	switch mode {
	case editRegion:
		quit = "q" // esc cancels the drawing
		sections = append(sections, helpSection{"Detection area", [][2]string{
			{"drag", "draw the area"},
			{"enter", "save"},
			{"backspace", "use the whole frame"},
			{"esc", "cancel"},
		}})
	case editZones:
		quit = "q"
		sections = append(sections, helpSection{"Alert zones", [][2]string{
			{"click", "place a corner"},
			{"enter", "close the zone, or save"},
			{"backspace", "undo"},
			{"c", "clear all"},
			{"esc", "cancel"},
		}})
	}
	return append(sections, helpSection{"Keys", [][2]string{
		{quit, "quit"},
		{"space", "screenshot"},
		{"t", "detection on/off"},
		{"n", "notifications on/off"},
		{"r", "draw the detection area"},
		{"a", "draw alert zones"},
		{"hold / or ?", "show these keys"},
	}})
}

// isHelpKey reports whether k shows the help overlay while held. With
// SDL's default keycode options, shift+/ arrives as '?'.
func isHelpKey(k sdl.Keycode) bool {
	return k == sdl.K_SLASH || k == sdl.K_QUESTION
}

// helpKeyEvent shows the help overlay while a help key is held, and reports
// whether ev was one. The physical key is remembered, so that letting go
// of shift before the key still hides it.
func (p *player) helpKeyEvent(ev *sdl.Event) bool {
	switch ev.Type {
	case sdl.EVENT_KEY_DOWN:
		k := ev.KeyboardEvent()
		if !isHelpKey(k.Key) {
			return false
		}
		p.helpKey = k.Scancode
		return true
	case sdl.EVENT_KEY_UP:
		k := ev.KeyboardEvent()
		if p.helpKey == sdl.SCANCODE_UNKNOWN || k.Scancode != p.helpKey {
			return false
		}
		p.helpKey = sdl.SCANCODE_UNKNOWN
		return true
	case sdl.EVENT_WINDOW_FOCUS_LOST:
		// The key may be let go in another window.
		p.helpKey = sdl.SCANCODE_UNKNOWN
	}
	return false
}

// drawHelp dims the video and lists the keyboard shortcuts in the middle of
// it, at the same size on screen as badges unless that would not fit.
func (p *player) drawHelp() {
	sections := helpSections(p.editing)
	keyCols, descCols, rows := 0, 0, 0
	for i, s := range sections {
		if i > 0 {
			rows++ // a gap between sections
		}
		rows++
		keyCols = max(keyCols, len(s.title))
		for _, k := range s.keys {
			keyCols = max(keyCols, len(k[0]))
			descCols = max(descCols, len(k[1]))
			rows++
		}
	}
	const gapCols, padCols, lineHeight = 3, 2, 1.6 // in characters
	cols := keyCols + gapCols + descCols

	// Panel size in characters, then in frame pixels.
	fw, fh := float32(p.geom.width), float32(p.geom.height)
	pw := float32(cols + 2*padCols)
	ph := float32(rows)*lineHeight + 2*padCols
	font := float32(sdl.DEBUG_TEXT_FONT_CHARACTER_SIZE)
	scale := min(p.screenScale()*badgeTextScale, 0.95*fw/(pw*font), 0.95*fh/(ph*font))
	char := font * scale
	w, h := pw*char, ph*char
	x0, y0 := (fw-w)/2, (fh-h)/2

	r := p.renderer
	r.SetDrawBlendMode(sdl.BLENDMODE_BLEND)
	r.SetDrawColor(0, 0, 0, 120)
	r.RenderFillRect(&sdl.FRect{W: fw, H: fh})
	r.SetDrawColor(0, 0, 0, 220)
	r.RenderFillRect(&sdl.FRect{X: x0, Y: y0, W: w, H: h})
	r.SetDrawBlendMode(sdl.BLENDMODE_NONE)

	r.SetScale(scale, scale)
	defer r.SetScale(1, 1)
	// Text positions are in frame pixels divided by the scale.
	tx := (x0 + padCols*char) / scale
	dx := tx + float32(keyCols+gapCols)*font
	ty := (y0 + padCols*char) / scale
	line := lineHeight * font
	for i, s := range sections {
		if i > 0 {
			ty += line
		}
		r.SetDrawColor(255, 200, 0, 255)
		r.DebugText(tx, ty, s.title)
		ty += line
		for _, k := range s.keys {
			r.SetDrawColor(255, 255, 255, 255)
			r.DebugText(tx, ty, k[0])
			r.SetDrawColor(190, 190, 190, 255)
			r.DebugText(dx, ty, k[1])
			ty += line
		}
	}
}
