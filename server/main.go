// Livetrain serves a live map of Canadian passenger trains.
//
// It polls VIA Rail's public tsimobile feed once per interval regardless of how
// many people are watching, reshapes it into something smaller, and serves that
// plus the static frontend. Visitors never hit the upstream feed directly.
//
// Livetrain is an independent project and is not affiliated with, endorsed by,
// or connected to VIA Rail Canada Inc.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	// Cloud Run hands the port in the environment and expects us to use it.
	addr := flag.String("addr", defaultAddr(), "listen address (default from $PORT, else :8080)")
	interval := flag.Duration("interval", 30*time.Second, "how often to poll VIA (be polite; the feed itself updates every ~4 min)")
	webDir := flag.String("web", "", "serve the frontend from this directory (default: ./web, then <binary dir>/web)")
	tileHost := flag.String("tile-host", "basemaps.cartocdn.com", "basemap tile host")
	tileLight := flag.String("tile-light", "rastertiles/voyager", "upstream style path for the light theme")
	tileDark := flag.String("tile-dark", "rastertiles/dark_all", "upstream style path for the dark theme")
	tileKeyParam := flag.String("tile-key-param", "key", "query parameter used to pass the tile API key")
	tileKeyFlag := flag.String("tile-key", "", "tile API key (prefer the CARTO_API_KEY env var: flags are visible in ps)")
	tileCache := flag.Int("tile-cache", 1024, "number of tiles to hold in memory")
	railMode := flag.String("basemap-rail", "hide", "what the basemap does with railways: hide|highlight|default")
	gtfsFile := flag.String("gtfs-file", "", "read VIA's GTFS zip from this path instead of downloading it")
	styleHost := flag.String("style-host", "basemaps.cartocdn.com", "host serving the vector style documents")
	vectorHost := flag.String("vector-host", "tiles.basemaps.cartocdn.com", "host serving vector tiles, sprites and glyphs")
	vectorLight := flag.String("vector-light", "voyager", "CARTO GL style name for the light theme")
	vectorDark := flag.String("vector-dark", "dark-matter", "CARTO GL style name for the dark theme")
	canonicalHost := flag.String("canonical-host", "livetrain.ca", "the only hostname search engines should index; others get X-Robots-Tag: noindex (empty disables)")
	flag.Parse()

	if *interval < 10*time.Second {
		log.Fatal("-interval below 10s is impolite to VIA and pointless: positions only move every ~4 minutes")
	}

	// The key is read from the environment by preference; a process's flags are
	// readable by anyone who can run ps, its environment is not.
	tileKey := firstSet(os.Getenv("CARTO_API_KEY"), os.Getenv("LIVETRAIN_TILE_KEY"), *tileKeyFlag)
	if tileKey != "" {
		log.Printf("tile proxy: attaching %s=<%d-char key> to upstream requests", *tileKeyParam, len(tileKey))
	}
	// No warning when the key is absent: the vector basemap the frontend uses
	// needs no key. Only the legacy raster endpoint does, and CARTO signals that
	// by painting "API KEY REQUIRED" into the tile image rather than failing.

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The schedule gives us route geometry and station coordinates; the live
	// feed has neither. It loads in the background so the map comes up either way.
	gtfs := NewGTFS()
	poller := NewPoller(*interval, gtfs)
	go func() {
		if err := gtfs.Load(ctx, *gtfsFile); err != nil {
			log.Printf("gtfs: load failed, routes and stations unavailable: %v", err)
			return
		}
		// Re-poll straight away so trains pick up their shape id.
		if err := poller.Refresh(ctx); err != nil {
			log.Printf("gtfs: refresh after load failed: %v", err)
		}
	}()
	go poller.Run(ctx)

	static, err := staticFS(*webDir)
	if err != nil {
		log.Fatalf("frontend: %v", err)
	}

	tiles := NewTileProxy(*tileHost, *tileLight, *tileDark, tileKey, *tileKeyParam, *tileCache)
	vector := NewVectorProxy(*styleHost, *vectorHost, *vectorLight, *vectorDark, tileKey, *tileKeyParam, *railMode, *tileCache)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/trains", trainsHandler(poller))
	mux.HandleFunc("GET /api/stations.geojson", gtfs.StationsHandler())
	mux.HandleFunc("GET /api/shapes.geojson", gtfs.ShapesHandler())
	mux.HandleFunc("GET /api/network.geojson", gtfs.NetworkHandler())
	// Vector basemap: what the frontend uses.
	mux.HandleFunc("GET /map/style/{theme}", vector.StyleHandler())
	mux.HandleFunc("GET /map/tiles/{z}/{x}/{y}", vector.TileHandler())
	mux.HandleFunc("GET /map/sprite/{theme}/{file}", vector.SpriteHandler())
	mux.HandleFunc("GET /map/fonts/{fontstack}/{range}", vector.GlyphHandler())
	// Raster basemap: kept working for anyone who wants plain image tiles.
	mux.HandleFunc("GET /tiles/{theme}/{z}/{x}/{y}", tiles.Handler())
	// Served at both paths on purpose. Cloud Run's frontend swallows /healthz
	// before it reaches the container -- it answers that one path itself, with
	// its own 404 -- while every other path gets through. /health is what
	// works everywhere; /healthz stays for the systemd and nginx setup, where
	// it has always been the name.
	health := func(w http.ResponseWriter, r *http.Request) {
		if _, _, _, ok := poller.Current(); !ok {
			http.Error(w, "no data yet", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	}
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("GET /healthz", health)
	mux.Handle("GET /", http.FileServer(http.FS(static)))

	srv := &http.Server{
		Addr:              *addr,
		Handler:           logRequests(noindexOtherHosts(*canonicalHost, mux)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("livetrain listening on %s (polling every %s)", *addr, *interval)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutCtx)
}

func trainsHandler(p *Poller) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, gz, etag, ok := p.Current()
		if !ok {
			http.Error(w, `{"error":"no data yet"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		// Open on purpose: this is public data and the whole point of the proxy
		// is that VIA gets one request no matter who reuses it.
		w.Header().Set("Access-Control-Allow-Origin", "*")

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

// defaultAddr honours Cloud Run's $PORT contract: the platform picks the port
// and the container is expected to listen on it, on every interface.
func defaultAddr() string {
	if port := os.Getenv("PORT"); port != "" {
		return ":" + port
	}
	return ":8080"
}

// staticFS locates the frontend. The frontend lives outside this package (one
// level up, in web/), which go:embed cannot reach, so it is served from disk:
// the container image copies web/ in next to the binary.
//
// With -web unset we try the working directory first — which is what `go run
// ./server` from the repo root wants — and then the binary's own directory,
// which is what a copied-out binary wants.
func staticFS(dir string) (fs.FS, error) {
	candidates := []string{dir}
	if dir == "" {
		candidates = []string{"web"}
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), "web"))
		}
	}
	for _, c := range candidates {
		if st, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			log.Printf("serving frontend from %s", abs)
			return os.DirFS(c), nil
		}
	}
	return nil, fmt.Errorf("no frontend found (looked in %s); pass -web <dir>", strings.Join(candidates, ", "))
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

// firstSet returns the first non-empty value.
func firstSet(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// noindexOtherHosts keeps the site out of search results under every name but
// the real one. Cloud Run always serves the service on its own *.run.app URL
// as well as on the mapped domain, and that URL is public, so without this
// Google can index it as a separate site -- or pick it over livetrain.ca.
//
// rel=canonical in the HTML asks for the same thing, but it is only a hint and
// it covers the page alone. This header is a directive and it covers every
// response, so it is the one that actually settles it.
func noindexOtherHosts(canonical string, next http.Handler) http.Handler {
	if canonical == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !strings.EqualFold(host, canonical) {
			w.Header().Set("X-Robots-Tag", "noindex")
		}
		next.ServeHTTP(w, r)
	})
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		// The map polls trains constantly and pulls tiles by the hundred;
		// logging either drowns everything else.
		if r.URL.Path != "/api/trains" && !strings.HasPrefix(r.URL.Path, "/tiles/") &&
			!strings.HasPrefix(r.URL.Path, "/map/") {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}
