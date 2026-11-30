import * as maplibregl from './vendor/maplibre-gl.mjs';

// The Go proxy re-polls VIA every 30s; positions upstream only move every ~4
// minutes, so this cadence is already generous.
const REFRESH_MS = 30000;

// How stale a train's reported position has to get before the map says so.
//
// These are set from what the feed actually does. Measured over 28 running
// trains, positions were 89s to 320s old, median 171s: VIA repolls each train
// roughly every four to five minutes. So a label at one minute would be on every
// train, permanently, and would say nothing. Six minutes means a train has
// missed a cycle; twelve means the position has stopped arriving.
const POS_STALE_MS = 6 * 60000;
const POS_COLD_MS = 12 * 60000;

// Ages are redrawn on this tick as well as on every refresh. A refresh that
// never lands fires no event, and that is exactly the case the label is for.
const AGE_TICK_MS = 15000;

// Vector styles come from our own Go proxy, which rewrites CARTO's style
// document — notably repainting the railways — before the browser sees it.
// Attribution rides along inside the style's source definition.
const STYLE = (theme) => `map/style/${theme}`;

// VIA's own route geometry and stations, joined out of their GTFS schedule.
// The network is served deduplicated: every metre of rail exactly once, which is
// what a dashed line needs. (api/shapes.geojson still serves the shapes as
// published, one per GTFS shape, if a per-route treatment is ever wanted again —
// see the note on the active overlay in addOverlays.)
const NETWORK_SRC = 'api/network.geojson';
const STATIONS_SRC = 'api/stations.geojson';




const state = {
  trains: [],
  alerts: [],
  byId: new Map(),
  markers: new Map(), // id -> { marker, html }
  selected: null,
  fetchedAt: null, // server's clock, as reported in the payload
  gotAt: null, // browser's clock, when that payload arrived
  didFit: false,
  dataBanner: '',
  tileBanner: '',
  geoBanner: '',
};

const $ = (sel) => document.querySelector(sel);
const esc = (s) =>
  String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

/* ---------------- formatting ---------------- */

function delayLabel(delayMin) {
  if (delayMin == null) return 'no data';
  if (delayMin <= 0) return delayMin < -4 ? `${-delayMin}m early` : 'on time';
  if (delayMin <= 5) return `+${delayMin}m`;
  if (delayMin < 60) return `+${delayMin}m`;
  const h = Math.floor(delayMin / 60);
  const m = delayMin % 60;
  return `+${h}h${String(m).padStart(2, '0')}`;
}

function fmtTime(iso, tz) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d)) return '';
  try {
    return new Intl.DateTimeFormat([], { hour: '2-digit', minute: '2-digit', hour12: false, timeZone: tz || undefined }).format(d);
  } catch {
    return new Intl.DateTimeFormat([], { hour: '2-digit', minute: '2-digit', hour12: false }).format(d);
  }
}

function fmtDate(iso, tz) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d)) return '';
  try {
    return new Intl.DateTimeFormat([], { weekday: 'short', month: 'short', day: 'numeric', timeZone: tz || undefined }).format(d);
  } catch {
    return '';
  }
}

function agoMs(ms) {
  if (!Number.isFinite(ms)) return '';
  const secs = Math.max(0, ms / 1000);
  if (secs < 60) return 'just now';
  const mins = Math.round(secs / 60);
  if (mins < 60) return `${mins} min ago`;
  const h = Math.floor(mins / 60);
  return `${h}h${String(mins % 60).padStart(2, '0')} ago`;
}

function ago(iso) {
  if (!iso) return '';
  return agoMs(Date.now() - new Date(iso).getTime());
}

// positionAge answers the question the map is actually asked: how old is this
// dot, right now, on the screen in front of you.
//
// It deliberately avoids comparing the two clocks involved. The feed's part of
// the age — from VIA's poll to the moment the server answered — is measured
// entirely on the server's clock, and the rest is measured entirely on the
// browser's, from when the payload arrived to now. Nothing is ever subtracted
// across the two, so a phone whose clock is minutes out still shows the truth.
//
// The browser-side half is what makes a dropped connection visible: once
// nothing is arriving, that term keeps growing and every dot starts admitting
// how old it is.
function positionAge(t) {
  if (!t.poll || !state.fetchedAt || state.gotAt == null) return NaN;
  const atFetch = new Date(state.fetchedAt).getTime() - new Date(t.poll).getTime();
  if (!Number.isFinite(atFetch)) return NaN;
  return Math.max(0, atFetch) + (Date.now() - state.gotAt);
}

