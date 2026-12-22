package main

import (
	"image"
	"testing"
)

func TestThumbRect(t *testing.T) {
	frame := image.Rect(0, 0, 2560, 1440)
	aspect := func(r image.Rectangle) float64 { return float64(r.Dx()) / float64(r.Dy()) }
	for _, tc := range []struct {
		name string
		objs []detection
	}{
		{"small person", []detection{box(person, 0.9, 300, 300, 100, 200)}},
		{"at the edge", []detection{box(person, 0.9, 0, 0, 50, 100)}},
		{"two apart", []detection{box(person, 0.9, 100, 300, 50, 100), box(dog, 0.9, 1500, 900, 80, 60)}},
		{"huge truck", []detection{box(truck, 0.9, 0, 0, 2400, 1400)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := thumbRect(tc.objs, frame)
			if !r.In(frame) || r.Dx() < 512 || aspect(r) < 1.7 || aspect(r) > 1.85 {
				t.Fatalf("thumbRect = %v", r)
			}
			for _, o := range tc.objs {
				if !image.Rect(int(o.x0), int(o.y0), int(o.x1), int(o.y1)).In(r) {
					t.Errorf("%v not inside %v", o, r)
				}
			}
		})
	}
}
