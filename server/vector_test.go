package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// A trimmed copy of the shape CARTO actually returns, including the two
// defaults this project exists to override: near-white rail from zoom 13.
const upstreamStyle = `{
  "version": 8,
  "sources": {"carto": {"type": "vector", "url": "https://tiles.basemaps.cartocdn.com/vector/carto.streets/v1/tiles.json"}},
  "sprite": "https://tiles.basemaps.cartocdn.com/gl/voyager-gl-style/sprite",
  "glyphs": "https://tiles.basemaps.cartocdn.com/fonts/{fontstack}/{range}.pbf",
  "layers": [
    {"id": "rail", "type": "line", "minzoom": 13, "paint": {"line-color": "#dddddd", "line-width": 1}},
    {"id": "rail_dash", "type": "line", "minzoom": 15, "paint": {"line-color": "#ffffff"}},
    {"id": "tunnel_rail", "type": "line", "minzoom": 13, "paint": {"line-color": "#dddddd"}},
    {"id": "motorway", "type": "line", "paint": {"line-color": "#ffcc88"}}
  ]
}`

func parseStyle(t *testing.T) map[string]any {
	t.Helper()
	var style map[string]any
	if err := json.Unmarshal([]byte(upstreamStyle), &style); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return style
}

func layerByID(t *testing.T, style map[string]any, id string) map[string]any {
	t.Helper()
	for _, l := range style["layers"].([]any) {
		layer := l.(map[string]any)
		if layer["id"] == id {
			return layer
		}
	}
	t.Fatalf("layer %q not found", id)
	return nil
}

func TestStyleRailIsDarkenedAndVisibleWhenZoomedOut(t *testing.T) {
	style := parseStyle(t)
	styleRail(style, "light", "highlight")

	rail := layerByID(t, style, "rail")
	paint := rail["paint"].(map[string]any)
	if got := paint["line-color"]; got != railColors["light"].rail {
		t.Errorf("rail line-color = %v, want %v", got, railColors["light"].rail)
	}
	// The whole point: CARTO hides rail below z13, which is useless on a map
	// whose default view is the entire country.
	if got := rail["minzoom"]; got != railMinZoom {
		t.Errorf("rail minzoom = %v, want %d", got, railMinZoom)
	}
	if _, ok := paint["line-width"].(map[string]any); !ok {
		t.Errorf("rail line-width = %v, want a zoom-stop expression", paint["line-width"])
	}
	if got := layerByID(t, style, "rail_dash")["paint"].(map[string]any)["line-color"]; got != railColors["light"].dash {
		t.Errorf("rail_dash line-color = %v, want %v", got, railColors["light"].dash)
	}
}

func TestStyleRailLeavesOtherLayersAlone(t *testing.T) {
	style := parseStyle(t)
	styleRail(style, "dark", "highlight")
	if got := layerByID(t, style, "motorway")["paint"].(map[string]any)["line-color"]; got != "#ffcc88" {
		t.Errorf("motorway was repainted to %v; only rail layers should change", got)
	}
	if got := layerByID(t, style, "rail")["paint"].(map[string]any)["line-color"]; got != railColors["dark"].rail {
		t.Errorf("dark theme rail = %v, want %v", got, railColors["dark"].rail)
	}
}

func TestStyleRailIgnoresUnknownTheme(t *testing.T) {
	style := parseStyle(t)
	styleRail(style, "sepia", "highlight")
	if got := layerByID(t, style, "rail")["paint"].(map[string]any)["line-color"]; got != "#dddddd" {
		t.Errorf("unknown theme changed rail to %v; want the upstream value untouched", got)
	}
}

// Nothing in the style may point at CARTO directly: that is what keeps the API
// key server-side and routes every asset through our cache.
func TestRewriteSourcesPointsEverythingAtUs(t *testing.T) {
	style := parseStyle(t)
	vp := NewVectorProxy("basemaps.cartocdn.com", "tiles.basemaps.cartocdn.com", "voyager", "dark-matter", "", "key", "highlight", 4)
	vp.rewriteSources(style, "http://livetrain.local:8099", "light")

	src := style["sources"].(map[string]any)["carto"].(map[string]any)
	if _, leaks := src["url"]; leaks {
		t.Error("source still carries the upstream TileJSON url")
	}
	tiles := src["tiles"].([]string)
	if len(tiles) != 1 || !strings.HasPrefix(tiles[0], "http://livetrain.local:8099/map/tiles/") {
		t.Errorf("source tiles = %v, want our own endpoint", tiles)
	}
	if !strings.Contains(tiles[0], "{z}/{x}/{y}") {
		t.Errorf("tile template lost its placeholders: %v", tiles[0])
	}
	if got := style["sprite"].(string); !strings.HasPrefix(got, "http://livetrain.local:8099/map/sprite/light/") {
		t.Errorf("sprite = %v, want our own endpoint", got)
	}
	glyphs := style["glyphs"].(string)
	if !strings.HasPrefix(glyphs, "http://livetrain.local:8099/map/fonts/") || !strings.Contains(glyphs, "{fontstack}") {
		t.Errorf("glyphs = %v, want our endpoint with placeholders intact", glyphs)
	}

	rendered, err := json.Marshal(style)
	if err != nil {
		t.Fatalf("style no longer serialises: %v", err)
	}
	if strings.Contains(string(rendered), "cartocdn.com") {
		t.Error("rewritten style still mentions cartocdn.com somewhere")
	}
}