const cssVar = (name) => getComputedStyle(document.documentElement).getPropertyValue(`--${name}`).trim();

/* ---------------- map ---------------- */

let map;

function initMap() {
  // hash keeps #zoom/lat/lng in the URL as the map moves, and reads it back on
  // load, so a refresh (or a shared link) returns to the same view.
  const restored = /^#-?\d/.test(location.hash);
  map = new maplibregl.Map({
    container: 'map',
    style: STYLE(currentTheme()),
    center: [-96, 56],
    zoom: 3.2,
    hash: true,
    attributionControl: { compact: true },
  });
  // A restored view is the user's choice; don't let the first data load
  // fitBounds away from it.
  if (restored) state.didFit = true;
  map.addControl(new maplibregl.NavigationControl({ showCompass: false }), 'bottom-right');

  // Your own position, read from the browser. On a phone that is the GNSS chip,
  // which needs no network — handy on board, where the train's own reported
  // position is up to four minutes stale.
  const locate = new maplibregl.GeolocateControl({
    // A cold GPS fix with no assistance data off the network takes far longer
    // than the 6s MapLibre allows by default, which is most of a train journey
    // spent watching it time out.
    positionOptions: { enableHighAccuracy: true, timeout: 30000 },
    trackUserLocation: true,
    showUserHeading: true,
    // Close enough to see which station you are between, not which coach.
    fitBoundsOptions: { maxZoom: 11 },
  });
  map.addControl(locate, 'bottom-right');
  map.addControl(new GoogleMapsControl(), 'bottom-right');

  // The API is absent, not merely denied, outside a secure context — over plain
  // http the button silently does nothing, so say why.
  locate.on('error', (e) => {
    state.geoBanner =
      !window.isSecureContext
        ? 'Location needs an https page (or localhost) — this one is plain http.'
        : e?.code === 1
          ? 'Location permission denied.'
          : 'No GPS fix yet — a window seat and a minute usually does it.';
    updateBanner();
  });
  locate.on('geolocate', () => {
    state.geoBanner = '';
    updateBanner();
  });

  map.on('click', () => select(null));

  // Fires for the first style and again after every theme swap, which drops
  // custom sources and layers.
  map.on('style.load', addOverlays);
  // A basemap that fails silently is the worst case: the app looks fine and the
  // world is just missing. A few consecutive failures get said out loud.
  let errors = 0;
  map.on('error', () => {
    if (++errors >= 3 && !state.tileBanner) {
      state.tileBanner = 'Basemap is not loading — check the server log for the upstream error.';
      updateBanner();
    }
  });
  map.on('sourcedata', (e) => {
    if (e.isSourceLoaded) {
      errors = 0;
      if (state.tileBanner) {
        state.tileBanner = '';
        updateBanner();
      }
    }
  });
}

// GoogleMapsControl hands the current view off to Google Maps — satellite
// imagery and street view being the two things this map will never have. It is
// a MapLibre control rather than a floating button so it inherits the look of
// the zoom and locate buttons it sits with.
class GoogleMapsControl {
  onAdd(m) {
    this._map = m;
    this._el = document.createElement('div');
    this._el.className = 'maplibregl-ctrl maplibregl-ctrl-group';

    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'gmaps-ctrl';
    btn.title = 'Open this view in Google Maps';
    btn.setAttribute('aria-label', 'Open this view in Google Maps');
    btn.innerHTML =
      '<svg viewBox="0 0 24 24" aria-hidden="true">' +
      '<path d="M12 2a7 7 0 0 0-7 7c0 5.25 7 13 7 13s7-7.75 7-13a7 7 0 0 0-7-7Zm0 9.5A2.5 2.5 0 1 1 12 6.5a2.5 2.5 0 0 1 0 5Z"/>' +
      '</svg>';
    btn.addEventListener('click', () => {
      const c = m.getCenter();
      // Google's documented URL API. Zoom is whole numbers there, and the two
      // use the same web-mercator scale, so rounding is the whole conversion.
      const url =
        'https://www.google.com/maps/@?api=1&map_action=map' +
        `&center=${c.lat.toFixed(6)},${c.lng.toFixed(6)}&zoom=${Math.round(m.getZoom())}`;
      window.open(url, '_blank', 'noopener');
    });

    this._el.appendChild(btn);
    return this._el;
  }

  onRemove() {
    this._el.remove();
    this._map = undefined;
  }
}

