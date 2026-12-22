package main

import (
	"fmt"
	"strings"
)

// alertZone is an area of the frame where objects are worth a
// notification, such as the path to the door. Points are fractions of the
// frame's width and height.
type alertZone struct {
	Name   string       `json:"name,omitempty"`
	Points [][2]float64 `json:"points"`
}

// zonePoly is an alert zone in frame pixels.
type zonePoly struct {
	name string
	pts  [][2]float32
}

// zonePolys converts zones to frame pixels, skipping any with fewer than
// three points.
func zonePolys(zones []alertZone, g frameGeom) []zonePoly {
	var out []zonePoly
	for _, z := range zones {
		if len(z.Points) < 3 {
			continue
		}
		p := zonePoly{name: z.Name}
		for _, pt := range z.Points {
			p.pts = append(p.pts, [2]float32{float32(pt[0]) * float32(g.width), float32(pt[1]) * float32(g.height)})
		}
		out = append(out, p)
	}
	return out
}

// contains reports whether x, y is inside the polygon, by counting the
// edges a ray to its right crosses.
func (z zonePoly) contains(x, y float32) bool {
	in := false
	for i, j := 0, len(z.pts)-1; i < len(z.pts); j, i = i, i+1 {
		a, b := z.pts[i], z.pts[j]
		if (a[1] > y) != (b[1] > y) && x < (b[0]-a[0])*(y-a[1])/(b[1]-a[1])+a[0] {
			in = !in
		}
	}
	return in
}

// zoneOf returns the index of the first zone containing the foot of d,
// the middle of its bottom edge, where a person or vehicle stands, or -1.
func zoneOf(zones []zonePoly, d detection) int {
	for i, z := range zones {
		if z.contains((d.x0+d.x1)/2, d.y1) {
			return i
		}
	}
	return -1
}

// zoneLabel is how a zone is named in notifications.
func zoneLabel(zones []zonePoly, i int) string {
	if name := strings.TrimSpace(zones[i].name); name != "" {
		return name
	}
	return fmt.Sprintf("zone %d", i+1)
}
