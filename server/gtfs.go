package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync/atomic"
	"time"
)

// VIA publishes a static GTFS schedule under the Open Government Licence.
// It is the only place the actual route geometry and station coordinates exist:
// the live tsimobile feed gives station names and codes but no positions.
const gtfsURL = "https://www.viarail.ca/sites/all/files/gtfs/viarail.zip"

// simplifyMeters is the Douglas-Peucker tolerance. The shapes carry 86k points
// at sub-metre precision, far more than any screen can show; 25 m keeps every
// visible curve while cutting the payload several-fold.
const simplifyMeters = 25.0

type latLon struct{ Lat, Lon float64 }

// GTFSIndex is an immutable snapshot, swapped in atomically once parsed.
type GTFSIndex struct {
	ShapeByTrain map[string]string // trip_short_name (train number) -> shape_id
	RouteByTrain map[string]string // train number -> human route name
	StationCount int
	ShapeCount   int
	Points       int
	NetworkLines int
	NetworkPts   int
	LoadedAt     time.Time

	stations []byte // stations.geojson
	shapes   []byte // shapes.geojson
	network  []byte // network.geojson: the shapes, deduplicated
	stationsGz,
	shapesGz,
	networkGz []byte
}

type GTFS struct {
	client *http.Client
	index  atomic.Pointer[GTFSIndex]
}

func NewGTFS() *GTFS {
	return &GTFS{client: &http.Client{Timeout: 90 * time.Second}}
}

func (g *GTFS) Index() *GTFSIndex { return g.index.Load() }

// Load fetches and parses the feed. A local path may be given instead, which
// keeps development (and a VIA outage) off the network.
func (g *GTFS) Load(ctx context.Context, localPath string) error {
	var raw []byte
	var err error
	if localPath != "" {
		raw, err = os.ReadFile(localPath)
	} else {
		raw, err = g.download(ctx)
	}
	if err != nil {
		return err
	}

	idx, err := parseGTFS(raw)
	if err != nil {
		return err
	}
	g.index.Store(idx)
	log.Printf("gtfs: %d stations, %d shapes, %d points after simplification; network deduplicated to %d lines, %d points (%d KB stations / %d KB routes / %d KB network gzipped)",
		idx.StationCount, idx.ShapeCount, idx.Points, idx.NetworkLines, idx.NetworkPts,
		len(idx.stationsGz)>>10, len(idx.shapesGz)>>10, len(idx.networkGz)>>10)
	return nil
}

func (g *GTFS) download(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gtfsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream status %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// ---------- parsing ----------

func parseGTFS(raw []byte) (*GTFSIndex, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}

	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	for _, needed := range []string{"stops.txt", "trips.txt", "shapes.txt", "routes.txt"} {
		if files[needed] == nil {
			return nil, fmt.Errorf("feed is missing %s", needed)
		}
	}

	stations, stationCount, err := parseStops(files["stops.txt"])
	if err != nil {
		return nil, err
	}
	routeNames, err := parseRoutes(files["routes.txt"])
	if err != nil {
		return nil, err
	}
	shapeByTrain, routeByTrain, shapeRoute, err := parseTrips(files["trips.txt"], routeNames)
	if err != nil {
		return nil, err
	}
	shapes, shapeCount, points, lines, err := parseShapes(files["shapes.txt"], shapeRoute)
	if err != nil {
		return nil, err
	}
	network, netLines, netPts, err := buildNetwork(lines)
	if err != nil {
		return nil, err
	}

	idx := &GTFSIndex{
		ShapeByTrain: shapeByTrain,
		RouteByTrain: routeByTrain,
		StationCount: stationCount,
		ShapeCount:   shapeCount,
		Points:       points,
		NetworkLines: netLines,
		NetworkPts:   netPts,
		LoadedAt:     time.Now().UTC(),
		stations:     stations,
		shapes:       shapes,
		network:      network,
	}
	idx.stationsGz, idx.shapesGz = compress(stations), compress(shapes)
	idx.networkGz = compress(network)
	return idx, nil
}

