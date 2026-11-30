package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// VectorProxy serves a CARTO vector basemap through this server.
//
// Everything the browser needs — style, tiles, sprite, glyphs — comes from our
// own origin. That keeps any API key server-side, lets the tiles share the
// existing cache, and, most usefully here, means the rail styling is applied to
// the style document before it ever reaches the client.
type VectorProxy struct {
	styleHost string            // basemaps.cartocdn.com
	tileHost  string            // tiles.basemaps.cartocdn.com
	styles    map[string]string // theme -> CARTO style name
	key       string
	keyParm   string
	railMode  string
	client    *http.Client
	cache     *tileCache

	mu        sync.RWMutex
	upstream  map[string][]byte // theme -> raw upstream style.json
	fetchedAt map[string]time.Time
}

const styleTTL = time.Hour

func NewVectorProxy(styleHost, tileHost, light, dark, key, keyParm, railMode string, cacheItems int) *VectorProxy {
	return &VectorProxy{
		railMode:  railMode,
		styleHost: styleHost,
		tileHost:  tileHost,
		styles:    map[string]string{"light": light, "dark": dark},
		key:       key,
		keyParm:   keyParm,
		client:    &http.Client{Timeout: 20 * time.Second},
		cache:     newTileCache(cacheItems),
		upstream:  map[string][]byte{},
		fetchedAt: map[string]time.Time{},
	}
}

// ---------- style ----------

func (vp *VectorProxy) StyleHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		theme := r.PathValue("theme")
		if _, ok := vp.styles[theme]; !ok {
			http.Error(w, "unknown theme", http.StatusNotFound)
			return
		}
		raw, err := vp.styleJSON(r.Context(), theme)
		if err != nil {
			log.Printf("style %s: %v", theme, err)
			http.Error(w, "upstream style error", http.StatusBadGateway)
			return
		}

		var style map[string]any
		if err := json.Unmarshal(raw, &style); err != nil {
			http.Error(w, "unparseable upstream style", http.StatusBadGateway)
			return
		}

		base := baseURL(r)
		vp.rewriteSources(style, base, theme)
		styleRail(style, theme, vp.railMode)

		body, err := json.Marshal(style)
		if err != nil {
			http.Error(w, "style encode failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Write(body)
	}
}

// styleJSON returns the upstream style document, cached for styleTTL.
func (vp *VectorProxy) styleJSON(ctx context.Context, theme string) ([]byte, error) {
	vp.mu.RLock()
	raw, ok := vp.upstream[theme]
	fresh := ok && time.Since(vp.fetchedAt[theme]) < styleTTL
	vp.mu.RUnlock()
	if fresh {
		return raw, nil
	}

	u := fmt.Sprintf("https://%s/gl/%s-gl-style/style.json", vp.styleHost, vp.styles[theme])
	body, _, err := vp.get(ctx, u, false)
	if err != nil {
		if ok {
			return raw, nil // serve the stale copy rather than breaking the map
		}
		return nil, err
	}

	vp.mu.Lock()
	vp.upstream[theme], vp.fetchedAt[theme] = body, time.Now()
	vp.mu.Unlock()
	return body, nil
}

// rewriteSources points every sub-resource in the style back at this server.
func (vp *VectorProxy) rewriteSources(style map[string]any, base, theme string) {
	if sources, ok := style["sources"].(map[string]any); ok {
		for name, src := range sources {
			s, ok := src.(map[string]any)
			if !ok {
				continue
			}
			// Replace the TileJSON indirection with our own tile endpoint, so
			// the browser never learns the upstream URL (or the key on it).
			delete(s, "url")
			s["tiles"] = []string{base + "/map/tiles/{z}/{x}/{y}.mvt"}
			s["minzoom"] = 0
			s["maxzoom"] = 14
			s["attribution"] = vectorAttribution
			sources[name] = s
		}
	}
	style["sprite"] = base + "/map/sprite/" + theme + "/sprite"
	style["glyphs"] = base + "/map/fonts/{fontstack}/{range}.pbf"
}

