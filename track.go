package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Objects are followed from one analysis to the next as tracks, so that
// each is announced once however long it stays, and whatever class it
// flickers between: a pickup may be a car one moment and a truck the next.
const (
	confirmRuns = 2               // analyses in a row a new object must be seen in to be announced
	trackLost   = 3 * time.Second // a track not seen for this long has ended
	// A new track of a kind whose track ended this recently is taken to be
	// that object found again, such as a person who walked behind a car.
	reacquireWithin = 10 * time.Second
	// Objects confirmed within eventHold of the first are announced
	// together, so a cyclist is one notification, not two.
	eventHold = 500 * time.Millisecond

	// Places where an object has been seen are remembered until unseen
	// for spotMemory, so that one appearing in the same place (overlap
	// above spotIoU), like a garden lamp taken for a bird or a parked car
	// that flickers in and out at night, is not announced again. At most
	// maxSpots are kept.
	spotMemory = time.Hour
	spotIoU    = 0.6
	maxSpots   = 500
)

// track is one object followed across analyses.
type track struct {
	kind                kind
	det                 detection               // the latest sighting
	scores              [len(cocoNames)]float32 // confidence summed over sightings, by class
	streak              int                     // analyses in a row it was seen in, until confirmed
	firstSeen, lastSeen time.Time
	confirmed           bool
	outside             bool // its foot has been seen outside every alert zone
	zoneAlerted         bool // a notification said it was in an alert zone
}

// sighting is the latest detection of the track, labelled with the class
// it has most often and most confidently been taken for.
func (tr *track) sighting() detection {
	d := tr.det
	for c, s := range tr.scores {
		if s > tr.scores[d.class] {
			d.class = c
		}
	}
	return d
}

// tracker follows objects and decides which to announce. With alert
// zones, every new object is announced, but only those in a zone, or
// entering one later, are worth a notification.
type tracker struct {
	zones        []zonePoly
	tracks       []*track
	ended        []*track // confirmed tracks that ended within reacquireWithin
	spots        []spot
	pending      []pendingObj // waiting to be announced together
	pendingSince time.Time
}

// pendingObj is a track waiting to be announced, and the zone it is in or
// -1.
type pendingObj struct {
	tr   *track
	zone int
}

// event is objects announced together.
type event struct {
	objs   []detection // most confident first
	notify bool        // false when there are alert zones and none of objs is in one
	zone   string      // the zone they are in, if any
}

// spot is a place where an object of a kind has been seen.
type spot struct {
	det                 detection // the latest sighting there
	firstSeen, lastSeen time.Time
}

// update records one analysis and returns the objects to announce, if any.
func (t *tracker) update(dets []detection, now time.Time) *event {
	t.tracks = slices.DeleteFunc(t.tracks, func(tr *track) bool {
		if now.Sub(tr.lastSeen) <= trackLost {
			return false
		}
		if tr.confirmed {
			t.ended = append(t.ended, tr)
		}
		return true
	})
	t.ended = slices.DeleteFunc(t.ended, func(tr *track) bool { return now.Sub(tr.lastSeen) > reacquireWithin })
	matched := t.match(dets)
	seen := map[*track]bool{}
	for i, d := range dets {
		tr := matched[i]
		if tr == nil {
			tr = &track{kind: classKind(d.class), firstSeen: now}
			t.tracks = append(t.tracks, tr)
		}
		seen[tr] = true
		tr.det, tr.lastSeen = d, now
		tr.scores[d.class] += d.score
		zone := zoneOf(t.zones, d)
		if !tr.confirmed {
			if tr.streak++; tr.streak >= confirmRuns {
				t.confirm(tr, zone, now)
			}
		} else if len(t.zones) > 0 && zone >= 0 && tr.outside && !tr.zoneAlerted {
			t.queue(tr, zone, now) // it walked into a zone
		}
		if zone < 0 {
			tr.outside = true
		}
	}
	for _, tr := range t.tracks {
		if !seen[tr] {
			tr.streak = 0
		}
	}
	t.updateSpots(dets, now)
	return t.flush(now)
}

