package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// walkway is a zone in a 2560x1440 frame: a slanted path, wider at the
// bottom.
var walkway = zonePolys([]alertZone{{Name: "walkway", Points: [][2]float64{
	{0.30, 0.45}, {0.36, 0.45}, {0.50, 0.70}, {0.36, 0.70},
}}}, planGeom(2560, 1440, maxCaptureDim))

func TestZoneContains(t *testing.T) {
	z := walkway[0]
	for _, tc := range []struct {
		x, y float32
		in   bool
	}{
		{0.33 * 2560, 0.46 * 1440, true},
		{0.45 * 2560, 0.68 * 1440, true},
		{0.20 * 2560, 0.60 * 1440, false}, // left of the path
		{0.40 * 2560, 0.50 * 1440, false}, // right of its top
		{0.40 * 2560, 0.80 * 1440, false}, // below it
	} {
		if got := z.contains(tc.x, tc.y); got != tc.in {
			t.Errorf("contains(%v, %v) = %v; want %v", tc.x, tc.y, got, tc.in)
		}
	}
	if zones := zonePolys([]alertZone{{Points: [][2]float64{{0, 0}, {1, 1}}}}, planGeom(640, 360, maxCaptureDim)); len(zones) != 0 {
		t.Errorf("a two-point zone was kept: %v", zones)
	}
	if got := zoneLabel(append(walkway, zonePoly{}), 1); got != "zone 2" {
		t.Errorf("unnamed zone label = %q", got)
	}
}

// With a zone, a car passing on the road is announced without a
// notification; a person walking up the path from the road is announced
// quietly, then with a notification once in the zone.
func TestTrackerZones(t *testing.T) {
	tr := tracker{zones: walkway}
	start := time.Now()
	_, evs := runEvents(&tr, start, 0, 6, func(i int) []detection {
		return []detection{box(car, 0.9, 200+float32(i)*100, 300, 400, 150)}
	})
	if len(evs) != 1 || evs[0].notify {
		t.Fatalf("car on the road: %+v; want one quiet event", evs)
	}
	// From the road (feet at y=380) down the path to y=900, 40px a step.
	_, evs = runEvents(&tr, start, 20, 16, func(i int) []detection {
		y := 220 + float32(i)*40
		return []detection{box(person, 0.8, 0.31*2560+float32(i)*12, y, 60, 160)}
	})
	if len(evs) != 2 || evs[0].notify || !evs[1].notify || evs[1].zone != "walkway" {
		for _, ev := range evs {
			t.Logf("%+v", *ev)
		}
		t.Fatalf("got %d events; want a quiet one, then one in the walkway", len(evs))
	}
	// Someone appearing in the zone notifies straight away, once.
	_, evs = runEvents(&tr, start, 60, 8, func(int) []detection {
		return []detection{box(person, 0.8, 0.40*2560, 0.60*1440-160, 60, 160)}
	})
	if len(evs) != 1 || !evs[0].notify {
		t.Fatalf("person in the zone: %+v; want one notification", evs)
	}
}

// Without zones, every event notifies.
func TestTrackerNoZones(t *testing.T) {
	var tr tracker
	_, evs := runEvents(&tr, time.Now(), 0, 4, func(int) []detection { return []detection{box(car, 0.9, 200, 300, 400, 150)} })
	if len(evs) != 1 || !evs[0].notify || evs[0].zone != "" {
		t.Fatalf("got %+v; want one notification", evs)
	}
}

// Detection settings survive the camera being opened again, which
// rewrites its entry.
func TestCameraDetectionKept(t *testing.T) {
	keyring.MockInit()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config{camera: "porch", host: "10.0.0.2", port: 554, stream: "stream1"}
	if err := recordOpened(cfg); err != nil {
		t.Fatal(err)
	}
	want := cameraDetection{
		Region: &[4]float64{0, 0.1, 1, 0.6},
		Zones:  []alertZone{{Name: "walkway", Points: [][2]float64{{0, 0}, {1, 0}, {1, 1}}}},
	}
	if err := saveCameraDetection("Porch", want); err != nil {
		t.Fatal(err)
	}
	if err := recordOpened(cfg); err != nil {
		t.Fatal(err)
	}
	if got := cameraDetectionFor("porch"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v; want %+v", got, want)
	}
}