// addOverlays draws the VIA network itself: the routes their trains actually
// run on, and the stations they call at. The basemap's generic railway layer is
// hidden server-side, so this is the only track on the map.
function addOverlays() {
  if (!map.getSource('via-network')) {
    map.addSource('via-network', { type: 'geojson', data: NETWORK_SRC });
  }
  if (!map.getSource('via-stations')) {
    map.addSource('via-stations', { type: 'geojson', data: STATIONS_SRC, promoteId: 'code' });
  }

  // One line for the track, dashed, from the deduplicated source — the shapes as
  // published lay several copies of the same rail on top of each other, each with
  // its own dash phase, which fills in the gaps. See buildNetwork in gtfs.go.
  //
  // There was a second, solid layer over the routes with a train on them. It is
  // gone: VIA's shapes are long-haul, so two dozen running trains covered 94% of
  // the network: it highlighted everything, told you nothing, and being the wider
  // opaque line it hid the dashes it was drawn over. Any future per-route
  // treatment needs to be narrower than the whole route — the stretch still
  // ahead of the train, say — and must not paint over the dashes.
  if (!map.getLayer('via-route-line')) {
    map.addLayer({
      id: 'via-route-line',
      type: 'line',
      source: 'via-network',
      // Butt caps: round ones bleed into the gaps and blunt the pattern.
      layout: { 'line-join': 'round', 'line-cap': 'butt' },
      paint: {
        'line-color': cssVar('network'),
        // Dash lengths are multiples of line width, so the width is floored
        // near 1px at low zoom — any thinner and the dashes stop reading as a
        // line and start reading as stipple.
        'line-width': ['interpolate', ['linear'], ['zoom'], 3, 0.9, 6, 1.1, 10, 1.6, 14, 2.4],
        'line-dasharray': [3, 2],
        // Fully opaque: half the line is gap already, so it reads light
        // without any help from transparency.
        'line-opacity': 1,
      },
    });
  }

  if (!map.getLayer('via-station-dot')) {
    map.addLayer({
      id: 'via-station-dot',
      type: 'circle',
      source: 'via-stations',
      paint: {
        'circle-radius': ['interpolate', ['linear'], ['zoom'], 4, 1.6, 8, 3, 12, 5],
        'circle-color': cssVar('panel'),
        'circle-stroke-color': cssVar('ink-2'),
        'circle-stroke-width': 1.2,
      },
    });
  }

  if (!map.getLayer('via-station-label')) {
    map.addLayer({
      id: 'via-station-label',
      type: 'symbol',
      source: 'via-stations',
      minzoom: 6,
      layout: {
        'text-field': ['get', 'name'],
        'text-font': ['Open Sans Regular', 'Noto Sans Regular'],
        'text-size': 11,
        'text-offset': [0, 0.9],
        'text-anchor': 'top',
        'text-optional': true,
      },
      paint: {
        'text-color': cssVar('ink-2'),
        'text-halo-color': cssVar('panel'),
        'text-halo-width': 1.2,
      },
    });
  }
}

function markerHTML(t) {
  // Every train is drawn the same: this map answers "where are the trains",
  // not "are they late". Delay still appears as text in the detail panel.
  const color = cssVar('train');
  const rot = t.direction ?? 0;
  return (
    `<div class="arrow" style="--rot:${rot.toFixed(1)}deg;--c:${color}">` +
    '<svg viewBox="0 0 24 24"><path d="M12 2.2 19.2 21 12 16.6 4.8 21z"/></svg>' +
    '</div><div class="tag"></div>'
  );
}

// tagHTML is the label under the arrow: the train number, the speed it is
// reporting, and — only once it is worth saying — how long ago that position was
// reported. It is kept out of markerHTML so that a changing speed never rebuilds
// the arrow and restarts its rotation transition.
//
// The age is the honest answer to "is this dot where the train is now". VIA polls
// each train every few minutes, so most dots are a minute or two old even when
// everything is working; a stretch of silence is what tells you it is not.
function tagHTML(t) {
  const speed = t.speed != null ? `${Math.round(t.speed)} km/h` : '';
  const age = positionAge(t);
  const stale = age >= POS_STALE_MS;
  return (
    `<span class="tag-num">${esc(t.number)}</span>` +
    (speed ? `<span class="tag-speed">${esc(speed)}</span>` : '') +
    (stale ? `<span class="tag-age${age >= POS_COLD_MS ? ' cold' : ''}">${esc(agoMs(age))}</span>` : '')
  );
}

