package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestProxy points a TileProxy at a local server instead of the real tile host.
func newTestProxy(t *testing.T, upstream http.HandlerFunc) (*TileProxy, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)

	tp := NewTileProxy(strings.TrimPrefix(srv.URL, "http://"), "light_all", "dark_all", "test-key", "api_key", 8)
	tp.scheme = "http"
	tp.noSubdomain = true
	return tp, srv
}

func get(t *testing.T, tp *TileProxy, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	// PathValue is populated by the mux in production, so route through one here.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tiles/{theme}/{z}/{x}/{y}", tp.Handler())
	mux.ServeHTTP(rec, req)
	return rec
}

func TestTileProxyAttachesKeyAndCaches(t *testing.T) {
	var hits int
	var gotQuery, gotPath string
	tp, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotQuery, gotPath = r.URL.Query().Get("api_key"), r.URL.Path
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("PNGDATA"))
	})

	rec := get(t, tp, "/tiles/light/5/9/11.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("first fetch: got %d, want 200", rec.Code)
	}
	if gotQuery != "test-key" {
		t.Errorf("upstream api_key = %q, want the key attached server-side", gotQuery)
	}
	if gotPath != "/light_all/5/9/11.png" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if got := rec.Header().Get("X-Tile-Cache"); got != "MISS" {
		t.Errorf("first fetch cache = %q, want MISS", got)
	}

	rec = get(t, tp, "/tiles/light/5/9/11.png")
	if got := rec.Header().Get("X-Tile-Cache"); got != "HIT" {
		t.Errorf("second fetch cache = %q, want HIT", got)
	}
	if hits != 1 {
		t.Errorf("upstream hit %d times, want 1: the cache should have served the repeat", hits)
	}
}

// The case that matters if CARTO starts enforcing keys: the map must not fail
// silently.
func TestTileProxyReportsAuthFailure(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		tp, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", status)
		})
		rec := get(t, tp, "/tiles/light/5/9/11.png")
		if rec.Code != http.StatusBadGateway {
			t.Errorf("upstream %d: got %d, want 502", status, rec.Code)
		}
		if got := rec.Header().Get("X-Tile-Error"); got != "auth" {
			t.Errorf("upstream %d: X-Tile-Error = %q, want auth", status, got)
		}
	}
}

func TestTileProxyOtherUpstreamErrorIsNotAuth(t *testing.T) {
	tp, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	})
	rec := get(t, tp, "/tiles/light/5/9/11.png")
	if rec.Code != http.StatusBadGateway {
		t.Errorf("got %d, want 502", rec.Code)
	}
	if got := rec.Header().Get("X-Tile-Error"); got != "" {
		t.Errorf("X-Tile-Error = %q, want empty for a non-auth failure", got)
	}
}

// Coordinates are interpolated into a request to a third party, so they are
// validated before any upstream call happens.
func TestTileProxyRejectsBadCoordinates(t *testing.T) {
	var upstreamCalled bool
	tp, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.Write([]byte("PNGDATA"))
	})

	cases := []struct {
		path string
		want int
	}{
		{"/tiles/bogus/5/9/11.png", http.StatusNotFound},       // unknown theme
		{"/tiles/light/5/99999/11.png", http.StatusBadRequest}, // x beyond 2^z
		{"/tiles/light/5/9/99999.png", http.StatusBadRequest},  // y beyond 2^z
		{"/tiles/light/33/1/1.png", http.StatusBadRequest},     // zoom out of range
		{"/tiles/light/5/9/evil.png", http.StatusBadRequest},   // non-numeric y
		{"/tiles/light/5/-1/1.png", http.StatusBadRequest},     // negative x
	}
	for _, c := range cases {
		if rec := get(t, tp, c.path); rec.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.path, rec.Code, c.want)
		}
	}
	if upstreamCalled {
		t.Error("a rejected coordinate still reached the upstream tile host")
	}
}

func TestTileProxyRetinaSuffix(t *testing.T) {
	var gotPath string
	tp, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write([]byte("PNGDATA"))
	})
	if rec := get(t, tp, "/tiles/dark/6/18/22@2x.png"); rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", rec.Code)
	}
	if gotPath != "/dark_all/6/18/22@2x.png" {
		t.Errorf("upstream path = %q, want the retina suffix and dark style preserved", gotPath)
	}
}