const vectorAttribution = `&copy; <a href="https://www.openstreetmap.org/copyright">OpenStreetMap</a> contributors, ` +
	`&copy; <a href="https://carto.com/attributions">CARTO</a> &middot; data: VIA Rail`

// ---------- rail styling ----------

// railPaint is the whole point of moving to vector tiles: CARTO draws railways
// in near-white (#dddddd) and only from zoom 13, which on a train map is
// backwards. Here they become the strongest line on the map, from zoom 5.
type railPaint struct {
	rail, dash, tunnel string
}

var railColors = map[string]railPaint{
	"light": {rail: "#39465a", dash: "#e8edf4", tunnel: "#7c8798"},
	"dark":  {rail: "#9fb2cc", dash: "#141b24", tunnel: "#68788f"},
}

// railWidth keeps track visible when zoomed out without turning into a smear.
var railWidth = map[string]any{
	"base": 1.25,
	"stops": []any{
		[]any{5, 0.7}, []any{8, 1.1}, []any{11, 1.6},
		[]any{13, 2.2}, []any{16, 3.6}, []any{21, 7.0},
	},
}

const railMinZoom = 5

// railLayerIDs are the basemap's own railway layers, covering every railway in
// the country rather than VIA's services specifically.
var railLayerIDs = map[string]bool{
	"rail": true, "rail_dash": true, "tunnel_rail": true, "tunnel_rail_dash": true,
}

// styleRail decides what the basemap does with railways:
//
//	hide      - leave the track to VIA's own route geometry (default)
//	highlight - repaint every railway dark and show it from zoom 5
//	default   - CARTO's near-white rail from zoom 13, untouched
func styleRail(style map[string]any, theme, mode string) {
	if mode == "default" {
		return
	}
	layers, ok := style["layers"].([]any)
	if !ok {
		return
	}
	if mode == "hide" {
		for _, l := range layers {
			layer, ok := l.(map[string]any)
			if !ok || !railLayerIDs[layer["id"].(string)] {
				continue
			}
			layout, _ := layer["layout"].(map[string]any)
			if layout == nil {
				layout = map[string]any{}
				layer["layout"] = layout
			}
			layout["visibility"] = "none"
		}
		return
	}

	colors, ok := railColors[theme]
	if !ok {
		return
	}
	for _, l := range layers {
		layer, ok := l.(map[string]any)
		if !ok {
			continue
		}
		paint, _ := layer["paint"].(map[string]any)
		if paint == nil {
			continue
		}
		switch layer["id"] {
		case "rail":
			layer["minzoom"] = railMinZoom
			paint["line-color"] = colors.rail
			paint["line-width"] = railWidth
		case "tunnel_rail":
			layer["minzoom"] = railMinZoom
			paint["line-color"] = colors.tunnel
			paint["line-width"] = railWidth
		case "rail_dash", "tunnel_rail_dash":
			// The dashes sit on top of the line to make the sleeper hatching;
			// they only need to contrast with the new rail colour.
			paint["line-color"] = colors.dash
		}
	}
}

// ---------- tiles, sprite, glyphs ----------

var (
	mvtY       = regexp.MustCompile(`^(\d{1,7})\.mvt$`)
	spriteFile = regexp.MustCompile(`^sprite(@2x)?\.(json|png)$`)
	glyphRange = regexp.MustCompile(`^\d{1,6}-\d{1,6}\.pbf$`)
	fontStack  = regexp.MustCompile(`^[A-Za-z0-9 ,_-]{1,120}$`)
)

