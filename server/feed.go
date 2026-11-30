package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// upstreamURL is VIA Rail's undocumented feed behind tsimobile.viarail.ca.
// It has no stability guarantee, so every field we read is decoded defensively
// and all parsing stays inside this file.
const upstreamURL = "https://tsimobile.viarail.ca/data/allData.json"

const userAgent = "livetrain/0.1 (+https://github.com/djibouleau/livetrain; hobby train map; polls once per interval, not per visitor)"

// ---------- upstream shapes ----------

type upTime struct {
	Estimated string `json:"estimated"`
	Scheduled string `json:"scheduled"`
}

type upStop struct {
	Station   string  `json:"station"`
	Code      string  `json:"code"`
	TZ        string  `json:"tz"`
	ETA       string  `json:"eta"`
	Diff      string  `json:"diff"`
	DiffMin   *int    `json:"diffMin"`
	Estimated string  `json:"estimated"`
	Scheduled string  `json:"scheduled"`
	Arrival   *upTime `json:"arrival"`
	Departure *upTime `json:"departure"`
}

type upText struct {
	En string `json:"en"`
	Fr string `json:"fr"`
}

type upAlert struct {
	Header      upText `json:"header"`
	Description upText `json:"description"`
}

type upTrain struct {
	Lat       *float64  `json:"lat"`
	Lng       *float64  `json:"lng"`
	Speed     *float64  `json:"speed"`
	Direction *float64  `json:"direction"`
	Poll      string    `json:"poll"`
	PollMin   *int      `json:"pollMin"`
	Departed  bool      `json:"departed"`
	Arrived   bool      `json:"arrived"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Instance  string    `json:"instance"`
	Alerts    []upAlert `json:"alerts"`
	Times     []upStop  `json:"times"`
}

// ---------- what we serve ----------

type Stop struct {
	Station  string `json:"station"`
	Code     string `json:"code"`
	TZ       string `json:"tz"`
	ETA      string `json:"eta,omitempty"`
	Arrived  bool   `json:"arrived"`
	DiffMin  *int   `json:"diffMin,omitempty"`
	SchedArr string `json:"schedArr,omitempty"`
	EstArr   string `json:"estArr,omitempty"`
	SchedDep string `json:"schedDep,omitempty"`
	EstDep   string `json:"estDep,omitempty"`
}

type Train struct {
	ID        string   `json:"id"`
	Number    string   `json:"number"`
	Instance  string   `json:"instance,omitempty"`
	From      string   `json:"from"`
	To        string   `json:"to"`
	Departed  bool     `json:"departed"`
	Arrived   bool     `json:"arrived"`
	Lat       *float64 `json:"lat,omitempty"`
	Lng       *float64 `json:"lng,omitempty"`
	Speed     *float64 `json:"speed,omitempty"`
	Direction *float64 `json:"direction,omitempty"`
	Poll      string   `json:"poll,omitempty"`
	PollMin   *int     `json:"pollMin,omitempty"`
	DelayMin  *int     `json:"delayMin,omitempty"`
	ShapeID   string   `json:"shapeId,omitempty"` // GTFS shape this train follows
	RouteName string   `json:"route,omitempty"`   // GTFS route long name
	NextStop  string   `json:"nextStop,omitempty"`
	NextETA   string   `json:"nextEta,omitempty"`
	DepartsAt string   `json:"departsAt,omitempty"`
	ArrivesAt string   `json:"arrivesAt,omitempty"`
	Alerts    []int    `json:"alerts,omitempty"`
	Stops     []Stop   `json:"stops"`
}

type Alert struct {
	Header      string `json:"header"`
	Description string `json:"description"`
}

type Snapshot struct {
	FetchedAt time.Time `json:"fetchedAt"`
	Stale     bool      `json:"stale"`
	Error     string    `json:"error,omitempty"`
	Tracked   int       `json:"tracked"`
	Total     int       `json:"total"`
	Alerts    []Alert   `json:"alerts"`
	Trains    []Train   `json:"trains"`
}

// ---------- transform ----------

// clean strips the HTML entities VIA leaves in station names and ETA strings,
// and drops the em-dash they use to mean "no estimate".
func clean(s string) string {
	s = html.UnescapeString(strings.TrimSpace(s))
	if s == "—" || s == "-" {
		return ""
	}
	return s
}

func transform(raw map[string]upTrain, idx *GTFSIndex) Snapshot {
	snap := Snapshot{Alerts: []Alert{}, Trains: []Train{}}

	// The same service advisory is repeated on most trains, so alerts are
	// deduplicated into a top-level table and referenced by index.
	alertIdx := map[Alert]int{}
	addAlert := func(a upAlert) int {
		key := Alert{Header: clean(a.Header.En), Description: clean(a.Description.En)}
		if i, ok := alertIdx[key]; ok {
			return i
		}
		i := len(snap.Alerts)
		alertIdx[key] = i
		snap.Alerts = append(snap.Alerts, key)
		return i
	}

	for id, ut := range raw {
		t := Train{
			ID:        id,
			Number:    trainNumber(id),
			Instance:  ut.Instance,
			From:      titleCase(ut.From),
			To:        titleCase(ut.To),
			Departed:  ut.Departed,
			Arrived:   ut.Arrived,
			Lat:       ut.Lat,
			Lng:       ut.Lng,
			Speed:     ut.Speed,
			Direction: ut.Direction,
			Poll:      ut.Poll,
			PollMin:   ut.PollMin,
			Stops:     make([]Stop, 0, len(ut.Times)),
		}

		for _, us := range ut.Times {
			s := Stop{
				Station: clean(us.Station),
				Code:    us.Code,
				TZ:      us.TZ,
				ETA:     clean(us.ETA),
				Arrived: strings.EqualFold(strings.TrimSpace(us.ETA), "ARR"),
				DiffMin: us.DiffMin,
			}
			if s.Arrived {
				s.ETA = ""
			}
			if us.Arrival != nil {
				s.SchedArr, s.EstArr = us.Arrival.Scheduled, us.Arrival.Estimated
			}
			if us.Departure != nil {
				s.SchedDep, s.EstDep = us.Departure.Scheduled, us.Departure.Estimated
			}
			// Endpoints carry only the flat scheduled/estimated pair.
			if s.SchedArr == "" && s.SchedDep == "" {
				s.SchedArr, s.EstArr = us.Scheduled, us.Estimated
			}
			t.Stops = append(t.Stops, s)
		}

		if n := len(t.Stops); n > 0 {
			t.DepartsAt = firstNonEmpty(t.Stops[0].SchedDep, t.Stops[0].SchedArr)
			t.ArrivesAt = firstNonEmpty(t.Stops[n-1].EstArr, t.Stops[n-1].SchedArr)
		}

		// Delay comes from the next stop the train has yet to reach; once the
		// run is over, from the last stop it called at.
		next := -1
		for i, s := range t.Stops {
			if !s.Arrived {
				next = i
				break
			}
		}
		if next >= 0 {
			t.NextStop = t.Stops[next].Station
			t.NextETA = t.Stops[next].ETA
			t.DelayMin = t.Stops[next].DiffMin
		} else {
			for i := len(t.Stops) - 1; i >= 0; i-- {
				if t.Stops[i].DiffMin != nil {
					t.DelayMin = t.Stops[i].DiffMin
					break
				}
			}
		}

		// Join to the schedule by train number: VIA's trip_short_name is the
		// train number, so this is an exact match rather than a guess.
		if idx != nil {
			t.ShapeID = idx.ShapeByTrain[t.Number]
			t.RouteName = idx.RouteByTrain[t.Number]
		}

		for _, a := range ut.Alerts {
			t.Alerts = append(t.Alerts, addAlert(a))
		}

		if t.Lat != nil && t.Lng != nil {
			snap.Tracked++
		}
		snap.Trains = append(snap.Trains, t)
	}

	// Map key order is random; sort so the sidebar does not reshuffle on refresh.
	sort.Slice(snap.Trains, func(i, j int) bool {
		a, b := snap.Trains[i], snap.Trains[j]
		if a.Number != b.Number {
			return numLess(a.Number, b.Number)
		}
		return a.ID < b.ID
	})
	snap.Total = len(snap.Trains)
	return snap
}

// trainNumber pulls "692" out of a key like "692 (09-17)".
func trainNumber(id string) string {
	if i := strings.IndexByte(id, ' '); i > 0 {
		return id[:i]
	}
	return id
}

func numLess(a, b string) bool {
	ai, aerr := atoi(a)
	bi, berr := atoi(b)
	if aerr == nil && berr == nil && ai != bi {
		return ai < bi
	}
	return a < b
}

func atoi(s string) (int, error) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, err
	}
	return n, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// titleCase turns VIA's shouted "TORONTO" into "Toronto".
func titleCase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s != strings.ToUpper(s) {
		return s
	}
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		r := []rune(w)
		r[0] = []rune(strings.ToUpper(string(r[0])))[0]
		words[i] = string(r)
	}
	return strings.Join(words, " ")
}

// ---------- poller ----------

type Poller struct {
	interval time.Duration
	client   *http.Client
	gtfs     *GTFS

	mu   sync.RWMutex
	snap *Snapshot
	body []byte // marshalled snapshot, served as-is
	gz   []byte // same bytes, pre-compressed once per poll instead of per request
	etag string
}

func NewPoller(interval time.Duration, gtfs *GTFS) *Poller {
	return &Poller{
		interval: interval,
		gtfs:     gtfs,
		client:   &http.Client{Timeout: 20 * time.Second},
	}
}

// Refresh forces a fetch outside the normal tick, used once the schedule
// finishes loading so trains pick up their shape without a 30s wait.
func (p *Poller) Refresh(ctx context.Context) error { return p.fetch(ctx) }

// Run fetches immediately, then on the interval, until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	if err := p.fetch(ctx); err != nil {
		log.Printf("initial fetch failed: %v", err)
	}
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := p.fetch(ctx); err != nil {
				log.Printf("fetch failed: %v", err)
				p.markStale(err)
			}
		}
	}
}

func (p *Poller) fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("upstream status %s", resp.Status)
	}

	var raw map[string]upTrain
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&raw); err != nil {
		return fmt.Errorf("decode upstream: %w", err)
	}

	var idx *GTFSIndex
	if p.gtfs != nil {
		idx = p.gtfs.Index()
	}
	snap := transform(raw, idx)
	snap.FetchedAt = time.Now().UTC()
	body, err := json.Marshal(snap)
	if err != nil {
		return err
	}

	gz := compress(body)

	p.mu.Lock()
	p.snap, p.body, p.gz = &snap, body, gz
	p.etag = fmt.Sprintf(`W/"%d-%d"`, snap.FetchedAt.UnixMilli(), len(body))
	p.mu.Unlock()

	log.Printf("fetched %d trains (%d with positions), %d KB json / %d KB gzipped",
		snap.Total, snap.Tracked, len(body)>>10, len(gz)>>10)
	return nil
}

// markStale flags the last good snapshot rather than dropping it: a few
// minutes of slightly old positions beats an empty map.
func (p *Poller) markStale(cause error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.snap == nil {
		return
	}
	s := *p.snap
	s.Stale = true
	s.Error = cause.Error()
	body, err := json.Marshal(s)
	if err != nil {
		return
	}
	p.snap, p.body, p.gz = &s, body, compress(body)
	p.etag = fmt.Sprintf(`W/"%d-stale-%d"`, s.FetchedAt.UnixMilli(), len(body))
}

// compress returns the gzipped payload, or nil if gzipping fails (the handler
// then falls back to the plain bytes).
func compress(body []byte) []byte {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil
	}
	if _, err := zw.Write(body); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
}

func (p *Poller) Current() (body, gz []byte, etag string, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.body == nil {
		return nil, nil, "", false
	}
	return p.body, p.gz, p.etag, true
}