// match pairs detections with the tracks they continue, nearest first. A
// detection continues a track of its kind whose box it is near enough to.
func (t *tracker) match(dets []detection) []*track {
	type pair struct {
		det  int
		tr   *track
		cost float32
	}
	var pairs []pair
	for i, d := range dets {
		for _, tr := range t.tracks {
			if tr.kind == classKind(d.class) {
				if c := matchCost(tr.det, d); c < 1 {
					pairs = append(pairs, pair{i, tr, c})
				}
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int { return cmp.Compare(a.cost, b.cost) })
	matched := make([]*track, len(dets))
	used := map[*track]bool{}
	for _, p := range pairs {
		if matched[p.det] == nil && !used[p.tr] {
			matched[p.det], used[p.tr] = p.tr, true
		}
	}
	return matched
}

// matchCost is how far apart the centres of two boxes are, relative to the
// larger side of either: below 1 when one may be the other having moved.
func matchCost(a, b detection) float32 {
	dx := (a.x0 + a.x1 - b.x0 - b.x1) / 2
	dy := (a.y0 + a.y1 - b.y0 - b.y1) / 2
	size := max(a.x1-a.x0, a.y1-a.y0, b.x1-b.x0, b.y1-b.y0, 1)
	return float32(math.Hypot(float64(dx), float64(dy))) / size
}

// confirm marks a track as a real object in zone (or -1), and queues it to
// be announced unless it is an object found again or one that has not
// moved.
func (t *tracker) confirm(tr *track, zone int, now time.Time) {
	tr.confirmed = true
	best, bestCost := -1, float32(math.Inf(1))
	for i, e := range t.ended {
		if c := matchCost(e.det, tr.det); e.kind == tr.kind && c < bestCost {
			best, bestCost = i, c
		}
	}
	if best >= 0 {
		e := t.ended[best]
		tr.outside, tr.zoneAlerted = e.outside, e.zoneAlerted
		t.ended = slices.Delete(t.ended, best, best+1)
		return
	}
	if i := t.spotOf(tr.det); i >= 0 && t.spots[i].firstSeen.Before(tr.firstSeen) {
		return // something was already seen here before it appeared
	}
	t.queue(tr, zone, now)
}

// queue adds a track to those to be announced, in zone or -1.
func (t *tracker) queue(tr *track, zone int, now time.Time) {
	if zone >= 0 {
		tr.zoneAlerted = true
	}
	for i, p := range t.pending {
		if p.tr == tr {
			t.pending[i].zone = max(p.zone, zone)
			return
		}
	}
	if len(t.pending) == 0 {
		t.pendingSince = now
	}
	t.pending = append(t.pending, pendingObj{tr, zone})
}

// flush returns the queued objects once eventHold has passed since the
// first was queued.
func (t *tracker) flush(now time.Time) *event {
	if len(t.pending) == 0 || now.Sub(t.pendingSince) < eventHold {
		return nil
	}
	ev := &event{notify: len(t.zones) == 0}
	for _, p := range t.pending {
		ev.objs = append(ev.objs, p.tr.sighting())
		if p.zone >= 0 && p.zone < len(t.zones) && !ev.notify {
			ev.notify, ev.zone = true, zoneLabel(t.zones, p.zone)
		}
	}
	t.pending = nil
	slices.SortStableFunc(ev.objs, func(a, b detection) int { return cmp.Compare(b.score, a.score) })
	return ev
}

// spotOf returns the index of the spot d is at, or -1.
func (t *tracker) spotOf(d detection) int {
	best, bestIoU := -1, float32(spotIoU)
	for i, s := range t.spots {
		if classKind(s.det.class) == classKind(d.class) {
			if iou := overlap(s.det, d); iou > bestIoU {
				best, bestIoU = i, iou
			}
		}
	}
	return best
}

// updateSpots records where dets were seen and forgets old spots.
func (t *tracker) updateSpots(dets []detection, now time.Time) {
	t.spots = slices.DeleteFunc(t.spots, func(s spot) bool { return now.Sub(s.lastSeen) > spotMemory })
	for _, d := range dets {
		if i := t.spotOf(d); i >= 0 {
			t.spots[i].det, t.spots[i].lastSeen = d, now
		} else {
			t.spots = append(t.spots, spot{det: d, firstSeen: now, lastSeen: now})
		}
	}
	if len(t.spots) > maxSpots {
		slices.SortFunc(t.spots, func(a, b spot) int { return b.lastSeen.Compare(a.lastSeen) })
		t.spots = t.spots[:maxSpots]
	}
}

// eventSummary names the objects announced together, most confident
// first, e.g. "Person and bicycle detected" or "2 × car detected".
func eventSummary(objs []detection) string {
	counts := map[int]int{}
	var classes []int
	for _, d := range objs {
		if counts[d.class] == 0 {
			classes = append(classes, d.class)
		}
		counts[d.class]++
	}
	var parts []string
	for _, c := range classes {
		if n := counts[c]; n > 1 {
			parts = append(parts, fmt.Sprintf("%d × %s", n, cocoNames[c]))
		} else {
			parts = append(parts, cocoNames[c])
		}
	}
	s := parts[0]
	if len(parts) > 1 {
		s = strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	}
	return strings.ToUpper(s[:1]) + s[1:] + " detected"
}

// eventClasses names the classes of objects announced together for a file
// name, e.g. "person-bicycle".
func eventClasses(objs []detection) string {
	var names []string
	for _, d := range objs {
		if n := strings.ReplaceAll(cocoNames[d.class], " ", "-"); !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return strings.Join(names, "-")
}