function syncMarkers() {
  if (!map) return;
  const seen = new Set();

  for (const t of state.trains) {
    if (t.lat == null || t.lng == null) continue;
    seen.add(t.id);
    const html = markerHTML(t);
    let entry = state.markers.get(t.id);

    if (!entry) {
      const el = document.createElement('div');
      el.className = 'train-marker';
      el.innerHTML = html;
      el.title = `${t.number} — ${t.from} → ${t.to}`;
      el.addEventListener('click', (e) => {
        e.stopPropagation();
        select(t.id, { pan: false });
      });
      const marker = new maplibregl.Marker({ element: el, anchor: 'center' })
        .setLngLat([t.lng, t.lat])
        .addTo(map);
      entry = { marker, el, html, tag: '' };
      state.markers.set(t.id, entry);
    } else {
      entry.marker.setLngLat([t.lng, t.lat]);
      // Only touch the DOM when something actually changed, so the CSS
      // rotation transition survives a refresh.
      if (entry.html !== html) {
        entry.el.innerHTML = html;
        entry.html = html;
        entry.tag = ''; // the rebuild emptied the tag
      }
    }

    const tag = tagHTML(t);
    if (entry.tag !== tag) {
      entry.el.querySelector('.tag').innerHTML = tag;
      entry.tag = tag;
    }

    entry.el.classList.toggle('selected', state.selected === t.id);
  }

  for (const [id, entry] of state.markers) {
    if (!seen.has(id)) {
      entry.marker.remove();
      state.markers.delete(id);
    }
  }
}

function fitToTrains() {
  if (!map) return;
  const pts = state.trains.filter((t) => t.lat != null);
  if (!pts.length) return;
  const bounds = new maplibregl.LngLatBounds();
  for (const t of pts) bounds.extend([t.lng, t.lat]);
  map.fitBounds(bounds, { padding: 60, maxZoom: 7, duration: 0 });
}

/* ---------------- list ---------------- */

function rowHTML(t) {
  return (
    `<button class="row${t.lat == null ? ' untracked' : ''}${state.selected === t.id ? ' selected' : ''}" data-id="${esc(t.id)}">` +
    `<span class="num">${esc(t.number)}</span>` +
    `<span class="route">${esc(t.from)} → ${esc(t.to)}</span>` +
    '</button>'
  );
}

function renderList() {
  const visible = state.trains;
  const moving = visible.filter((t) => t.lat != null);
  const idle = visible.filter((t) => t.lat == null);

  let html = '';
  if (!visible.length) {
    html = '<p class="empty">No trains reported right now.</p>';
  } else {
    if (moving.length) {
      html += `<div class="group-head">On the move <small>(${moving.length})</small></div>` + moving.map(rowHTML).join('');
    }
    if (idle.length) {
      html +=
        `<div class="group-head">Not reporting a position <small>(${idle.length})</small></div>` +
        idle.map(rowHTML).join('');
    }
  }
  $('#list').innerHTML = html;
}

/* ---------------- detail ---------------- */

function renderDetail(t) {
  const tz0 = t.stops[0]?.tz;
  const facts = [
    ['Delay', delayLabel(t.delayMin)],
    ['Speed', t.speed != null ? `${Math.round(t.speed)} km/h` : '—'],
    ['Departed', t.departsAt ? `${fmtTime(t.departsAt, tz0)} · ${fmtDate(t.departsAt, tz0)}` : '—'],
    ['Position', t.poll ? agoMs(positionAge(t)) : 'not reporting'],
  ];

  const alerts = (t.alerts || [])
    .map((i) => state.alerts[i])
    .filter(Boolean)
    .map((a) => `<div class="alert"><b>${esc(a.header)}</b><p>${esc(a.description)}</p></div>`)
    .join('');

  const nextIdx = t.stops.findIndex((s) => !s.arrived);
  const stops = t.stops
    .map((s, i) => {
      const cls = s.arrived ? 'done' : i === nextIdx ? 'next' : '';
      const est = s.estArr || s.estDep;
      const sched = s.schedArr || s.schedDep;
      const slipped = est && sched && Math.abs(new Date(est) - new Date(sched)) >= 60000;
      const times =
        `${slipped ? `<span class="sched">${fmtTime(sched, s.tz)}</span>` : ''}` +
        `<span>${fmtTime(est || sched, s.tz)}</span>` +
        `${i === nextIdx && s.eta ? `<br><span class="eta-chip">in ${esc(s.eta)}</span>` : ''}`;
      return (
        `<div class="stop ${cls}"><span class="dot"></span>` +
        `<span class="name">${esc(s.station)}</span>` +
        `<span class="times">${times}</span></div>`
      );
    })
    .join('');

  $('#detail').innerHTML =
    '<div class="detail-head">' +
    `<div class="title"><span class="num">${esc(t.number)}</span><h2>${esc(t.from)} → ${esc(t.to)}</h2></div>` +
    `<div class="when">${t.route ? `${esc(t.route)} &middot; ` : ''}${t.instance ? `departure of ${esc(t.instance)}` : ''}` +
    `${t.arrived ? ' · arrived' : t.departed ? '' : ' · not yet departed'}</div></div>` +
    '<div class="facts">' +
    facts.map(([k, v]) => `<div class="fact"><div class="k">${esc(k)}</div><div class="v">${esc(v)}</div></div>`).join('') +
    '</div>' +
    (alerts ? `<div class="alerts">${alerts}</div>` : '') +
    `<div class="stops">${stops}</div>`;

  $('#detail').scrollTop = 0;
}

