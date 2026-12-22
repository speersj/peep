package main

import (
	"testing"
	"time"
)

// box is a detection of class at x, y, w pixels wide and h high.
func box(class int, score, x, y, w, h float32) detection {
	return detection{class: class, score: score, x0: x, y0: y, x1: x + w, y1: y + h}
}

const (
	person     = 0
	bicycle    = 1
	car        = 2
	motorcycle = 3
	truck      = 7
	bird       = 14
	dog        = 16
)

// runs feeds the tracker an analysis every quarter second from start s,
// with frames(i) for the i-th, and returns what it announced at each.
func runs(tr *tracker, start time.Time, s float64, n int, frames func(i int) []detection) [][]detection {
	out, _ := runEvents(tr, start, s, n, frames)
	return out
}

// runEvents is runs, also returning the events themselves.
func runEvents(tr *tracker, start time.Time, s float64, n int, frames func(i int) []detection) ([][]detection, []*event) {
	var out [][]detection
	var evs []*event
	for i := range n {
		at := start.Add(time.Duration((s + float64(i)*0.25) * float64(time.Second)))
		ev := tr.update(frames(i), at)
		if ev == nil {
			out = append(out, nil)
			continue
		}
		out = append(out, ev.objs)
		evs = append(evs, ev)
	}
	return out, evs
}

// announced flattens what runs returned.
func announced(got [][]detection) []detection {
	var all []detection
	for _, g := range got {
		all = append(all, g...)
	}
	return all
}

func TestTrackerAnnouncesOnce(t *testing.T) {
	var tr tracker
	start := time.Now()
	walking := func(i int) []detection { return []detection{box(person, 0.8, 100+float32(i)*20, 300, 60, 160)} }

	got := runs(&tr, start, 0, 4, walking)
	if got[0] != nil {
		t.Fatalf("announced after one sighting: %v", got[0])
	}
	all := announced(got)
	if len(all) != 1 || all[0].class != person {
		t.Fatalf("announced %v; want one person", all)
	}
	// Still walking: not announced again.
	if all := announced(runs(&tr, start, 1, 40, func(i int) []detection { return walking(i + 4) })); len(all) != 0 {
		t.Fatalf("announced again while present: %v", all)
	}
	// Lost behind something for a few seconds, then found: the same person.
	if all := announced(runs(&tr, start, 16, 4, func(i int) []detection { return walking(i + 60) })); len(all) != 0 {
		t.Fatalf("announced when found again: %v", all)
	}
	// Gone for longer than reacquireWithin, then someone else: new.
	if all := announced(runs(&tr, start, 40, 4, func(i int) []detection { return walking(i + 100) })); len(all) != 1 {
		t.Fatalf("not announced after a long absence: %v", all)
	}
	// A blip that is never confirmed is ignored.
	if all := announced(runs(&tr, start, 60, 1, func(int) []detection { return []detection{box(dog, 0.6, 900, 500, 80, 60)} })); len(all) != 0 {
		t.Fatalf("unconfirmed dog announced: %v", all)
	}
}

// A second person arriving while the first is still there is announced.
func TestTrackerSecondPerson(t *testing.T) {
	var tr tracker
	start := time.Now()
	first := box(person, 0.8, 100, 300, 60, 160)
	second := box(person, 0.7, 900, 300, 60, 160)
	runs(&tr, start, 0, 8, func(int) []detection { return []detection{first} })
	all := announced(runs(&tr, start, 2, 8, func(int) []detection { return []detection{first, second} }))
	if len(all) != 1 || all[0].x0 != 900 {
		t.Fatalf("announced %v; want the second person", all)
	}
}

// A pickup taken for a truck one moment and a car the next is one vehicle,
// announced as what it was most confidently taken for.
func TestTrackerClassFlips(t *testing.T) {
	var tr tracker
	start := time.Now()
	all := announced(runs(&tr, start, 0, 10, func(i int) []detection {
		if i%2 == 0 {
			return []detection{box(truck, 0.9, 500+float32(i)*30, 200, 600, 250)}
		}
		return []detection{box(car, 0.6, 500+float32(i)*30, 200, 600, 250)}
	}))
	if len(all) != 1 || all[0].class != truck {
		t.Fatalf("announced %v; want one truck", all)
	}
}

// A cyclist, whose bicycle is sometimes taken for a motorcycle, is one
// notification for the person and the bicycle.
func TestTrackerCyclist(t *testing.T) {
	var tr tracker
	start := time.Now()
	got := runs(&tr, start, 0, 6, func(i int) []detection {
		x := 100 + float32(i)*40
		vehicle := box(bicycle, 0.85, x, 340, 170, 130)
		if i == 1 {
			vehicle.class = motorcycle
		}
		return []detection{box(person, 0.75, x+40, 220, 80, 200), vehicle}
	})
	n := 0
	for _, g := range got {
		if g != nil {
			n++
			if len(g) != 2 {
				t.Fatalf("announced %v; want the person and the bicycle together", g)
			}
			if s := eventSummary(g); s != "Bicycle and person detected" {
				t.Errorf("summary %q", s)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d notifications; want 1: %v", n, got)
	}
}

// An object that comes and goes without moving, like a garden lamp taken
// for a bird, is announced once; one that appears elsewhere is new.
func TestTrackerIgnoresObjectsThatDoNotMove(t *testing.T) {
	var tr tracker
	start := time.Now()
	lamp := box(bird, 0.65, 720, 670, 40, 70)
	jiggled := box(bird, 0.62, 722, 668, 39, 74)
	elsewhere := box(bird, 0.8, 100, 100, 40, 70)

	if all := announced(runs(&tr, start, 0, 4, func(int) []detection { return []detection{lamp} })); len(all) != 1 {
		t.Fatalf("first sighting not announced: %v", all)
	}
	// Lost for longer than reacquireWithin, then back in the same place.
	if all := announced(runs(&tr, start, 40, 4, func(int) []detection { return []detection{jiggled} })); len(all) != 0 {
		t.Fatalf("reappearance in the same place announced: %v", all)
	}
	// Gone again, then a bird somewhere else, with the lamp still there.
	all := announced(runs(&tr, start, 80, 4, func(int) []detection { return []detection{lamp, elsewhere} }))
	if len(all) != 1 || all[0].x0 != 100 {
		t.Fatalf("announced %v; want the bird in a new place", all)
	}
	// After spotMemory without being seen, the place is forgotten.
	later := 81 + spotMemory.Seconds() + 60
	if all := announced(runs(&tr, start, later, 4, func(int) []detection { return []detection{lamp} })); len(all) != 1 {
		t.Fatalf("not announced after the place was forgotten: %v", all)
	}
}

func TestEventSummary(t *testing.T) {
	for _, tc := range []struct {
		objs []detection
		want string
	}{
		{[]detection{{class: person}}, "Person detected"},
		{[]detection{{class: car}, {class: car}}, "2 × car detected"},
		{[]detection{{class: person}, {class: dog}, {class: person}, {class: car}}, "2 × person, dog and car detected"},
	} {
		if got := eventSummary(tc.objs); got != tc.want {
			t.Errorf("eventSummary = %q; want %q", got, tc.want)
		}
	}
	if got := eventClasses([]detection{{class: person}, {class: 32}, {class: person}}); got != "person-sports-ball" {
		t.Errorf("eventClasses = %q", got)
	}
}