func (vp *VectorProxy) TileHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		z, errZ := strconv.Atoi(r.PathValue("z"))
		x, errX := strconv.Atoi(r.PathValue("x"))
		m := mvtY.FindStringSubmatch(r.PathValue("y"))
		if errZ != nil || errX != nil || m == nil || z < 0 || z > 22 {
			http.Error(w, "bad tile coordinates", http.StatusBadRequest)
			return
		}
		y, err := strconv.Atoi(m[1])
		limit := 1 << z
		if err != nil || x < 0 || x >= limit || y < 0 || y >= limit {
			http.Error(w, "tile out of range", http.StatusBadRequest)
			return
		}

		sub := string(rune('a' + (x+y)%4))
		upstream := fmt.Sprintf("https://tiles-%s.%s/vectortiles/carto.streets/v1/%d/%d/%d.mvt",
			sub, strings.TrimPrefix(vp.tileHost, "tiles."), z, x, y)
		vp.serveCached(w, r, fmt.Sprintf("mvt/%d/%d/%d", z, x, y), upstream, "application/x-protobuf")
	}
}

func (vp *VectorProxy) SpriteHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		theme := r.PathValue("theme")
		name, ok := vp.styles[theme]
		if !ok || !spriteFile.MatchString(r.PathValue("file")) {
			http.Error(w, "bad sprite request", http.StatusNotFound)
			return
		}
		file := r.PathValue("file")
		suffix := strings.TrimPrefix(file, "sprite")
		upstream := fmt.Sprintf("https://%s/gl/%s-gl-style/sprite%s", vp.tileHost, name, suffix)
		ct := "image/png"
		if strings.HasSuffix(file, ".json") {
			ct = "application/json"
		}
		vp.serveCached(w, r, "sprite/"+theme+"/"+file, upstream, ct)
	}
}

func (vp *VectorProxy) GlyphHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		stack, rng := r.PathValue("fontstack"), r.PathValue("range")
		if !fontStack.MatchString(stack) || !glyphRange.MatchString(rng) {
			http.Error(w, "bad glyph request", http.StatusBadRequest)
			return
		}
		upstream := fmt.Sprintf("https://%s/fonts/%s/%s", vp.tileHost, url.PathEscape(stack), rng)
		vp.serveCached(w, r, "glyph/"+stack+"/"+rng, upstream, "application/x-protobuf")
	}
}

// serveCached is the shared path for every binary sub-resource: cache lookup,
// upstream fetch with the key attached, gzip passed straight through.
func (vp *VectorProxy) serveCached(w http.ResponseWriter, r *http.Request, cacheKey, upstream, contentType string) {
	if t, ok := vp.cache.get(cacheKey); ok {
		writeAsset(w, t, "HIT")
		return
	}
	body, enc, err := vp.get(r.Context(), upstream, true)
	if err != nil {
		log.Printf("vector asset %s: %v", cacheKey, err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	t := &tile{body: body, contentType: contentType, encoding: enc}
	vp.cache.put(cacheKey, t)
	writeAsset(w, t, "MISS")
}

func writeAsset(w http.ResponseWriter, t *tile, status string) {
	w.Header().Set("Content-Type", t.contentType)
	if t.encoding != "" {
		w.Header().Set("Content-Encoding", t.encoding)
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("X-Tile-Cache", status)
	w.Write(t.body)
}

// get fetches an upstream URL with the API key attached when one is configured.
// With passGzip set, the compressed bytes are returned untouched along with
// their encoding, so tiles are never decompressed and recompressed in transit.
func (vp *VectorProxy) get(ctx context.Context, raw string, passGzip bool) (body []byte, encoding string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	if vp.key != "" {
		q := u.Query()
		q.Set(vp.keyParm, vp.key)
		u.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", userAgent)
	if passGzip {
		// Setting this by hand stops net/http transparently decompressing,
		// so the gzipped bytes can be relayed as-is.
		req.Header.Set("Accept-Encoding", "gzip")
	}

	resp, err := vp.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, "", fmt.Errorf("%w: upstream status %s", errTileAuth, resp.Status)
		}
		return nil, "", fmt.Errorf("upstream status %s", resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	return body, resp.Header.Get("Content-Encoding"), nil
}

// baseURL reconstructs this server's public origin so the rewritten style
// points back at us. Only ever echoed to the client that sent it.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	}
	return scheme + "://" + r.Host
}
