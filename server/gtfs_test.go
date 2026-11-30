package main

import (
	"encoding/json"
	"testing"
)

// decodeNetwork returns the line strings buildNetwork produced.
func decodeNetwork(t *testing.T, body []byte) [][][]float64 {
	t.Helper()
	var fc struct {
		Features []struct {
			Geometry struct {
				Coordinates [][]float64 `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(body, &fc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out := make([][][]float64, 0, len(fc.Features))
	for _, f := range fc.Features {
		out = append(out, f.Geometry.Coordinates)
	}
	return out
}

// countSegments reports how many times each piece of track was drawn.
func countSegments(lines [][][]float64) map[[4]float64]int {
	seg := map[[4]float64]int{}
	for _, l := range lines {
		for i := 1; i < len(l); i++ {
			a, b := l[i-1], l[i]
			k := [4]float64{a[0], a[1], b[0], b[1]}
			if b[0] < a[0] || (b[0] == a[0] && b[1] < a[1]) {
				k = [4]float64{b[0], b[1], a[0], a[1]}
			}
			seg[k]++
		}
	}
	return seg
}

func pt(lon, lat float64) latLon { return latLon{Lat: lat, Lon: lon} }

// Three shapes over one corridor is VIA's actual pattern, and the whole reason
// buildNetwork exists: the track has to come out drawn exactly once.
func TestBuildNetworkDrawsSharedTrackOnce(t *testing.T) {
	corridor := []latLon{pt(-79, 43), pt(-78, 43.5), pt(-77, 44), pt(-76, 44.5)}
	lines := [][]latLon{
		corridor,
		corridor,
		{pt(-76, 44.5), pt(-77, 44), pt(-78, 43.5), pt(-79, 43)}, // same rail, reversed
	}

	body, count, points, err := buildNetwork(lines)
	if err != nil {
		t.Fatalf("buildNetwork: %v", err)
	}
	if count != 1 {
		t.Fatalf("want the corridor stitched into 1 line, got %d", count)
	}
	if points != 4 {
		t.Fatalf("want 4 points, got %d", points)
	}
	for k, n := range countSegments(decodeNetwork(t, body)) {
		if n != 1 {
			t.Errorf("segment %v drawn %d times, want once", k, n)
		}
	}
}

// A branch must survive deduplication, and must not be silently welded onto the
// trunk as if it were one continuous line.
func TestBuildNetworkKeepsBranchesAndSplitsAtJunctions(t *testing.T) {
	trunk := []latLon{pt(-79, 43), pt(-78, 43), pt(-77, 43)}
	branch := []latLon{pt(-78, 43), pt(-78, 44)} // leaves the trunk at its middle
	body, count, points, err := buildNetwork([][]latLon{trunk, branch})
	if err != nil {
		t.Fatalf("buildNetwork: %v", err)
	}
	// Trunk either side of the junction, plus the branch: three unambiguous runs.
	if count != 3 {
		t.Fatalf("want 3 lines around the junction, got %d", count)
	}
	if points != 6 {
		t.Fatalf("want 6 points (3 two-point runs), got %d", points)
	}
	seg := countSegments(decodeNetwork(t, body))
	if len(seg) != 3 {
		t.Fatalf("want 3 distinct segments, got %d", len(seg))
	}
	for k, n := range seg {
		if n != 1 {
			t.Errorf("segment %v drawn %d times, want once", k, n)
		}
	}
}

// A loop has no dead end to start from; it must still come out, exactly once.
func TestBuildNetworkHandlesClosedLoop(t *testing.T) {
	loop := []latLon{pt(-79, 43), pt(-78, 43), pt(-78, 44), pt(-79, 44), pt(-79, 43)}
	body, count, _, err := buildNetwork([][]latLon{loop, loop})
	if err != nil {
		t.Fatalf("buildNetwork: %v", err)
	}
	if count != 1 {
		t.Fatalf("want 1 line for the loop, got %d", count)
	}
	for k, n := range countSegments(decodeNetwork(t, body)) {
		if n != 1 {
			t.Errorf("segment %v drawn %d times, want once", k, n)
		}
	}
}

// Output feeds an ETag, so the same feed has to produce the same bytes.
func TestBuildNetworkIsDeterministic(t *testing.T) {
	lines := [][]latLon{
		{pt(-79, 43), pt(-78, 43), pt(-77, 43)},
		{pt(-78, 43), pt(-78, 44)},
		{pt(-77, 43), pt(-76, 43.5)},
	}
	first, _, _, err := buildNetwork(lines)
	if err != nil {
		t.Fatalf("buildNetwork: %v", err)
	}
	for i := 0; i < 5; i++ {
		again, _, _, err := buildNetwork(lines)
		if err != nil {
			t.Fatalf("buildNetwork: %v", err)
		}
		if string(again) != string(first) {
			t.Fatalf("run %d differs from the first", i+1)
		}
	}
}