// readCSV returns the rows of a GTFS file as maps keyed by column name.
func readCSV(f *zip.File) ([]map[string]string, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	r := csv.NewReader(rc)
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name, err)
	}
	// GTFS files routinely carry a UTF-8 BOM on the first column name.
	if len(header) > 0 {
		header[0] = trimBOM(header[0])
	}

	var rows []map[string]string
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		}
		row := make(map[string]string, len(header))
		for i, h := range header {
			if i < len(rec) {
				row[h] = rec[i]
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func trimBOM(s string) string {
	return string(bytes.TrimPrefix([]byte(s), []byte{0xEF, 0xBB, 0xBF}))
}

type feature struct {
	Type       string         `json:"type"`
	ID         any            `json:"id,omitempty"`
	Geometry   geometry       `json:"geometry"`
	Properties map[string]any `json:"properties"`
}

type geometry struct {
	Type        string `json:"type"`
	Coordinates any    `json:"coordinates"`
}

type featureCollection struct {
	Type     string    `json:"type"`
	Features []feature `json:"features"`
}

// parseStops turns stops.txt into point features keyed by the same 4-letter
// code the live feed uses (TRTO, WSHG), which is what makes the join exact.
func parseStops(f *zip.File) ([]byte, int, error) {
	rows, err := readCSV(f)
	if err != nil {
		return nil, 0, err
	}
	fc := featureCollection{Type: "FeatureCollection", Features: []feature{}}
	for _, r := range rows {
		lat, err1 := strconv.ParseFloat(r["stop_lat"], 64)
		lon, err2 := strconv.ParseFloat(r["stop_lon"], 64)
		if err1 != nil || err2 != nil || r["stop_code"] == "" {
			continue
		}
		fc.Features = append(fc.Features, feature{
			Type:     "Feature",
			ID:       r["stop_code"],
			Geometry: geometry{Type: "Point", Coordinates: []float64{round6(lon), round6(lat)}},
			Properties: map[string]any{
				"code": r["stop_code"],
				"name": r["stop_name"],
			},
		})
	}
	sort.Slice(fc.Features, func(i, j int) bool {
		return fc.Features[i].Properties["code"].(string) < fc.Features[j].Properties["code"].(string)
	})
	body, err := json.Marshal(fc)
	return body, len(fc.Features), err
}

func parseRoutes(f *zip.File) (map[string]string, error) {
	rows, err := readCSV(f)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, r := range rows {
		names[r["route_id"]] = r["route_long_name"]
	}
	return names, nil
}

func parseTrips(f *zip.File, routeNames map[string]string) (shapeByTrain, routeByTrain, shapeRoute map[string]string, err error) {
	rows, err := readCSV(f)
	if err != nil {
		return nil, nil, nil, err
	}
	shapeByTrain, routeByTrain, shapeRoute = map[string]string{}, map[string]string{}, map[string]string{}
	for _, r := range rows {
		num, shape := r["trip_short_name"], r["shape_id"]
		if num == "" || shape == "" {
			continue
		}
		shapeByTrain[num] = shape
		routeByTrain[num] = routeNames[r["route_id"]]
		shapeRoute[shape] = routeNames[r["route_id"]]
	}
	return shapeByTrain, routeByTrain, shapeRoute, nil
}

func parseShapes(f *zip.File, shapeRoute map[string]string) ([]byte, int, int, [][]latLon, error) {
	rows, err := readCSV(f)
	if err != nil {
		return nil, 0, 0, nil, err
	}

	type pt struct {
		seq int
		latLon
	}
	byShape := map[string][]pt{}
	for _, r := range rows {
		lat, err1 := strconv.ParseFloat(r["shape_pt_lat"], 64)
		lon, err2 := strconv.ParseFloat(r["shape_pt_lon"], 64)
		seq, err3 := strconv.Atoi(r["shape_pt_sequence"])
		id := r["shape_id"]
		if err1 != nil || err2 != nil || err3 != nil || id == "" {
			continue
		}
		byShape[id] = append(byShape[id], pt{seq: seq, latLon: latLon{Lat: lat, Lon: lon}})
	}

	ids := make([]string, 0, len(byShape))
	for id := range byShape {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	fc := featureCollection{Type: "FeatureCollection", Features: []feature{}}
	total := 0
	simplified := make([][]latLon, 0, len(ids))
	for _, id := range ids {
		pts := byShape[id]
		// shape_pt_sequence is authoritative; file order is not guaranteed.
		sort.Slice(pts, func(i, j int) bool { return pts[i].seq < pts[j].seq })

		line := make([]latLon, len(pts))
		for i, p := range pts {
			line[i] = p.latLon
		}
		line = simplify(line, simplifyMeters)
		if len(line) < 2 {
			continue
		}
		total += len(line)
		simplified = append(simplified, line)

		coords := make([][]float64, len(line))
		for i, p := range line {
			coords[i] = []float64{round6(p.Lon), round6(p.Lat)}
		}
		fc.Features = append(fc.Features, feature{
			Type:     "Feature",
			ID:       id,
			Geometry: geometry{Type: "LineString", Coordinates: coords},
			Properties: map[string]any{
				"id":    id,
				"route": shapeRoute[id],
			},
		})
	}
	body, err := json.Marshal(fc)
	return body, len(fc.Features), total, simplified, err
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// ---------- network ----------

// node is a shape vertex at output precision, used as a map key. Coordinates
// are quantised exactly as they are served, so two shapes that agree on paper
// agree here too.
type node struct{ Lat, Lon float64 }

func toNode(p latLon) node { return node{round6(p.Lat), round6(p.Lon)} }

// segKey identifies a piece of track regardless of which way a shape runs over
// it, so the two directions of a route collapse onto each other.
func segKey(a, b node) [2]node {
	if b.Lat < a.Lat || (b.Lat == a.Lat && b.Lon < a.Lon) {
		a, b = b, a
	}
	return [2]node{a, b}
}

// buildNetwork collapses the shapes into the track itself, drawn once.
//
// VIA publishes one shape per trip variant, so the shapes as published stack
// copies of the same rail: 83 shapes covering 18 corridors, with Toronto–Ottawa
// repeated 35 times and 96% of all drawn track drawn more than once. Under a
// solid line that is merely wasteful. Under a dashed one it is fatal — each copy
// carries its own dash phase, and enough copies fill in each other's gaps until
// the line reads as solid.
//
// Deduplicating by shape is not enough: distinct corridors share trunk mileage,
// which leaves a third of the network still doubled. So this works at the
// segment level, which is exact — shapes that share track share vertices, so no
// tolerance is involved and two genuinely separate lines can never be fused.
//
// The surviving segments are stitched back into the longest possible runs. That
// matters for appearance, not size: a dash pattern restarts at every feature,
// so emitting each segment on its own would put a seam every few hundred metres.
func buildNetwork(lines [][]latLon) ([]byte, int, int, error) {
	// Insertion order is kept throughout so the output is byte-identical from
	// one parse of the same feed to the next.
	var segs [][2]node
	seen := map[[2]node]bool{}
	adj := map[node][]node{}
	var nodes []node

	addNode := func(n node) {
		if _, ok := adj[n]; !ok {
			adj[n] = nil
			nodes = append(nodes, n)
		}
	}

	for _, line := range lines {
		for i := 1; i < len(line); i++ {
			a, b := toNode(line[i-1]), toNode(line[i])
			if a == b {
				continue // simplification can round two points together
			}
			k := segKey(a, b)
			if seen[k] {
				continue
			}
			seen[k] = true
			segs = append(segs, k)
			addNode(a)
			addNode(b)
			adj[a] = append(adj[a], b)
			adj[b] = append(adj[b], a)
		}
	}

	// walk follows the track from start towards next for as long as the way
	// ahead is unambiguous: it stops at a dead end, at a junction, and at any
	// segment already drawn.
	used := map[[2]node]bool{}
	walk := func(start, next node) []node {
		path := []node{start}
		cur := start
		for {
			k := segKey(cur, next)
			if used[k] {
				return path
			}
			used[k] = true
			path = append(path, next)
			if len(adj[next]) != 2 {
				return path // junction or dead end: stop rather than guess
			}
			var fwd node
			found := false
			for _, cand := range adj[next] {
				if cand != cur && !used[segKey(next, cand)] {
					fwd, found = cand, true
					break
				}
			}
			if !found {
				return path
			}
			cur, next = next, fwd
		}
	}

	var paths [][]node
	// Dead ends and junctions first: starting there produces the long runs.
	for _, n := range nodes {
		if len(adj[n]) == 2 {
			continue
		}
		for _, m := range adj[n] {
			if !used[segKey(n, m)] {
				paths = append(paths, walk(n, m))
			}
		}
	}
	// Whatever is left is a closed loop, with no natural place to start.
	for _, k := range segs {
		if !used[k] {
			paths = append(paths, walk(k[0], k[1]))
		}
	}

	fc := featureCollection{Type: "FeatureCollection", Features: []feature{}}
	total := 0
	for _, path := range paths {
		if len(path) < 2 {
			continue
		}
		total += len(path)
		coords := make([][]float64, len(path))
		for i, n := range path {
			coords[i] = []float64{n.Lon, n.Lat}
		}
		fc.Features = append(fc.Features, feature{
			Type:       "Feature",
			Geometry:   geometry{Type: "LineString", Coordinates: coords},
			Properties: map[string]any{},
		})
	}
	body, err := json.Marshal(fc)
	return body, len(fc.Features), total, err
}

// ---------- geometry ----------

// simplify is Douglas-Peucker with the tolerance expressed in metres.
func simplify(pts []latLon, toleranceM float64) []latLon {
	if len(pts) < 3 {
		return pts
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true
	simplifySegment(pts, 0, len(pts)-1, toleranceM, keep)

	out := pts[:0:0]
	for i, k := range keep {
		if k {
			out = append(out, pts[i])
		}
	}
	return out
}

func simplifySegment(pts []latLon, first, last int, tol float64, keep []bool) {
	if last <= first+1 {
		return
	}
	maxDist, idx := 0.0, first
	for i := first + 1; i < last; i++ {
		if d := perpendicularM(pts[i], pts[first], pts[last]); d > maxDist {
			maxDist, idx = d, i
		}
	}
	if maxDist <= tol {
		return
	}
	keep[idx] = true
	simplifySegment(pts, first, idx, tol, keep)
	simplifySegment(pts, idx, last, tol, keep)
}

// perpendicularM is the distance from p to the segment a-b, in metres, using an
// equirectangular projection. Over the few kilometres between shape points the
// error is far below the tolerance.
func perpendicularM(p, a, b latLon) float64 {
	const mPerDeg = 111320.0
	cosLat := math.Cos(p.Lat * math.Pi / 180)
	px, py := (p.Lon-a.Lon)*mPerDeg*cosLat, (p.Lat-a.Lat)*mPerDeg
	bx, by := (b.Lon-a.Lon)*mPerDeg*cosLat, (b.Lat-a.Lat)*mPerDeg

	lenSq := bx*bx + by*by
	if lenSq == 0 {
		return math.Hypot(px, py)
	}
	t := math.Max(0, math.Min(1, (px*bx+py*by)/lenSq))
	return math.Hypot(px-t*bx, py-t*by)
}

// ---------- handlers ----------

func (g *GTFS) StationsHandler() http.HandlerFunc {
	return g.geoJSONHandler(func(i *GTFSIndex) ([]byte, []byte) { return i.stations, i.stationsGz })
}

// ShapesHandler serves the shapes as published, one feature per shape, which is
// what the live overlay needs: it highlights the exact shape a train is on.
func (g *GTFS) ShapesHandler() http.HandlerFunc {
	return g.geoJSONHandler(func(i *GTFSIndex) ([]byte, []byte) { return i.shapes, i.shapesGz })
}

// NetworkHandler serves the same track deduplicated, which is what the map
// draws underneath: every metre of rail exactly once. See buildNetwork.
func (g *GTFS) NetworkHandler() http.HandlerFunc {
	return g.geoJSONHandler(func(i *GTFSIndex) ([]byte, []byte) { return i.network, i.networkGz })
}

func (g *GTFS) geoJSONHandler(pick func(*GTFSIndex) (body, gz []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		idx := g.Index()
		if idx == nil {
			http.Error(w, `{"error":"schedule not loaded yet"}`, http.StatusServiceUnavailable)
			return
		}
		body, gz := pick(idx)
		etag := fmt.Sprintf(`W/"%d-%d"`, idx.LoadedAt.UnixMilli(), len(body))

		w.Header().Set("Content-Type", "application/geo+json")
		// The schedule changes a few times a year, not per request.
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("ETag", etag)
		w.Header().Set("Vary", "Accept-Encoding")
		if match := r.Header.Get("If-None-Match"); match == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if gz != nil && acceptsGzip(r) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(gz)
			return
		}
		w.Write(body)
	}
}
