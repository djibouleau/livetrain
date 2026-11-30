package main

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// TileProxy fetches basemap tiles on the browser's behalf.
//
// Two reasons it exists rather than pointing Leaflet straight at the tile host:
// the API key is attached here, server-side, so it never ships to the client in
// app.js; and tiles are cached in memory, so a handful of people panning around
// the same region hit the upstream once.
type TileProxy struct {
	host    string            // e.g. basemaps.cartocdn.com
	styles  map[string]string // theme name -> upstream style path
	key     string
	keyParm string
	// scheme/noSubdomain exist so tests can point the proxy at a local server;
	// production always uses the https + a-d.<host> defaults.
	scheme      string
	noSubdomain bool
	client      *http.Client
	cache       *tileCache
}

// errTileAuth marks the tile host refusing the key, as opposed to any other
// upstream failure: it needs a louder log line and a distinct response header.
var errTileAuth = errors.New("tile provider rejected the request")

// yPattern also carries the optional retina suffix Leaflet appends via {r}.
var yPattern = regexp.MustCompile(`^(\d{1,7})(@2x)?\.png$`)

func NewTileProxy(host, light, dark, key, keyParm string, cacheTiles int) *TileProxy {
	return &TileProxy{
		scheme: "https",
		// CARTO's documented tile URL has no {s} subdomain, and HTTP/2 makes
		// domain sharding pointless anyway.
		noSubdomain: true,
		host:        host,
		styles:      map[string]string{"light": light, "dark": dark},
		key:         key,
		keyParm:     keyParm,
		client:      &http.Client{Timeout: 15 * time.Second},
		cache:       newTileCache(cacheTiles),
	}
}

func (tp *TileProxy) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		style, ok := tp.styles[r.PathValue("theme")]
		if !ok {
			http.Error(w, "unknown theme", http.StatusNotFound)
			return
		}
		// Every coordinate is validated before it reaches the upstream URL:
		// this handler builds a request to a third party, so nothing
		// unvalidated from the path is allowed into it.
		z, errZ := strconv.Atoi(r.PathValue("z"))
		x, errX := strconv.Atoi(r.PathValue("x"))
		m := yPattern.FindStringSubmatch(r.PathValue("y"))
		if errZ != nil || errX != nil || m == nil || z < 0 || z > 20 {
			http.Error(w, "bad tile coordinates", http.StatusBadRequest)
			return
		}
		y, err := strconv.Atoi(m[1])
		limit := 1 << z
		if err != nil || x < 0 || x >= limit || y < 0 || y >= limit {
			http.Error(w, "tile out of range", http.StatusBadRequest)
			return
		}
		retina := m[2]

		key := fmt.Sprintf("%s/%d/%d/%d%s", style, z, x, y, retina)
		if tile, ok := tp.cache.get(key); ok {
			writeTile(w, tile, "HIT")
			return
		}

		tile, err := tp.fetch(r.Context(), style, z, x, y, retina)
		if err != nil {
			if errors.Is(err, errTileAuth) {
				// Worth shouting about: this is the failure mode where the map
				// silently goes grey and nothing else in the app looks wrong.
				log.Printf("TILE PROVIDER REJECTED THE KEY (%v) — check the key is valid and entitled for %s", err, tp.host)
				w.Header().Set("X-Tile-Error", "auth")
			} else {
				log.Printf("tile %s: %v", key, err)
			}
			http.Error(w, "upstream tile error", http.StatusBadGateway)
			return
		}
		tp.cache.put(key, tile)
		writeTile(w, tile, "MISS")
	}
}

type tile struct {
	body        []byte
	contentType string
	encoding    string // upstream Content-Encoding, relayed untouched
}

func (tp *TileProxy) fetch(ctx context.Context, style string, z, x, y int, retina string) (*tile, error) {
	// Spread across the tile host's subdomains the way Leaflet would have.
	host := tp.host
	if !tp.noSubdomain {
		host = string(rune('a'+(x+y)%4)) + "." + tp.host
	}
	scheme := tp.scheme
	if scheme == "" {
		scheme = "https"
	}
	u := url.URL{
		Scheme: scheme,
		Host:   host,
		Path:   fmt.Sprintf("/%s/%d/%d/%d%s.png", style, z, x, y, retina),
	}
	if tp.key != "" {
		u.RawQuery = url.Values{tp.keyParm: {tp.key}}.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := tp.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%w: upstream status %s", errTileAuth, resp.Status)
		}
		return nil, fmt.Errorf("upstream status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/png"
	}
	return &tile{body: body, contentType: ct}, nil
}

func writeTile(w http.ResponseWriter, t *tile, cacheStatus string) {
	w.Header().Set("Content-Type", t.contentType)
	// Basemap tiles are effectively immutable; let the browser keep them.
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("X-Tile-Cache", cacheStatus)
	w.Write(t.body)
}

// ---------- cache ----------

// tileCache is a bounded LRU. Tiles are ~10-25 KB, so the default capacity
// costs a few MB and covers a lot of panning.
type tileCache struct {
	mu    sync.Mutex
	cap   int
	items map[string]*list.Element
	order *list.List // front = most recently used
}

type cacheEntry struct {
	key  string
	tile *tile
}

func newTileCache(capacity int) *tileCache {
	if capacity < 1 {
		capacity = 1
	}
	return &tileCache{cap: capacity, items: make(map[string]*list.Element, capacity), order: list.New()}
}

func (c *tileCache) get(key string) (*tile, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*cacheEntry).tile, true
}

func (c *tileCache) put(key string, t *tile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*cacheEntry).tile = t
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&cacheEntry{key: key, tile: t})
	for c.order.Len() > c.cap {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*cacheEntry).key)
	}
}