function select(id, { pan = true } = {}) {
  state.selected = id;
  const t = id ? state.byId.get(id) : null;

  if (t) {
    renderDetail(t);
    $('#list-view').hidden = true;
    $('#detail-view').hidden = false;
    if (pan && t.lat != null && map) map.easeTo({ center: [t.lng, t.lat], duration: 600 });
    if (window.matchMedia('(max-width: 780px)').matches && t.lat == null) $('#panel').classList.add('open');
  } else {
    $('#detail-view').hidden = true;
    $('#list-view').hidden = false;
  }
  renderList();
  syncMarkers();
}

/* ---------------- data ---------------- */

async function refresh() {
  try {
    const res = await fetch('api/trains', { cache: 'no-store' });
    if (!res.ok) throw new Error(`proxy returned ${res.status}`);
    const data = await res.json();

    state.trains = data.trains || [];
    state.alerts = data.alerts || [];
    state.byId = new Map(state.trains.map((t) => [t.id, t]));
    state.fetchedAt = data.fetchedAt;
    state.gotAt = Date.now();

    state.dataBanner = data.stale ? 'Live feed unreachable — showing the last good positions.' : '';
    updateBanner();

    renderList();
    syncMarkers();
    if (state.selected) {
      const t = state.byId.get(state.selected);
      if (t) renderDetail(t);
      else select(null);
    }
    if (!state.didFit) {
      state.didFit = true;
      fitToTrains();
    }
  } catch (err) {
    // How long the screen has been frozen matters more than the error text.
    const since = state.gotAt == null ? '' : ` — last update ${agoMs(Date.now() - state.gotAt)}`;
    state.dataBanner = `Can't reach the map server: ${err.message}${since}`;
    updateBanner();
    syncMarkers(); // let the ages on the markers catch up with reality
  }
}

// Train data trumps tiles, and both trump a location problem: the app is still
// useful without knowing where you are.
function updateBanner() {
  const msg = state.dataBanner || state.tileBanner || state.geoBanner;
  const el = $('#banner');
  el.textContent = msg;
  el.hidden = !msg;
}

/* ---------------- theme ---------------- */

const currentTheme = () => document.documentElement.dataset.theme;

function setTheme(name) {
  document.documentElement.dataset.theme = name;
  if (map) map.setStyle(STYLE(name));
  // Marker colours come from CSS variables, so they must be rebuilt by hand.
  for (const entry of state.markers.values()) entry.html = '';
  syncMarkers();
}

/* ---------------- wiring ---------------- */

function boot() {
  // Light or dark follows the operating system, and keeps following it.
  const dark = window.matchMedia('(prefers-color-scheme: dark)');
  document.documentElement.dataset.theme = dark.matches ? 'dark' : 'light';
  dark.addEventListener('change', (e) => setTheme(e.matches ? 'dark' : 'light'));

  try {
    initMap();
  } catch (err) {
    // The data half of this app does not need the map. Losing the basemap
    // should cost you the basemap, not the train list.
    console.error('map failed to initialise', err);
    state.tileBanner = `Map failed to load: ${err.message}. Train data below still works.`;
    updateBanner();
  }

  $('#list').addEventListener('click', (e) => {
    const row = e.target.closest('.row');
    if (row) select(row.dataset.id);
  });
  $('#back').addEventListener('click', () => select(null));
  $('#panel-toggle').addEventListener('click', () => $('#panel').classList.add('open'));
  $('#panel-close').addEventListener('click', () => $('#panel').classList.remove('open'));
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') select(null);
  });

  refresh();
  setInterval(() => {
    if (!document.hidden) refresh();
  }, REFRESH_MS);
  // Between refreshes — and through a refresh that never lands — the ages still
  // need to advance. syncMarkers only touches a label whose text changed.
  setInterval(() => {
    if (!document.hidden) syncMarkers();
  }, AGE_TICK_MS);
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) refresh();
  });
}

boot();
