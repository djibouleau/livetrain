# Livetrain

A live map of Canadian passenger trains, built on VIA Rail's public feed.

**[livetrain.ca](https://livetrain.ca)**

> **Not affiliated with VIA Rail.** Livetrain is an independent hobby project. It
> is not affiliated with, endorsed by, or connected to VIA Rail Canada Inc. "VIA
> Rail" is their trademark and is used here only to name the source of the data.
> Positions and times are shown as published and may be wrong or stale — check
> official sources before you travel.

A small Go service polls the upstream feed **once per interval no matter how many
people are watching**, reshapes it into something smaller, and serves it alongside
a MapLibre frontend. Visitors never hit the upstream feed, which is the whole
point: one server-side poll for everyone.

## Stack

- **Go**, standard library only — no dependencies, no framework. The binary is
  the proxy, the tile cache and the static file server.
- **MapLibre GL** with CARTO vector tiles, vendored into `web/vendor/` rather
  than pulled from a CDN.
- **Cloud Run**, deployed from GitHub Actions.

```
server/    the Go backend (package main)
web/       the frontend: HTML/CSS/JS + vendored MapLibre
design/    logo sources and the script that derives the icons
```

## Run it

```sh
go run ./server
```

Then open <http://localhost:8080>. Nothing to install, and no API key to obtain —
the vector basemap needs none.

Flags: `-addr` (default `$PORT` if set, else `:8080`), `-interval` (default `30s`,
minimum `10s`), `-web` (directory to serve the frontend from).

```sh
go test ./...
```

## How it works

**One poll for everyone.** The upstream feed only moves every four minutes or so,
so polling faster buys nothing and the server refuses an interval under 10s. When
a fetch fails the last good snapshot keeps being served, flagged `stale`, and the
map shows a banner rather than emptying itself. Upstream parsing is isolated in
`server/feed.go`, so a change at the other end is one file to fix.

**The basemap is restyled server-side.** CARTO paints railways `#dddddd` and
hides them below zoom 13 — invisible on any country-wide view, which is useless
for a train map. `styleRail` in `server/vector.go` rewrites the style document
before the browser sees it:

| | CARTO default | here |
| --- | --- | --- |
| rail colour | `#dddddd` | `#39465a` light / `#9fb2cc` dark |
| rail `minzoom` | 13 | 5 |

Doing this server-side rather than with `setPaintProperty` after load means there
is no flash of light-grey rail, and the styling lives in one place.

**Routes and stations come from GTFS.** The live feed gives station *names* only —
no coordinates, no route geometry — so the published schedule is loaded separately
in the background and joined to it. The map comes up either way.

**Tiles are proxied and cached.** Vector tiles, sprites and glyphs are relayed
through the server behind a small in-memory LRU, so the browser talks to one
origin.

## Endpoints

| Path | |
| --- | --- |
| `/api/trains` | The reshaped snapshot. ETag, gzip, open CORS |
| `/api/stations.geojson`, `/api/shapes.geojson`, `/api/network.geojson` | Geometry from GTFS |
| `/map/style/{theme}`, `/map/tiles/{z}/{x}/{y}` | Vector basemap, restyled and cached |
| `/health` | 503 until the first successful fetch |
| `/` | The map |

Snapshot shape: `{fetchedAt, stale, tracked, total, alerts[], trains[]}`. Each
train carries `lat/lng/speed/direction/poll`, `from/to`, `delayMin`,
`nextStop/nextEta`, and a `stops[]` array with scheduled vs. estimated times.

Two things learned from watching the feed, in case they save you the trouble:
only about a third of trains report a position at any moment, because tracking
depends on cellular signal, and the rest are listed with their schedule rather
than dropped.

## Deploying

Pushing to `master` runs the tests, builds the image and deploys to Cloud Run.
Authentication is Workload Identity Federation, so no service-account key exists
anywhere — GitHub trades its OIDC token for a short-lived one.

Build the image the way CI does:

```sh
docker build -t livetrain . && docker run --rm -p 8080:8080 livetrain
```

## The logo

`design/` holds the artwork; everything in `web/` that shows it is generated:

```sh
cd design && ./logo.sh      # needs inkscape + imagemagick
```

## Contributing

Contributions are welcome, issues and pull requests both. Small fixes can go
straight to a PR; for anything larger, open an issue first so we can agree on the
shape of it before you spend time on it.

There is no build step and nothing to install beyond Go — clone it, `go run
./server`, and you are looking at the real thing. Please run `go test ./...` and
`go vet ./...` first; CI runs both.

## Licence

[MIT](LICENSE) — do what you like with the code.

Two things the licence does **not** cover:

- **The name and the artwork.** "Livetrain" and the logo in `design/` are not
  part of the grant. Fork the code freely; please ship it under your own name.
- **The data.** The train feed and GTFS schedule belong to VIA Rail, and the
  basemap to CARTO and OpenStreetMap contributors. Their terms are theirs, not
  mine to sublicense.

MapLibre GL JS is vendored in `web/vendor/` under the 3-Clause BSD licence; its
full text is in [`web/vendor/LICENSE-maplibre.txt`](web/vendor/LICENSE-maplibre.txt).
