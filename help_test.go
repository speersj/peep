package main

import (
	"testing"
	"unsafe"

	"github.com/Zyko0/go-sdl3/sdl"
)

// keyEvent makes a key event, as SDL would deliver it.
func keyEvent(t sdl.EventType, key sdl.Keycode, sc sdl.Scancode) *sdl.Event {
	var ev sdl.Event
	k := (*sdl.KeyboardEvent)(unsafe.Pointer(&ev))
	k.Type, k.Key, k.Scancode, k.Down = t, key, sc, t == sdl.EVENT_KEY_DOWN
	return &ev
}

func TestHelpShownWhileHeld(t *testing.T) {
	p := &player{}
	if p.helpKeyEvent(keyEvent(sdl.EVENT_KEY_DOWN, sdl.K_T, sdl.SCANCODE_T)) {
		t.Fatal("t used as the help key")
	}
	// Shift+/ arrives as '?', and is let go after shift, as '/'.
	if !p.helpKeyEvent(keyEvent(sdl.EVENT_KEY_DOWN, sdl.K_QUESTION, sdl.SCANCODE_SLASH)) || p.helpKey == sdl.SCANCODE_UNKNOWN {
		t.Fatal("? did not show help")
	}
	p.helpKeyEvent(keyEvent(sdl.EVENT_KEY_UP, sdl.K_T, sdl.SCANCODE_T))
	if p.helpKey == sdl.SCANCODE_UNKNOWN {
		t.Fatal("letting go of another key hid help")
	}
	if !p.helpKeyEvent(keyEvent(sdl.EVENT_KEY_UP, sdl.K_SLASH, sdl.SCANCODE_SLASH)) || p.helpKey != sdl.SCANCODE_UNKNOWN {
		t.Fatal("letting go of / did not hide help")
	}

	p.helpKeyEvent(keyEvent(sdl.EVENT_KEY_DOWN, sdl.K_SLASH, sdl.SCANCODE_SLASH))
	p.helpKeyEvent(&sdl.Event{Type: sdl.EVENT_WINDOW_FOCUS_LOST})
	if p.helpKey != sdl.SCANCODE_UNKNOWN {
		t.Fatal("help still shown after losing focus")
	}
}

func TestHelpSections(t *testing.T) {
	for mode, want := range map[editMode]int{editNone: 1, editRegion: 2, editZones: 2} {
		sections := helpSections(mode)
		if len(sections) != want {
			t.Errorf("mode %d: %d sections; want %d", mode, len(sections), want)
		}
		for _, s := range sections {
			texts := []string{s.title}
			for _, k := range s.keys {
				texts = append(texts, k[0], k[1])
			}
			for _, text := range texts {
				for _, c := range text {
					if c < ' ' || c > '~' {
						t.Errorf("mode %d: %q is not ASCII, which the debug font needs", mode, text)
						break
					}
				}
			}
		}
	}
}
