// kubetape UI — live L7 traffic viewer. Talks to the hub per ../CONTRACT.md:
//   WS  /api/ws            -> one JSON Event per frame (newest first)
//   GET /api/entries       -> { entries: [...] } newest first
//   GET /api/entries/{id}  -> full Event for the detail pane
//   GET /api/stats         -> { count, nodes, rps }
//   GET /api/map           -> { nodes, edges } topology
"use strict";

const MAX_ROWS = 500;
const SVGNS = "http://www.w3.org/2000/svg";

const el = {
  rows: document.getElementById("rows"),
  empty: document.getElementById("empty"),
  filter: document.getElementById("filter"),
  filterClear: document.getElementById("filter-clear"),
  filterChips: document.getElementById("filter-chips"),
  pause: document.getElementById("pause"),
  pauseLabel: document.getElementById("pause-label"),
  conn: document.getElementById("conn"),
  connLabel: document.getElementById("conn-label"),
  buffered: document.getElementById("buffered"),
  bufferedN: document.getElementById("buffered-n"),
  stats: document.getElementById("stats"),
  detailEmpty: document.getElementById("detail-empty"),
  detail: document.getElementById("detail"),
  detailTitle: document.getElementById("detail-title"),
  detailMeta: document.getElementById("detail-meta"),
  detailTabs: document.getElementById("detail-tabs"),
  panelOverview: document.getElementById("panel-overview"),
  panelRequest: document.getElementById("panel-request"),
  panelResponse: document.getElementById("panel-response"),
  panelNetwork: document.getElementById("panel-network"),
  tabLive: document.getElementById("tab-live"),
  tabMap: document.getElementById("tab-map"),
  tabPackets: document.getElementById("tab-packets"),
  packetsPane: document.getElementById("packets-pane"),
  flowRows: document.getElementById("flow-rows"),
  flowFilter: document.getElementById("flow-filter"),
  flowFilterClear: document.getElementById("flow-filter-clear"),
  flowEmpty: document.getElementById("flow-empty"),
  flowDetailEmpty: document.getElementById("flow-detail-empty"),
  flowDetail: document.getElementById("flow-detail"),
  flowDetailTitle: document.getElementById("flow-detail-title"),
  flowDetailMeta: document.getElementById("flow-detail-meta"),
  flowRttCards: document.getElementById("flow-rtt-cards"),
  flowSvg: document.getElementById("flow-svg"),
  split: document.getElementById("split"),
  mapPane: document.getElementById("map-pane"),
  mapSvg: document.getElementById("map-svg"),
  mapEmpty: document.getElementById("map-empty"),
  mapFocus: document.getElementById("map-focus"),
  mapFocusClear: document.getElementById("map-focus-clear"),
  mapTip: document.getElementById("map-tip"),
  histSrc: document.getElementById("hist-src"),
  histDst: document.getElementById("hist-dst"),
  histRange: document.getElementById("hist-range"),
  histDaterange: document.getElementById("hist-daterange"),
  histFrom: document.getElementById("hist-from"),
  histTo: document.getElementById("hist-to"),
  histApply: document.getElementById("hist-apply"),
  histLive: document.getElementById("hist-live"),
  histSource: document.getElementById("hist-source"),
  chBanner: document.getElementById("ch-banner"),
  themeToggle: document.getElementById("theme-toggle"),
  themeIcon: document.getElementById("theme-icon"),
  toast: document.getElementById("toast"),
};

const state = {
  events: new Map(),   // id -> event
  order: [],           // ids, newest first
  paused: false,
  pending: [],         // events buffered while paused
  filters: [],         // [{field, value}] ; field null = free text
  selectedId: null,
  detailTab: "overview",
  tab: "live",         // "live" | "map" | "packets"
  mapTimer: null,
  flows: [],           // current /api/flows result, newest first
  flowFilter: "",      // substring filter for the Packets list
  ws: null, wsLastMsg: 0, wsWatch: null, wsReconnecting: false, // WS keepalive/watchdog
  flowKey: null,       // key of the selected flow
  flowTimer: null,
  flowsCache: null,    // shared /api/flows cache for the Network detail tab
  flowsCacheAt: 0,     // epoch ms of the last cached /api/flows fetch
  mapPos: new Map(),   // id -> {x,y} persisted node positions (for drag)
  mapFocus: "",        // focused service node id, "" = show all
  now: Date.now(),
  histMode: false,     // true when showing a /api/entries history query
  histOrder: [],       // ids of the current history query result, newest first
};

// ---------- DOM helper ----------
function h(tag, attrs, ...children) {
  const n = document.createElement(tag);
  if (attrs) for (const [k, v] of Object.entries(attrs)) {
    if (v == null) continue;
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k === "html") n.innerHTML = v;
    else n.setAttribute(k, v);
  }
  for (const c of children) if (c != null) n.append(c);
  return n;
}
// cssVar resolves a "var(--x)" token to its concrete computed color, because
// SVG presentation ATTRIBUTES (stroke/fill=...) do not evaluate var() reliably:
// a failed var() makes a stroke render as none (invisible) or a fill fall back
// to black. Resolving here keeps SVG colors deterministic in both themes.
function cssVar(v) {
  if (typeof v !== "string" || !v.startsWith("var(")) return v;
  const name = v.slice(4, -1).trim();
  const c = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  return c || v;
}
function svg(tag, attrs, ...children) {
  const n = document.createElementNS(SVGNS, tag);
  if (attrs) for (const [k, v] of Object.entries(attrs)) {
    if (v == null) continue;
    if (k === "text") { n.textContent = v; continue; }
    if (k === "stroke" || k === "fill") { n.setAttribute(k, cssVar(v)); continue; }
    n.setAttribute(k, v);
  }
  for (const c of children) if (c != null) n.append(c);
  return n;
}

// ---------- value helpers ----------
function statusClass(status) {
  if (!status) return "s-none";
  if (status >= 500) return "s-5xx";
  if (status >= 400) return "s-4xx";
  if (status >= 300) return "s-3xx";
  return "s-2xx";
}
function methodClass(m) {
  const known = ["get", "post", "put", "patch", "delete"];
  const lc = (m || "").toLowerCase();
  return "m-" + (known.includes(lc) ? lc : "other");
}
function nsPod(e) {
  e = e || {};
  // Resolved pod -> its namespace. Unresolved IP -> "external" (an off-cluster
  // client / load-balancer ENI that maps to no pod, svc, or node).
  if (e.pod) return { ns: e.namespace || "-", name: e.pod };
  if (e.ip) return { ns: "external", name: e.port ? `${e.ip}:${e.port}` : e.ip };
  return { ns: "-", name: "unknown" };
}
function endpointId(e) {
  e = e || {};
  const ns = e.namespace || "-";
  const name = e.pod || e.ip || "unknown";
  return `${ns}/${name}`;
}
function relTime(ts) {
  const t = Date.parse(ts);
  if (isNaN(t)) return "";
  const s = Math.max(0, (state.now - t) / 1000);
  if (s < 1) return "now";
  if (s < 60) return Math.floor(s) + "s";
  if (s < 3600) return Math.floor(s / 60) + "m";
  if (s < 86400) return Math.floor(s / 3600) + "h";
  return Math.floor(s / 86400) + "d";
}
function decodeBody(obj) {
  if (!obj || !obj.body) return "";
  if (obj.bodyEncoding === "base64") { try { return atob(obj.body); } catch { return obj.body; } }
  return obj.body;
}
function prettyBody(obj) {
  const raw = decodeBody(obj);
  if (!raw) return "";
  const hs = obj.headers || {};
  const ct = hs["Content-Type"] || hs["content-type"] || "";
  if (/json/i.test(ct) || /^[\[{]/.test(raw.trim())) {
    try { return JSON.stringify(JSON.parse(raw), null, 2); } catch { /* fall through */ }
  }
  return raw;
}

// ---------- filters (KFL-lite) ----------
const FIELD_KEYS = ["method", "status", "path", "ns", "src", "dst"];
function parseFilter(text) {
  const out = [];
  for (const tok of text.split(/\s+/)) {
    if (!tok) continue;
    const m = tok.match(/^([a-z]+):(.*)$/i);
    if (m && FIELD_KEYS.includes(m[1].toLowerCase()) && m[2] !== "") {
      out.push({ field: m[1].toLowerCase(), value: m[2] });
    } else {
      out.push({ field: null, value: tok });
    }
  }
  return out;
}
function matchOne(ev, f) {
  const req = ev.request || {};
  const st = ev.response ? String(ev.response.status || "") : "";
  const src = ev.src || {}, dst = ev.dst || {};
  const v = f.value.toLowerCase();
  switch (f.field) {
    case "method": return (req.method || "").toLowerCase().includes(v);
    case "status": return st.includes(v);
    case "path":   return (req.path || "").toLowerCase().includes(v);
    case "ns":     return (src.namespace || "").toLowerCase().includes(v) || (dst.namespace || "").toLowerCase().includes(v);
    case "src":    return (endpointId(src) + " " + (src.pod || "") + " " + (src.ip || "")).toLowerCase().includes(v);
    case "dst":    return (endpointId(dst) + " " + (dst.pod || "") + " " + (dst.ip || "")).toLowerCase().includes(v);
    case "journey": return (ev.journey || "").toLowerCase().includes(v);
    default:
      return (req.method || "").toLowerCase().includes(v)
        || (ev.journey || "").toLowerCase().includes(v)
        || (req.path || "").toLowerCase().includes(v)
        || st.includes(v)
        || endpointId(dst).toLowerCase().includes(v);
  }
}
function matchesFilter(ev) {
  for (const f of state.filters) if (!matchOne(ev, f)) return false;
  return true;
}
function renderChips() {
  const frag = document.createDocumentFragment();
  state.filters.forEach((f, i) => {
    const chip = h("span", { class: "chip" });
    if (f.field) chip.append(h("span", { class: "chip-k", text: f.field + ":" }));
    chip.append(document.createTextNode(f.value));
    chip.append(h("button", { class: "chip-x", type: "button", "aria-label": "Remove filter", title: "Remove" }, "×"));
    chip.querySelector(".chip-x").addEventListener("click", () => {
      state.filters.splice(i, 1);
      syncFilterInput();
      renderChips();
      renderList();
    });
    frag.append(chip);
  });
  el.filterChips.replaceChildren(frag);
  el.filterClear.hidden = state.filters.length === 0;
}
function syncFilterInput() {
  el.filter.value = state.filters
    .map(f => (f.field ? f.field + ":" : "") + f.value)
    .join(" ");
}

// ---------- list rendering ----------
function flowSpans(ev) {
  const s = nsPod(ev.src), d = nsPod(ev.dst);
  return [
    h("span", { class: "fl-ns", text: s.ns + "/" }), document.createTextNode(s.name),
    h("span", { class: "fl-arrow", text: "→" }),
    h("span", { class: "fl-ns", text: d.ns + "/" }), document.createTextNode(d.name),
  ];
}
function rowNode(ev, flash) {
  const req = ev.request || {};
  const status = ev.response ? ev.response.status : 0;
  const flowTitle = `${endpointId(ev.src)}  →  ${endpointId(ev.dst)}`;
  const row = h("div", { class: "row", role: "option", "data-id": ev.id, "aria-selected": String(ev.id === state.selectedId) });
  row.append(
    h("span", { class: "badge", text: (ev.protocol || "http").toUpperCase() }),
    h("span", { class: "c-method " + methodClass(req.method), text: req.method || "—" }),
    h("span", { class: "c-path", title: (req.path || "") + (ev.journey ? "\njourney " + ev.journey : "") },
      h("bdi", null, req.path || "—"),
      ...(ev.journey ? [h("span", { class: "jr-chip", text: ev.journey })] : [])),
    h("span", { class: "c-status " + statusClass(status), text: status ? String(status) : "—" }),
    h("span", { class: "c-flow", title: flowTitle }, ...flowSpans(ev)),
    h("span", { class: "c-dur tabular", text: ev.durationMs != null ? Math.round(ev.durationMs) : "" }),
    h("span", { class: "c-time tabular", title: ev.timestamp || "", text: relTime(ev.timestamp) }),
  );
  if (ev.id === state.selectedId) row.classList.add("selected");
  if (flash) row.classList.add("flash");
  row.addEventListener("click", () => select(ev.id));
  return row;
}
function visibleIds() {
  const out = [];
  const src = state.histMode ? state.histOrder : state.order;
  for (const id of src) {
    const ev = state.events.get(id);
    if (ev && matchesFilter(ev)) out.push(id);
  }
  return out;
}
function renderList() {
  state.now = Date.now();
  const frag = document.createDocumentFragment();
  const ids = visibleIds();
  for (const id of ids) frag.append(rowNode(state.events.get(id), false));
  el.rows.replaceChildren(frag);
  el.empty.hidden = ids.length > 0;
}
// incremental prepend for a single new event (keeps flash + scroll snug)
function prependEvent(ev) {
  if (!matchesFilter(ev)) return;
  const atTop = el.rows.scrollTop <= 4;
  el.rows.prepend(rowNode(ev, true));
  while (el.rows.children.length > MAX_ROWS) el.rows.lastChild.remove();
  el.empty.hidden = true;
  if (atTop) el.rows.scrollTop = 0;
}
function addEvent(ev) {
  if (!ev || !ev.id) return false;
  const isNew = !state.events.has(ev.id);
  if (isNew) {
    state.order.unshift(ev.id);
    if (state.order.length > MAX_ROWS) state.events.delete(state.order.pop());
  }
  state.events.set(ev.id, ev);
  return isNew;
}

// ---------- keyboard navigation ----------
function moveSelection(delta) {
  const ids = visibleIds();
  if (!ids.length) return;
  let i = ids.indexOf(state.selectedId);
  i = i < 0 ? (delta > 0 ? 0 : ids.length - 1) : Math.max(0, Math.min(ids.length - 1, i + delta));
  select(ids[i]);
  const row = el.rows.querySelector(`.row[data-id="${cssEscape(ids[i])}"]`);
  if (row) row.scrollIntoView({ block: "nearest" });
}
function cssEscape(s) { return String(s).replace(/["\\]/g, "\\$&"); }
el.rows.addEventListener("keydown", (e) => {
  if (e.key === "ArrowDown") { e.preventDefault(); moveSelection(1); }
  else if (e.key === "ArrowUp") { e.preventDefault(); moveSelection(-1); }
});

// ---------- detail pane ----------
// Redact sensitive header values so secrets never render in plaintext. Matches
// well-known auth headers exactly plus any name hinting at a credential.
const SENSITIVE_HDR = /token|secret|key|password|auth|cookie/i;
function isSensitiveHeader(name) {
  const n = String(name || "").toLowerCase();
  if (n === "authorization" || n === "cookie" || n === "set-cookie") return true;
  return SENSITIVE_HDR.test(n);
}
function headersTable(headers) {
  const entries = Object.entries(headers || {});
  if (!entries.length) return h("p", { class: "muted", text: "No headers" });
  const body = h("tbody", null, ...entries.map(([k, v]) => {
    if (isSensitiveHeader(k)) {
      return h("tr", null, h("th", { text: k }),
        h("td", { class: "hdr-redacted", title: "value hidden for security" }, "••• redacted"));
    }
    return h("tr", null, h("th", { text: k }), h("td", { text: String(v) }));
  }));
  return h("table", { class: "hdrs" }, body);
}
// Human-readable latency: <1s -> "X ms", <60s -> "X.X s", else "X.X min".
function fmtMs(ms) {
  if (ms == null || isNaN(ms)) return "";
  if (ms < 1000) return Math.round(ms) + " ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + " s";
  return (ms / 60000).toFixed(1) + " min";
}
function bodyBlock(obj, kind) {
  const wrap = document.createDocumentFragment();
  const head = h("div", { class: "sec-head" });
  head.append(h("span", { class: "subhead", text: "Headers" }));
  wrap.append(head, headersTable(obj && obj.headers));

  const bodyHead = h("div", { class: "sec-head" });
  bodyHead.append(h("span", { class: "subhead", text: "Body" }));
  const text = prettyBody(obj);
  if (text) {
    const copy = h("button", { class: "copy-btn", type: "button", text: "Copy" });
    copy.addEventListener("click", () => copyText(text));
    bodyHead.append(copy);
  }
  wrap.append(bodyHead);
  if (obj && obj.bodyTruncated) wrap.append(h("div", { class: "trunc-note", text: "(truncated at 64KB)" }));
  wrap.append(text ? h("pre", { class: "body", text }) : h("p", { class: "muted", text: "No body" }));
  return wrap;
}
function renderOverview(ev) {
  const s = nsPod(ev.src), d = nsPod(ev.dst);
  const status = ev.response ? ev.response.status : 0;
  const flow = h("div", { class: "ov-flow" },
    h("span", { class: "node" }, h("span", { class: "ns", text: s.ns + "/" }), document.createTextNode(s.name)),
    h("span", { class: "arrow", text: "→" }),
    h("span", { class: "node" }, h("span", { class: "ns", text: d.ns + "/" }), document.createTextNode(d.name)),
  );
  const grid = h("dl", { class: "ov-grid" });
  const add = (k, v, cls) => { grid.append(h("dt", { text: k }), h("dd", { class: cls, text: v })); };
  add("Node", ev.node || "—");
  add("Protocol", (ev.protocol || "http").toUpperCase());
  add("Method", (ev.request && ev.request.method) || "—");
  add("Path", (ev.request && ev.request.path) || "—");
  grid.append(h("dt", { text: "Status" }), h("dd", { class: statusClass(status), text: status ? String(status) : "—" }));
  add("Duration", ev.durationMs != null ? Math.round(ev.durationMs) + " ms" : "—");
  add("Timestamp", ev.timestamp || "—");
  add("Age", relTime(ev.timestamp) || "—");
  add("src", `${s.ns}/${s.name}${ev.src && ev.src.ip ? "  (" + ev.src.ip + ")" : ""}`);
  add("dst", `${d.ns}/${d.name}${ev.dst && ev.dst.ip ? "  (" + ev.dst.ip + ")" : ""}`);
  return h("div", null, flow, grid);
}
function renderDetailTab() {
  const ev = state.events.get(state.selectedId);
  if (!ev) return;
  for (const t of ["overview", "request", "response", "network"]) {
    const panel = el["panel" + t[0].toUpperCase() + t.slice(1)];
    panel.hidden = t !== state.detailTab;
  }
  for (const b of el.detailTabs.children) {
    const on = b.dataset.tab === state.detailTab;
    b.classList.toggle("active", on);
    b.setAttribute("aria-selected", String(on));
  }
  if (state.detailTab === "overview") el.panelOverview.replaceChildren(renderOverview(ev));
  else if (state.detailTab === "request") el.panelRequest.replaceChildren(bodyBlock(ev.request, "req"));
  else if (state.detailTab === "response") el.panelResponse.replaceChildren(bodyBlock(ev.response, "resp"));
  else if (state.detailTab === "network") renderNetwork(ev);
}

// getFlowsCached returns the /api/flows list, caching it ~3s so opening the
// Network tab (or switching between calls) doesn't spam the endpoint.
async function getFlowsCached() {
  const now = Date.now();
  if (state.flowsCache && now - state.flowsCacheAt < 3000) return state.flowsCache;
  try {
    const r = await fetch("/api/flows");
    if (r.ok) {
      const data = await r.json();
      state.flowsCache = (data && data.flows) || [];
      state.flowsCacheAt = Date.now();
    }
  } catch { /* keep any previous cache */ }
  return state.flowsCache || [];
}

// matchFlowForEvent finds the TCP flow that carried a given L7 call. The dst
// ip+port must match exactly; src.port may differ across keep-alive requests so
// we match on src.ip and prefer an exact src.port hit when one exists.
// matchFlowForEvent correlates an L7 call to a captured TCP flow by 4-tuple,
// degrading gracefully because L7 src/dst (post pod/svc enrichment, LB SNAT)
// don't always line up exactly with the raw packet tuple. Tries strongest
// signal first: full src.ip+dst.ip+dst.port, then dst.ip+port, then the exact
// src.ip+src.port pair (ephemeral port is the most unique key when present).
function matchFlowForEvent(flows, ev) {
  const es = ev.src || {}, ed = ev.dst || {};
  const sameEnd = (a, b) => a && b && a.ip === b.ip && a.port === b.port;
  // 1. exact src<->dst pair (either orientation, since flows are canonical)
  let m = flows.find(f =>
    (sameEnd(f.src, es) && sameEnd(f.dst, ed)) ||
    (sameEnd(f.src, ed) && sameEnd(f.dst, es)));
  if (m) return m;
  // 2. exact ephemeral endpoint match (src ip:port is unique per connection)
  if (es.ip && es.port != null) {
    m = flows.find(f => sameEnd(f.src, es) || sameEnd(f.dst, es));
    if (m) return m;
  }
  // 3. dst ip:port (the server side) — weaker, may pick a sibling connection
  if (ed.ip && ed.port != null) {
    m = flows.find(f => sameEnd(f.dst, ed) || sameEnd(f.src, ed));
    if (m) return m;
  }
  return null;
}

// renderNetwork paints the Network detail tab: the connection-level TCP
// handshake for the selected call, reusing the Packets RTT cards + sequence
// diagram. Async (fetches flows) so it re-checks selection before writing.
async function renderNetwork(ev) {
  const panel = el.panelNetwork;
  const token = state.selectedId;
  // Query ClickHouse for THIS connection's flow by IP (stable — survives ring
  // eviction). Fall back to the cached live ring if CH has nothing.
  const es = ev.src || {}, ed = ev.dst || {};
  let flows = [];
  try {
    const qs = new URLSearchParams();
    if (es.ip) qs.set("src", es.ip);
    if (ed.ip) qs.set("dst", ed.ip);
    const r = await fetch("/api/flows?" + qs.toString());
    if (r.ok) flows = (await r.json()).flows || [];
  } catch { /* fall back below */ }
  if (state.selectedId !== token || state.detailTab !== "network") return; // selection moved on
  if (!flows.length) flows = await getFlowsCached();
  const flow = matchFlowForEvent(flows, ev);
  if (!flow) {
    panel.replaceChildren(h("div", { class: "net-empty" },
      h("p", { text: "No TCP flow captured for this connection." }),
      h("p", { class: "hint", text: "Packet capture may be disabled (set KUBETAPE_PACKET_IFACE on the agent), or this endpoint was unresolved." })));
    return;
  }
  const wrap = document.createDocumentFragment();
  // Contrast the two timescales so "2 ms request vs 87 s connection" is never
  // ambiguous: the header ms is THIS request; the diagram spans the whole
  // pooled keep-alive connection.
  const reqMs = ev.durationMs != null ? fmtMs(ev.durationMs) : "—";
  const tl = flow.timeline || [];
  const lifeNs = tl.length ? tl[tl.length - 1].offsetNs : 0;
  const lifeStr = lifeNs ? fmtMs(lifeNs / 1e6) : "—";
  const summary = h("div", { class: "net-summary" },
    h("span", null, h("b", { text: reqMs }), document.createTextNode(" this request")),
    h("span", { class: "net-sep", text: "·" }),
    h("span", null, h("b", { text: lifeStr }), document.createTextNode(" connection lifetime")),
    h("span", { class: "net-sep", text: "·" }),
    h("span", null, h("b", { text: String(flow.packets || 0) }), document.createTextNode(" packets")),
  );
  wrap.append(summary);
  wrap.append(h("p", { class: "net-note", text: "The diagram below is the whole keep-alive TCP connection (reused across many requests), not just this one call. The handshake RTT is the network cost relevant to your request; long gaps between DATA frames are the connection sitting idle between reuses." }));
  wrap.append(h("div", { class: "net-rtt-cards" }, ...rttCards(flow)));
  wrap.append(h("div", { class: "subhead pk-tl-head", text: "Handshake / OSI L4 timeline" }));
  const svgEl = svg("svg", { class: "net-svg", xmlns: SVGNS, role: "img", "aria-label": "TCP handshake sequence diagram" });
  wrap.append(h("div", { class: "net-tl-scroll" }, svgEl));
  panel.replaceChildren(wrap);
  renderTimeline(flow, svgEl);
}
async function select(id) {
  state.selectedId = id;
  for (const r of el.rows.children) {
    const on = r.dataset.id === id;
    r.classList.toggle("selected", on);
    r.setAttribute("aria-selected", String(on));
  }
  let ev = state.events.get(id);
  try {
    const res = await fetch(`/api/entries/${encodeURIComponent(id)}`);
    if (res.ok) { ev = await res.json(); state.events.set(id, ev); }
  } catch { /* use cached */ }
  if (!ev) return;
  el.detailEmpty.hidden = true;
  el.detail.hidden = false;
  const req = ev.request || {};
  el.detailTitle.textContent = `${req.method || ""} ${req.path || ""}`.trim() || ev.id;
  const s = nsPod(ev.src), d = nsPod(ev.dst);
  const status = ev.response ? ev.response.status : 0;
  el.detailMeta.replaceChildren(
    h("span", { text: `${s.ns}/${s.name}` }),
    h("span", { class: "arrow", text: "→" }),
    h("span", { text: `${d.ns}/${d.name}` }),
    h("span", { class: statusClass(status), text: status ? "  " + status : "" }),
    h("span", { class: "meta-dur", text: ev.durationMs != null ? Math.round(ev.durationMs) + " ms" : "" }),
  );
  renderDetailTab();
}

// ---------- clipboard + toast ----------
let toastTimer = null;
function showToast(msg) {
  el.toast.textContent = msg;
  el.toast.hidden = false;
  requestAnimationFrame(() => el.toast.classList.add("show"));
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.toast.classList.remove("show"), 1400);
}
async function copyText(text) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      const ta = h("textarea"); ta.value = text; document.body.append(ta);
      ta.select(); document.execCommand("copy"); ta.remove();
    }
    showToast("Copied");
  } catch { showToast("Copy failed"); }
}

// ---------- stats ----------
async function refreshStats() {
  if (state.paused) return; // frozen while paused so the counter matches the view
  try {
    const r = await fetch("/api/stats");
    if (!r.ok) return;
    const s = await r.json();
    el.stats.replaceChildren(
      h("span", { class: "stat-n", text: String(s.count ?? 0) }), document.createTextNode(" calls held"), h("br"),
      h("span", { class: "stat-n", text: String(s.nodes ?? 0) }), document.createTextNode(" agent nodes"), h("br"),
      h("span", { class: "stat-n", text: (s.rps ?? 0).toFixed(1) }), document.createTextNode(" req/s"),
    );
    const nl = document.getElementById("nav-live-n"); if (nl) nl.textContent = s.count ? String(s.count) : "";
  } catch { /* ignore */ }
}

// ---------- websocket ----------
// scheduleReconnect debounces reconnection so multiple triggers (onclose +
// watchdog + onerror firing together) don't open several sockets at once.
function scheduleReconnect() {
  if (state.wsReconnecting) return;
  state.wsReconnecting = true;
  setTimeout(() => { state.wsReconnecting = false; connectWS(); }, 2000);
}
function setConn(cls, label) {
  el.conn.className = "conn " + cls;
  el.connLabel.textContent = label;
}
function connectWS() {
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  let ws;
  try { ws = new WebSocket(`${proto}//${location.host}/api/ws`); }
  catch { setConn("closed", "reconnecting"); scheduleReconnect(); return; }
  setConn("connecting", "connecting");
  state.ws = ws;
  state.wsLastMsg = Date.now();

  const cleanup = () => { if (state.wsWatch) { clearInterval(state.wsWatch); state.wsWatch = null; } };
  const reconnect = () => { cleanup(); try { ws.close(); } catch { /* ignore */ } setConn("closed", "reconnecting"); scheduleReconnect(); };

  ws.onopen = () => {
    setConn("open", "live");
    state.wsLastMsg = Date.now();
    // Watchdog: a kubectl port-forward / proxy can drop a WS silently (half-open),
    // leaving onclose unfired and the UI stuck. If no frame arrives for 35s, send
    // a ping; if still silent by 45s, force a reconnect. Server pings every 30s,
    // so a healthy link is never idle this long.
    cleanup();
    state.wsWatch = setInterval(() => {
      const idle = Date.now() - state.wsLastMsg;
      if (idle > 45000) { reconnect(); return; }
      if (idle > 35000 && ws.readyState === WebSocket.OPEN) {
        try { ws.send("ping"); } catch { reconnect(); }
      }
    }, 5000);
  };
  ws.onclose = () => { cleanup(); setConn("closed", "reconnecting"); scheduleReconnect(); };
  ws.onerror = () => reconnect();
  ws.onmessage = (msg) => {
    state.wsLastMsg = Date.now();
    let ev; try { ev = JSON.parse(msg.data); } catch { return; }
    if (state.paused) {
      state.pending.push(ev);
      el.buffered.hidden = false;
      el.bufferedN.textContent = String(state.pending.length);
      return;
    }
    const isNew = addEvent(ev);
    if (state.histMode) return; // keep the historical view stable; ring stays fresh underneath
    if (isNew) prependEvent(ev);
    else renderList();
  };
}

// ---------- theme ----------
function applyTheme(mode) {
  if (mode === "light" || mode === "dark") document.documentElement.setAttribute("data-theme", mode);
  else document.documentElement.removeAttribute("data-theme");
  try { localStorage.setItem("kubetape-theme", mode); } catch { /* ignore */ }
  el.themeIcon.textContent = mode === "light" ? "◐" : "◑";
}
function effectiveTheme() {
  const cur = document.documentElement.getAttribute("data-theme");
  if (cur) return cur;
  return window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}
el.themeToggle.addEventListener("click", () => applyTheme(effectiveTheme() === "dark" ? "light" : "dark"));

// ---------- service map ----------
async function fetchMap() {
  try {
    const r = await fetch("/api/map");
    if (!r.ok) return;
    renderMap(await r.json());
  } catch { /* ignore */ }
}

function edgeColor(e) {
  const ratio = e.count ? (e.errors || 0) / e.count : 0;
  if (ratio >= 0.2) return "var(--red)";
  if (ratio > 0) return "var(--amber)";
  return "var(--live)";
}

// Force-directed service map (Datadog-style): circular nodes with a health
// ring, curved directed edges whose width scales with call volume, laid out by
// a lightweight spring simulation. Positions persist in state.mapPos so the
// graph is stable across the 3s refresh and draggable.
function renderMap(data) {
  const allNodes = (data && data.nodes) || [];
  const allEdges = (data && data.edges) || [];
  const s = el.mapSvg;

  populateFocusOptions(allNodes);

  // Focus mode: keep only the selected service + its direct neighbours, and the
  // edges touching it (its ingress + egress). Empty focus = whole graph.
  let rawNodes = allNodes, edges = allEdges;
  if (state.mapFocus) {
    edges = allEdges.filter(e => e.from === state.mapFocus || e.to === state.mapFocus);
    const keep = new Set([state.mapFocus]);
    edges.forEach(e => { keep.add(e.from); keep.add(e.to); });
    rawNodes = allNodes.filter(n => keep.has(n.id));
  }

  if (!rawNodes.length) {
    el.mapEmpty.hidden = false;
    s.replaceChildren();
    if (state.sim) { cancelAnimationFrame(state.sim); state.sim = null; }
    return;
  }
  el.mapEmpty.hidden = true;

  const W = 1400, H = 900, R = 34;
  // degree = total calls in/out, drives node size
  const deg = new Map(rawNodes.map(n => [n.id, 0]));
  edges.forEach(e => {
    deg.set(e.from, (deg.get(e.from) || 0) + e.count);
    deg.set(e.to, (deg.get(e.to) || 0) + e.count);
  });
  const maxDeg = Math.max(1, ...deg.values());
  const maxEdge = Math.max(1, ...edges.map(e => e.count));

  // error ratio per node (worst of its edges) -> health ring color
  const err = new Map(rawNodes.map(n => [n.id, 0]));
  edges.forEach(e => {
    const r = e.count ? (e.errors || 0) / e.count : 0;
    err.set(e.to, Math.max(err.get(e.to) || 0, r));
    err.set(e.from, Math.max(err.get(e.from) || 0, r));
  });

  // Layered layout, left to right: callers with no inbound edges sit in the
  // first column, each service one column right of the deepest caller that
  // reaches it. Deterministic (same graph => same picture, no simulation), so
  // the 3s refresh only changes numbers and colours. Positions are recomputed
  // only when the set of nodes/edges changes; a dragged node stays where it
  // was put (state.mapPos) until the graph shape changes.
  const sig = rawNodes.map(n => n.id).sort().join("|") + "#" + edges.map(e => e.from + ">" + e.to).sort().join("|") + "#" + (state.mapFocus || "");
  const nmap = state.nodeObjs || (state.nodeObjs = new Map());
  if (sig !== state._mapSig) {
    state._mapSig = sig;
    nmap.clear();
    const ids = rawNodes.map(n => n.id);
    const idSet = new Set(ids);
    const out = new Map(ids.map(id => [id, []]));
    const indeg = new Map(ids.map(id => [id, 0]));
    for (const e of edges) {
      if (e.from === e.to || !idSet.has(e.from) || !idSet.has(e.to)) continue;
      out.get(e.from).push(e.to);
      indeg.set(e.to, indeg.get(e.to) + 1);
    }
    // longest-path layering (Kahn); nodes on cycles get the layer of their first discovery
    const layer = new Map();
    const q = ids.filter(id => indeg.get(id) === 0).sort();
    q.forEach(id => layer.set(id, 0));
    const seen = new Set(q);
    while (q.length) {
      const u = q.shift();
      for (const v of out.get(u)) {
        layer.set(v, Math.max(layer.get(v) || 0, layer.get(u) + 1));
        indeg.set(v, indeg.get(v) - 1);
        if (indeg.get(v) === 0 && !seen.has(v)) { seen.add(v); q.push(v); }
      }
    }
    ids.forEach(id => { if (!layer.has(id)) layer.set(id, 0); }); // pure cycles
    const cols = new Map();
    for (const id of ids) { const l = layer.get(id); if (!cols.has(l)) cols.set(l, []); cols.get(l).push(id); }
    // order rows by the average row of their callers, so edges run mostly straight
    const rowOf = new Map();
    const L = [...cols.keys()].sort((a, b) => a - b);
    for (const l of L) {
      const list = cols.get(l);
      if (l === 0) list.sort();
      else list.sort((a, b) => {
        const av = (id) => { const c = edges.filter(e => e.to === id && layer.get(e.from) < l); return c.length ? c.reduce((t, e) => t + (rowOf.get(e.from) || 0), 0) / c.length : 1e9; };
        return av(a) - av(b) || a.localeCompare(b);
      });
      list.forEach((id, i) => rowOf.set(id, i));
    }
    const COLW = 260, ROWH = 120, PADX = 120, PADY = 90;
    const maxRows = Math.max(...L.map(l => cols.get(l).length));
    const totalH = Math.max(1, maxRows - 1) * ROWH;
    for (const l of L) {
      const list = cols.get(l);
      const offset = (totalH - (list.length - 1) * ROWH) / 2; // centre short columns vertically
      list.forEach((id, i) => {
        const n = rawNodes.find(x => x.id === id);
        const saved = state.mapPos.get(id);
        nmap.set(id, { id, ns: n.namespace, pod: n.pod || n.id,
          x: saved ? saved.x : PADX + l * COLW, y: saved ? saved.y : PADY + offset + i * ROWH, pinned: !!saved });
      });
    }
  }
  const nodes = [];
  for (const n of rawNodes) {
    const o = nmap.get(n.id); if (!o) continue;
    o.ns = n.namespace; o.pod = n.pod || n.id;
    o.r = R * (0.62 + 0.55 * Math.sqrt((deg.get(n.id) || 1) / maxDeg));
    o.err = err.get(n.id) || 0;
    nodes.push(o);
  }
  const byId = nmap;

  // in/out call totals per node (for tooltips + hover adjacency)
  const inC = new Map(), outC = new Map(), adj = new Map();
  nodes.forEach(n => adj.set(n.id, new Set()));
  edges.forEach(e => {
    outC.set(e.from, (outC.get(e.from) || 0) + e.count);
    inC.set(e.to, (inC.get(e.to) || 0) + e.count);
    if (adj.has(e.from)) adj.get(e.from).add(e.to);
    if (adj.has(e.to)) adj.get(e.to).add(e.from);
  });
  nodes.forEach(n => { n.inC = inC.get(n.id) || 0; n.outC = outC.get(n.id) || 0; });
  state._adj = adj;

  if (state.sim) { cancelAnimationFrame(state.sim); state.sim = null; }
  paintMap(nodes, edges, byId, maxEdge);
  if (!state.dragNode) fitView(nodes);
}

// populateFocusOptions keeps the focus <select> in sync with the current nodes,
// only rebuilding when the set changes so it doesn't reset the user's choice.
function populateFocusOptions(nodes) {
  const ids = nodes.map(n => n.id).sort();
  const sig = ids.join("|");
  if (sig === state._focusSig) return;
  state._focusSig = sig;
  const cur = state.mapFocus;
  const frag = document.createDocumentFragment();
  frag.append(h("option", { value: "", text: "All services" }));
  for (const n of nodes.slice().sort((a, b) => a.id.localeCompare(b.id))) {
    frag.append(h("option", { value: n.id, text: n.id }));
  }
  el.mapFocus.replaceChildren(frag);
  el.mapFocus.value = cur;                 // preserve selection across refresh
  if (el.mapFocus.value !== cur) {          // focused node vanished
    state.mapFocus = "";
  }
}

function nodeRingColor(ratio) {
  if (ratio >= 0.2) return "var(--red)";
  if (ratio > 0) return "var(--amber)";
  return "var(--live)";
}

function shortLabel(pod) {
  return pod.length > 22 ? pod.slice(0, 20) + "…" : pod;
}

// fitView zooms the SVG viewBox to the bounding box of the laid-out nodes plus
// padding, so the whole graph is always framed (no nodes flung off-canvas).
function fitView(nodes) {
  if (!nodes.length) return;
  let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
  for (const n of nodes) {
    const pad = n.r + 30;
    minX = Math.min(minX, n.x - pad); minY = Math.min(minY, n.y - pad);
    maxX = Math.max(maxX, n.x + pad); maxY = Math.max(maxY, n.y + pad);
  }
  const w = Math.max(40, maxX - minX), hh = Math.max(40, maxY - minY);
  el.mapSvg.setAttribute("viewBox", `${minX.toFixed(1)} ${minY.toFixed(1)} ${w.toFixed(1)} ${hh.toFixed(1)}`);
}

// paintMap draws the current simulation state into the SVG.
function paintMap(nodes, edges, byId, maxEdge) {
  const s = el.mapSvg;
  state._lastMap = { nodes, edges, byId, maxEdge };
  const kids = [];
  const defs = svg("defs", {});
  const marker = svg("marker", { id: "kmarker", viewBox: "0 0 10 10", refX: "9", refY: "5", markerWidth: "7", markerHeight: "7", markerUnits: "userSpaceOnUse", orient: "auto-start-reverse" });
  // neutral concrete arrowhead colour (svg() resolves var(--dim) to a real color
  // so the marker is never an invisible/black fallback)
  marker.append(svg("path", { d: "M0,0 L10,5 L0,10 z", fill: "var(--dim)" }));
  defs.append(marker);
  kids.push(defs);

  const edgeEls = [];
  const nodeEls = new Map();

  // edges (under nodes): a visible coloured curve + a fat transparent hit path
  for (const e of edges) {
    if (e.from === e.to) continue; // skip self-loops (intra-workload chatter)
    const a = byId.get(e.from), b = byId.get(e.to);
    if (!a || !b) continue;
    const dx = b.x - a.x, dy = b.y - a.y;
    const dist = Math.sqrt(dx * dx + dy * dy) || 1;
    const ux = dx / dist, uy = dy / dist;
    // trim endpoints to the circle rims (dst leaves room for the arrowhead)
    const x1 = a.x + ux * a.r, y1 = a.y + uy * a.r;
    const x2 = b.x - ux * (b.r + 8), y2 = b.y - uy * (b.r + 8);
    // Directional curve: bend always to the RIGHT of travel direction, so a
    // reverse edge (b→a) bows the opposite way and the two never overlap. Bend
    // scales with edge length (short edges stay near-straight) and is capped.
    const bow = Math.min(46, dist * 0.16);
    const cx = (x1 + x2) / 2 - uy * bow, cy = (y1 + y2) / 2 + ux * bow;
    const mx = 0.25 * x1 + 0.5 * cx + 0.25 * x2;
    const my = 0.25 * y1 + 0.5 * cy + 0.25 * y2;
    const d = `M${x1},${y1} Q${cx},${cy} ${x2},${y2}`;
    const w = 2 + 5 * (e.count / maxEdge); // stroke width scales with call volume
    const col = edgeColor(e);
    const full = `${e.from} → ${e.to}`;
    const grp = svg("g", { class: "map-edge" });
    grp.append(svg("title", {}, `${full}\n${e.count} calls · p95 ${fmtMs(e.p95Ms != null ? e.p95Ms : e.p50Ms)}${e.errors ? " · " + e.errors + " errors" : ""}`));
    const line = svg("path", {
      class: "edge-line", d, fill: "none", stroke: col, "stroke-width": w.toFixed(2),
      "marker-end": "url(#kmarker)", opacity: "0.9", "stroke-linecap": "round",
    });
    const hit = svg("path", { class: "edge-hit", d, fill: "none", stroke: "transparent", "stroke-width": Math.max(12, w + 8) });
    hit.style.cursor = "pointer";
    const onClick = () => {
      state.filters = [{ field: "src", value: e.from.split("/").pop() }, { field: "dst", value: e.to.split("/").pop() }];
      syncFilterInput(); renderChips(); switchTab("live"); renderList();
    };
    hit.addEventListener("click", onClick);
    grp.addEventListener("mouseenter", () => hoverNode(e.from, [e.from, e.to]));
    grp.addEventListener("mouseleave", clearHover);
    grp.append(hit, line);
    // Only label SIGNIFICANT edges (top call volume) so the graph isn't buried
    // in text — every edge's full stats are still on hover via <title>. When a
    // service is focused, always label its edges.
    // Edge stats live in a pill at the curve's midpoint. Shown for the edges
    // that carry most of the traffic (or all edges when a service is focused);
    // every edge shows its pill while hovered, so nothing is unreachable.
    const significant = (e.count / maxEdge) >= 0.5 || state.mapFocus;
    const p95 = e.p95Ms != null ? e.p95Ms : e.p50Ms;
    const txt = `${e.count} calls · ${fmtMs(p95)}`;
    const pill = svg("g", { class: "map-edge-label" + (significant ? "" : " onhover") });
    const pw = txt.length * 6.2 + 14;
    pill.append(svg("rect", { x: (mx - pw / 2).toFixed(1), y: (my - 10).toFixed(1), width: pw.toFixed(1), height: "20", rx: "10", fill: "var(--panel)", stroke: "var(--line-2)", "stroke-width": "1" }));
    pill.append(svg("text", { x: mx.toFixed(1), y: (my + 4).toFixed(1), "text-anchor": "middle", fill: "var(--dim)" }, txt));
    grp.append(pill);
    edgeEls.push({ el: grp, line, from: e.from, to: e.to });
    kids.push(grp);
  }

  // nodes
  for (const n of nodes) {
    const g = svg("g", { transform: `translate(${n.x},${n.y})`, class: "map-node" });
    g.style.cursor = "grab";
    g.append(svg("title", {}, `${n.id}\nin ${n.inC || 0} · out ${n.outC || 0} calls`));
    // health ring — colour by worst incident error ratio
    g.append(svg("circle", { r: n.r + 3, fill: "none", stroke: nodeRingColor(n.err), "stroke-width": "3", opacity: "0.95" }));
    g.append(svg("circle", { class: "node-body", r: n.r, fill: "var(--panel)", stroke: "var(--line)", "stroke-width": "1.5" }));
    g.append(svg("text", { y: 4, "text-anchor": "middle", class: "map-node-pod", fill: "var(--ink)" }, shortLabel(n.pod)));
    if (n.ns && n.ns !== n.pod) {
      g.append(svg("text", { y: n.r + 16, "text-anchor": "middle", class: "map-node-ns", fill: "var(--dim)" }, n.ns));
    }
    g.addEventListener("mouseenter", (ev) => {
      const neigh = [n.id, ...(state._adj && state._adj.get(n.id) ? state._adj.get(n.id) : [])];
      hoverNode(n.id, neigh);
      showMapTip(ev, `${n.id}\nin ${n.inC || 0} · out ${n.outC || 0} calls`);
    });
    g.addEventListener("mousemove", (ev) => moveMapTip(ev));
    g.addEventListener("mouseleave", () => { clearHover(); hideMapTip(); });
    attachNodeDrag(g, n);
    nodeEls.set(n.id, g);
    kids.push(g);
  }
  s.replaceChildren(...kids);
  state._mapEls = { edgeEls, nodeEls };
}

// hoverNode dims everything not in the highlighted set; clearHover restores.
function hoverNode(centerId, keepIds) {
  const m = state._mapEls;
  if (!m) return;
  const keep = new Set(keepIds);
  m.nodeEls.forEach((g, id) => g.classList.toggle("dim", !keep.has(id)));
  for (const e of m.edgeEls) {
    const on = e.from === centerId || e.to === centerId ||
      (keep.has(e.from) && keep.has(e.to));
    e.el.classList.toggle("dim", !on);
    e.el.classList.toggle("hot", on);
  }
}
function clearHover() {
  const m = state._mapEls;
  if (!m) return;
  m.nodeEls.forEach(g => g.classList.remove("dim"));
  m.edgeEls.forEach(e => { e.el.classList.remove("dim", "hot"); });
}
function showMapTip(ev, text) {
  if (!el.mapTip) return;
  el.mapTip.textContent = text;
  el.mapTip.hidden = false;
  moveMapTip(ev);
}
function moveMapTip(ev) {
  if (!el.mapTip || el.mapTip.hidden) return;
  el.mapTip.style.left = (ev.clientX + 12) + "px";
  el.mapTip.style.top = (ev.clientY + 12) + "px";
}
function hideMapTip() { if (el.mapTip) el.mapTip.hidden = true; }

function attachNodeDrag(g, n) {
  g.addEventListener("mousedown", (e) => {
    state.dragNode = n; g.style.cursor = "grabbing"; e.preventDefault();
    if (state.sim) { cancelAnimationFrame(state.sim); state.sim = null; }
  });
}

// global drag handlers (bound once)
if (!state.mapDragBound) {
  state.mapDragBound = true;
  window.addEventListener("mousemove", (e) => {
    if (!state.dragNode) return;
    const pt = svgPoint(e);
    state.dragNode.x = pt.x; state.dragNode.y = pt.y;
    state.mapPos.set(state.dragNode.id, { x: pt.x, y: pt.y });
    // repaint quickly during drag
    if (state._lastMap) paintMap(state._lastMap.nodes, state._lastMap.edges, state._lastMap.byId, state._lastMap.maxEdge);
  });
  window.addEventListener("mouseup", () => {
    if (state.dragNode) { state.dragNode.pinned = true; state.dragNode = null; }
  });
}

function svgPoint(e) {
  const svgEl = el.mapSvg;
  const pt = svgEl.createSVGPoint();
  pt.x = e.clientX; pt.y = e.clientY;
  const m = svgEl.getScreenCTM();
  return m ? pt.matrixTransform(m.inverse()) : { x: e.clientX, y: e.clientY };
}


// ---------- packet flows ----------
// A stable key per flow so selection survives the 3s refresh.
function flowKey(f) {
  const s = f.src || {}, d = f.dst || {};
  return `${f.node || ""}|${s.ip}:${s.port}|${d.ip}:${d.port}`;
}
function flowEndpoint(e) {
  e = e || {};
  if (e.pod) return { ns: e.namespace || "-", name: e.pod + (e.port ? ":" + e.port : "") };
  if (e.ip) return { ns: "external", name: e.port ? `${e.ip}:${e.port}` : e.ip };
  return { ns: "-", name: "unknown" };
}
// human-readable byte count
function fmtBytes(n) {
  if (n == null || isNaN(n)) return "0 B";
  if (n < 1024) return n + " B";
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + " KB";
  if (n < 1024 * 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + " MB";
  return (n / (1024 * 1024 * 1024)).toFixed(1) + " GB";
}
// float ms RTT: <1ms -> "X µs", <1000ms -> "X.X ms", else "X.XX s"
function fmtRtt(ms) {
  if (ms == null || isNaN(ms) || ms <= 0) return "—";
  if (ms < 1) return Math.round(ms * 1000) + " µs";
  if (ms < 1000) return ms.toFixed(ms < 10 ? 2 : 1) + " ms";
  return (ms / 1000).toFixed(2) + " s";
}
// ns offset -> ns / µs / ms
function fmtOffset(ns) {
  if (ns == null || isNaN(ns)) return "0 ns";
  if (ns < 1000) return ns + " ns";
  if (ns < 1e6) return (ns / 1000).toFixed(1) + " µs";
  if (ns < 1e9) return (ns / 1e6).toFixed(2) + " ms";
  return (ns / 1e9).toFixed(2) + " s";
}
// state -> {label, class}. RST or incomplete (never completed handshake) => bad.
function flowStateInfo(f) {
  const st = f.state || "NEW";
  const rst = (f.timeline || []).some(t => t.label === "RST");
  if (rst) return { label: "RST", cls: "pk-bad" };
  if (st === "ESTABLISHED") return { label: "ESTABLISHED", cls: "pk-ok" };
  if (st === "CLOSED") return { label: f.complete ? "CLOSED" : "CLOSED*", cls: "pk-dim" };
  if (st === "NEW" || st === "SYN_SENT") return { label: st, cls: "pk-warn" };
  return { label: st, cls: "pk-dim" };
}

async function fetchFlows() {
  try {
    const r = await fetch("/api/flows");
    if (!r.ok) return;
    const data = await r.json();
    state.flows = (data && data.flows) || [];
    renderFlowList();
  } catch { /* ignore */ }
}

function flowRowNode(f) {
  const key = flowKey(f);
  const s = flowEndpoint(f.src), d = flowEndpoint(f.dst);
  const si = flowStateInfo(f);
  const title = `${s.ns}/${s.name}  →  ${d.ns}/${d.name}`;
  const row = h("div", { class: "row pk-row", role: "option", "data-key": key, "aria-selected": String(key === state.flowKey) });
  row.append(
    h("span", { class: "pk-c-flow", title },
      h("span", { class: "fl-ns", text: s.ns + "/" }), document.createTextNode(s.name),
      h("span", { class: "fl-arrow", text: "→" }),
      h("span", { class: "fl-ns", text: d.ns + "/" }), document.createTextNode(d.name)),
    h("span", { class: "pk-c-state " + si.cls, text: si.label }),
    h("span", { class: "pk-c-rtt tabular", text: fmtRtt(f.handshakeMs) }),
    h("span", { class: "pk-c-pkts tabular", text: f.packets != null ? String(f.packets) : "—" }),
    h("span", { class: "pk-c-bytes tabular", title: "client→server / server→client" },
      fmtBytes(f.bytesClientToServer) + " / " + fmtBytes(f.bytesServerToClient)),
  );
  if (key === state.flowKey) row.classList.add("selected");
  row.addEventListener("click", () => selectFlow(key));
  return row;
}
function flowMatches(f) {
  const q = (state.flowFilter || "").toLowerCase();
  if (!q) return true;
  const s = f.src || {}, d = f.dst || {};
  const hay = [
    s.namespace, s.pod, s.ip, d.namespace, d.pod, d.ip, f.state,
  ].filter(Boolean).join(" ").toLowerCase();
  return hay.includes(q);
}
function renderFlowList() {
  const frag = document.createDocumentFragment();
  let shown = 0;
  for (const f of state.flows) {
    if (!flowMatches(f)) continue;
    frag.append(flowRowNode(f)); shown++;
  }
  el.flowRows.replaceChildren(frag);
  el.flowEmpty.hidden = shown > 0 || state.flows.length === 0;
  // keep the detail pane in sync if the selected flow refreshed
  const cur = state.flows.find(f => flowKey(f) === state.flowKey);
  if (cur) renderFlowDetail(cur);
}
function selectFlow(key) {
  state.flowKey = key;
  for (const r of el.flowRows.children) {
    const on = r.dataset.key === key;
    r.classList.toggle("selected", on);
    r.setAttribute("aria-selected", String(on));
  }
  const f = state.flows.find(x => flowKey(x) === key);
  if (f) renderFlowDetail(f);
}

// color per timeline step: handshake (SYN/SYN,ACK/ACK) blue, DATA cyan,
// FIN amber, RST red.
function stepColor(label) {
  if (label === "DATA") return "var(--cyan)";
  if (label === "RST") return "var(--red)";
  if (label === "FIN") return "var(--amber)";
  return "var(--blue)"; // SYN, SYN,ACK, ACK
}
function renderFlowDetail(f) {
  el.flowDetailEmpty.hidden = true;
  el.flowDetail.hidden = false;
  const s = flowEndpoint(f.src), d = flowEndpoint(f.dst);
  const si = flowStateInfo(f);
  el.flowDetailTitle.textContent = `${s.ns}/${s.name} → ${d.ns}/${d.name}`;
  el.flowDetailMeta.replaceChildren(
    h("span", { class: "pk-c-state " + si.cls, text: si.label }),
    h("span", { class: "meta-dur", text: (f.packets != null ? f.packets + " pkts" : "") }),
    h("span", { text: fmtBytes(f.bytesClientToServer) + " ↑ / " + fmtBytes(f.bytesServerToClient) + " ↓" }),
    h("span", { text: f.node ? "node " + f.node : "" }),
  );
  // prominent RTT cards
  el.flowRttCards.replaceChildren(...rttCards(f));
  renderTimeline(f, el.flowSvg);
}

// rttCards builds the handshake + server-accept RTT cards for a flow, reused by
// both the Packets detail pane and the call-detail Network tab.
function rttCards(f) {
  const card = (label, val) => h("div", { class: "pk-rtt-card" },
    h("div", { class: "pk-rtt-v tabular", text: val }),
    h("div", { class: "pk-rtt-k", text: label }));
  return [
    card("handshake RTT (SYN → ACK)", fmtRtt(f.handshakeMs)),
    card("server accept (SYN → SYN,ACK)", fmtRtt(f.acceptMs)),
  ];
}

// renderTimeline draws a horizontal sequence diagram: two vertical lanes
// (client left, server right); each timeline entry is an arrow whose x is
// proportional to its offsetNs. Direction: egress = client→server (src is the
// client), ingress = server→client.
function renderTimeline(f, svgEl) {
  const steps = (f.timeline || []);
  if (!steps.length) {
    svgEl.replaceChildren(svg("text", {
      x: 20, y: 30, fill: "var(--dim)", class: "pk-tl-note",
    }, "No packet timeline for this flow."));
    svgEl.setAttribute("viewBox", "0 0 600 60");
    return;
  }
  const laneL = 120, laneR = 480, top = 44, minGap = 40, span = 22;
  const maxOff = Math.max(1, ...steps.map(t => t.offsetNs || 0));
  // y position proportional to offsetNs, but enforce a minimum gap so
  // near-simultaneous packets and their labels don't overlap.
  const ys = [];
  let prev = top - minGap;
  steps.forEach((t, i) => {
    let y = top + ((t.offsetNs || 0) / maxOff) * (steps.length * span);
    if (y < prev + minGap) y = prev + minGap;
    prev = y; ys.push(y);
  });
  const H = (ys.length ? ys[ys.length - 1] : top) + 34;
  const W = 600;
  const kids = [];

  // arrowhead markers (one per direction so they point the right way)
  const defs = svg("defs", {});
  for (const [id, col] of [["pk-arrow-b", "var(--blue)"], ["pk-arrow-c", "var(--cyan)"],
                           ["pk-arrow-a", "var(--amber)"], ["pk-arrow-r", "var(--red)"]]) {
    const m = svg("marker", { id, viewBox: "0 0 10 10", refX: "9", refY: "5",
      markerWidth: "7", markerHeight: "7", markerUnits: "userSpaceOnUse", orient: "auto-start-reverse" });
    m.append(svg("path", { d: "M0,0 L10,5 L0,10 z", fill: col }));
    defs.append(m);
  }
  kids.push(defs);
  const markerFor = (label) => label === "DATA" ? "url(#pk-arrow-c)"
    : label === "RST" ? "url(#pk-arrow-r)" : label === "FIN" ? "url(#pk-arrow-a)" : "url(#pk-arrow-b)";

  // lane lines + headers
  kids.push(svg("line", { x1: laneL, y1: top - 20, x2: laneL, y2: H - 16, stroke: "var(--line-2)", "stroke-width": "1.5" }));
  kids.push(svg("line", { x1: laneR, y1: top - 20, x2: laneR, y2: H - 16, stroke: "var(--line-2)", "stroke-width": "1.5" }));
  const s = flowEndpoint(f.src), d = flowEndpoint(f.dst);
  kids.push(svg("text", { x: laneL, y: top - 26, "text-anchor": "middle", fill: "var(--ink)", class: "pk-tl-lane" }, "client · " + s.name));
  kids.push(svg("text", { x: laneR, y: top - 26, "text-anchor": "middle", fill: "var(--ink)", class: "pk-tl-lane" }, "server · " + d.name));

  steps.forEach((t, i) => {
    const y = ys[i];
    const c2s = t.direction === "egress"; // src is the client
    const x1 = c2s ? laneL : laneR;
    const x2 = c2s ? laneR : laneL;
    const col = stepColor(t.label);
    kids.push(svg("line", {
      x1, y1: y, x2, y2: y, stroke: col, "stroke-width": t.label === "DATA" ? "2.5" : "2",
      "marker-end": markerFor(t.label), "stroke-dasharray": t.label === "DATA" ? "6 3" : null,
    }));
    // packet label above the arrow
    const midX = (laneL + laneR) / 2;
    const lbl = t.label + (t.bytes ? "  ·  " + fmtBytes(t.bytes) : "");
    kids.push(svg("text", { x: midX, y: y - 6, "text-anchor": "middle", fill: col, class: "pk-tl-pkt" }, lbl));
    // offset time at the left edge + endpoint dot
    kids.push(svg("text", { x: 8, y: y + 4, fill: "var(--dim)", class: "pk-tl-off" }, fmtOffset(t.offsetNs || 0)));
    kids.push(svg("circle", { cx: x1, cy: y, r: "3", fill: col }));
  });

  svgEl.setAttribute("viewBox", `0 0 ${W} ${H}`);
  svgEl.setAttribute("height", H);
  svgEl.replaceChildren(...kids);
}

// ---------- tabs ----------
function switchTab(tab) {
  state.tab = tab;
  const live = tab === "live", map = tab === "map", packets = tab === "packets", journeys = tab === "journeys";
  // per-view header + the Live-only filter/history controls
  const heads = {
    live: ["Live traffic", "Every captured call as it happens. Click one for its request and response."],
    map: ["Service map", "Who calls whom, laid out left to right from the edge inward. Edge width is call volume; colour is error ratio."],
    packets: ["Packets", "TCP connections and handshakes from the packet engine."],
    journeys: ["Journeys", "Requests grouped by their journey header, with the hops they caused. Replay any of them."],
  }[tab] || ["", ""];
  const vt = document.getElementById("view-title"), vs = document.getElementById("view-sub"), lc = document.getElementById("live-controls");
  if (vt) vt.textContent = heads[0];
  if (vs) vs.textContent = heads[1];
  if (lc) lc.hidden = !live;
  el.tabJourneys.classList.toggle("active", journeys);
  el.tabJourneys.setAttribute("aria-selected", String(journeys));
  el.journeysPane.hidden = !journeys;
  if (state.jrTimer) { clearInterval(state.jrTimer); state.jrTimer = null; }
  if (journeys) { fetchJourneys(); state.jrTimer = setInterval(fetchJourneys, 3000); }
  el.tabLive.classList.toggle("active", live);
  el.tabMap.classList.toggle("active", map);
  el.tabPackets.classList.toggle("active", packets);
  el.tabLive.setAttribute("aria-selected", String(live));
  el.tabMap.setAttribute("aria-selected", String(map));
  el.tabPackets.setAttribute("aria-selected", String(packets));
  el.split.hidden = !live;
  el.mapPane.hidden = !map;
  el.packetsPane.hidden = !packets;
  if (state.mapTimer) { clearInterval(state.mapTimer); state.mapTimer = null; }
  if (state.flowTimer) { clearInterval(state.flowTimer); state.flowTimer = null; }
  if (map) { fetchMap(); state.mapTimer = setInterval(fetchMap, 3000); }
  if (packets) { fetchFlows(); state.flowTimer = setInterval(fetchFlows, 3000); }
}

// ---------- controls wiring ----------
el.filter.addEventListener("input", () => {
  state.filters = parseFilter(el.filter.value);
  renderChips();
  renderList();
});
el.filterClear.addEventListener("click", () => {
  state.filters = [];
  el.filter.value = "";
  renderChips();
  renderList();
});
el.pause.addEventListener("click", () => {
  state.paused = !state.paused;
  el.pauseLabel.textContent = state.paused ? "Resume" : "Pause";
  el.pause.classList.toggle("paused", state.paused);
  el.pause.setAttribute("aria-pressed", String(state.paused));
  if (!state.paused && state.pending.length) {
    // drain buffered events newest-last so order stays correct
    for (const ev of state.pending) { if (addEvent(ev)) { /* added */ } }
    state.pending = [];
    el.buffered.hidden = true;
    renderList();
  }
});
el.tabLive.addEventListener("click", () => { history.replaceState(null, "", "#live"); switchTab("live"); });
el.tabMap.addEventListener("click", () => { history.replaceState(null, "", "#map"); switchTab("map"); });

// Packets list filter
if (el.flowFilter) el.flowFilter.addEventListener("input", () => {
  state.flowFilter = el.flowFilter.value.trim();
  el.flowFilterClear.hidden = !state.flowFilter;
  renderFlowList();
});
if (el.flowFilterClear) el.flowFilterClear.addEventListener("click", () => {
  state.flowFilter = ""; el.flowFilter.value = ""; el.flowFilterClear.hidden = true; renderFlowList();
});
el.tabPackets.addEventListener("click", () => { history.replaceState(null, "", "#packets"); switchTab("packets"); });

// history / time-range filter bar wiring (fix 8)
if (el.histApply) el.histApply.addEventListener("click", runHistoryQuery);
if (el.histLive) el.histLive.addEventListener("click", goLive);
if (el.histRange) el.histRange.addEventListener("change", () => {
  el.histDaterange.hidden = el.histRange.value !== "range";
});
for (const inp of [el.histSrc, el.histDst, el.histFrom, el.histTo]) {
  if (inp) inp.addEventListener("keydown", (e) => { if (e.key === "Enter") runHistoryQuery(); });
}

// map focus dropdown: restrict the graph to one service + its neighbours
el.mapFocus.addEventListener("change", () => {
  state.mapFocus = el.mapFocus.value;
  el.mapFocusClear.hidden = !state.mapFocus;
  state.nodeObjs = new Map();   // reset layout so the focused subgraph re-centres
  fetchMap();
});
el.mapFocusClear.addEventListener("click", () => {
  state.mapFocus = "";
  el.mapFocus.value = "";
  el.mapFocusClear.hidden = true;
  state.nodeObjs = new Map();
  fetchMap();
});

// detail Overview/Request/Response tabs
el.detailTabs.addEventListener("click", (e) => {
  const btn = e.target.closest("[data-tab]");
  if (!btn) return;
  state.detailTab = btn.dataset.tab;
  renderDetailTab();
});

// ---------- history / time-range query (fix 8/9) ----------
// Queries /api/entries with src/dst/time params and renders the returned
// history instead of the live ring. Surfaces which store answered (live vs
// clickhouse) and warns when ClickHouse is unavailable for a time query.
async function runHistoryQuery() {
  const params = new URLSearchParams();
  const range = el.histRange ? el.histRange.value : "";
  let hasTimeQuery = false;
  if (range === "range") {
    // absolute start/end from the datetime-local pickers -> RFC3339 (UTC).
    const from = el.histFrom.value, to = el.histTo.value;
    if (from) { params.set("since", new Date(from).toISOString()); hasTimeQuery = true; }
    if (to) { params.set("until", new Date(to).toISOString()); hasTimeQuery = true; }
  } else if (range) {
    params.set("since", range); hasTimeQuery = true;
  }
  // If the user clicks Query with filters but no time range, default to last 24h
  // so "Query" always searches persisted history (ClickHouse), never just the
  // live 500-row ring — otherwise it silently returns the same live data.
  if (!hasTimeQuery) {
    params.set("since", "24h"); hasTimeQuery = true;
    if (el.histRange) el.histRange.value = "24h";
  }
  const src = (el.histSrc.value || "").trim();
  const dst = (el.histDst.value || "").trim();
  if (src) params.set("src", src);
  if (dst) params.set("dst", dst);
  // Also fold in the top filter bar so method:/status:/path:/ns: (and a bare
  // token, treated as a status if numeric else path) apply to the history query
  // — the two filter systems act as one.
  for (const f of state.filters) {
    if (f.field === "method" || f.field === "status" || f.field === "path" || f.field === "ns") {
      params.set(f.field, f.value);
    } else if (f.field === "src") { params.set("src", f.value); }
    else if (f.field === "dst") { params.set("dst", f.value); }
    else if (!f.field) { // bare token: number -> status, else -> path
      if (/^\d{3}$/.test(f.value)) params.set("status", f.value);
      else params.set("path", f.value);
    }
  }
  params.set("limit", "500");
  try {
    const r = await fetch("/api/entries?" + params.toString());
    if (!r.ok) return;
    const data = await r.json();
    const entries = (data && data.entries) || [];
    state.histOrder = [];
    for (const ev of entries) {
      if (ev && ev.id) { state.events.set(ev.id, ev); state.histOrder.push(ev.id); }
    }
    state.histMode = true;
    el.histLive.hidden = false;
    const source = (data && data.source) || "live";
    el.histSource.hidden = false;
    el.histSource.textContent = "source: " + source;
    el.histSource.className = "hist-source " + (source === "clickhouse" ? "src-ch" : "src-live");
    // If a time query still answered from "live", ClickHouse isn't wired up.
    el.chBanner.hidden = !(hasTimeQuery && source !== "clickhouse");
    renderList();
  } catch { /* ignore */ }
}
function goLive() {
  state.histMode = false;
  state.histOrder = [];
  if (el.histLive) el.histLive.hidden = true;
  if (el.histSource) el.histSource.hidden = true;
  renderList();
}

// ---------- initial load ----------
async function loadInitial() {
  try {
    const r = await fetch("/api/entries");
    if (!r.ok) return;
    const data = await r.json();
    const entries = (data && data.entries) || [];
    // entries are newest-first; add in reverse so newest ends up on top
    for (let i = entries.length - 1; i >= 0; i--) addEvent(entries[i]);
    renderList();
  } catch { /* hub may be empty */ }
}

// ---------- boot ----------
(function boot() {
  const saved = (() => { try { return localStorage.getItem("kubetape-theme"); } catch { return null; } })();
  applyTheme(saved || "");
  el.themeIcon.textContent = effectiveTheme() === "light" ? "◐" : "◑";
  setInterval(() => { state.now = Date.now(); }, 1000);
  loadInitial();
  refreshStats();
  setInterval(refreshStats, 3000);
  connectWS();
})();

// ================= Journeys tab =================
// Calls grouped by the hub on a request header (KUBETAPE_JOURNEY_HEADERS).
// List on the left, ordered steps + waterfall + per-call detail on the right.
Object.assign(el, {
  tabJourneys: document.getElementById("tab-journeys"),
  journeysPane: document.getElementById("journeys-pane"),
  jrRows: document.getElementById("jr-rows"),
  jrEmpty: document.getElementById("jr-empty"),
  jrFilter: document.getElementById("jr-filter"),
  jrRange: document.getElementById("jr-range"),
  jrHeader: document.getElementById("jr-header"),
  jrDetail: document.getElementById("jr-detail"),
  jrDetailEmpty: document.getElementById("jr-detail-empty"),
  jrDetailTitle: document.getElementById("jr-detail-title"),
  jrDetailMeta: document.getElementById("jr-detail-meta"),
  jrChain: document.getElementById("jr-chain"),
  jrSteps: document.getElementById("jr-steps"),
  jrStepDetail: document.getElementById("jr-step-detail"),
  jrStepTitle: document.getElementById("jr-step-title"),
  jrStepTabs: document.getElementById("jr-step-tabs"),
  jrPanelOverview: document.getElementById("jr-panel-overview"),
  jrPanelRequest: document.getElementById("jr-panel-request"),
  jrPanelResponse: document.getElementById("jr-panel-response"),
  jrExpJson: document.getElementById("jr-exp-json"),
});
Object.assign(state, {
  jrList: [], jrSelected: null, jrDetail: null, jrStepSel: null, jrStepTab: "overview",
  jrTimer: null, jrFilter: "", jrRange: "", jrHeaders: [],
});

async function fetchJourneys() {
  try {
    const q = state.jrRange ? "?since=" + encodeURIComponent(state.jrRange) : "";
    const r = await fetch("/api/journeys" + q);
    if (!r.ok) throw new Error(r.status);
    const data = await r.json();
    state.jrList = data.journeys || [];
    state.jrHeaders = data.headers || [];
    const nj = document.getElementById("nav-jr-n"); if (nj) nj.textContent = state.jrList.length ? String(state.jrList.length) : "";
    el.jrHeader.replaceChildren(document.createTextNode("header: "), h("b", { text: state.jrHeaders.join(", ") || "—" }));
    renderJourneyList();
    if (state.jrSelected && state.tab === "journeys") fetchJourneyDetail(state.jrSelected, true);
  } catch (e) { /* hub unreachable; WS status already shows it */ }
}

function chainNodes(services, cls) {
  const out = [];
  (services || []).forEach((s, i) => {
    if (i) out.push(h("span", { class: "arrow", text: "→" }));
    out.push(h("span", { class: cls, text: s }));
  });
  return out;
}

function renderJourneyList() {
  const f = state.jrFilter.toLowerCase();
  const rows = state.jrList.filter(j => !f || j.id.toLowerCase().includes(f) || (j.services || []).some(s => s.toLowerCase().includes(f)));
  const frag = document.createDocumentFragment();
  for (const j of rows) {
    const row = h("div", { class: "jr-row" + (j.id === state.jrSelected ? " selected" : ""), role: "option", "data-id": j.id, "aria-selected": String(j.id === state.jrSelected) });
    const steps = h("span", { class: "jr-c-steps tabular" }, document.createTextNode(String(j.steps)));
    if (j.errors) steps.append(h("span", { class: "err", text: " ·" + j.errors + "×5xx" }));
    row.append(
      h("span", { class: "jr-c-id", title: j.id, text: j.id }),
      steps,
      h("span", { class: "jr-c-chain", title: (j.services || []).join(" → ") }, ...chainNodes(j.services, "")),
      h("span", { class: "jr-c-span tabular", text: j.spanMs != null ? Math.round(j.spanMs) : "" }),
      h("span", { class: "jr-c-time tabular", title: j.lastTs || "", text: relTime(j.lastTs) }),
    );
    row.addEventListener("click", () => selectJourney(j.id));
    frag.append(row);
  }
  el.jrRows.replaceChildren(frag);
  el.jrEmpty.hidden = rows.length > 0;
}

function selectJourney(id, keepStep) {
  state.jrSelected = id;
  if (location.hash !== "#journeys/" + encodeURIComponent(id)) history.replaceState(null, "", "#journeys/" + encodeURIComponent(id));
  if (!keepStep) state.jrStepSel = null;
  renderJourneyList();
  fetchJourneyDetail(id, false);
}

async function fetchJourneyDetail(id, refresh) {
  try {
    const r = await fetch("/api/journeys/" + encodeURIComponent(id));
    if (!r.ok) throw new Error(r.status);
    const d = await r.json();
    if (state.jrSelected !== id) return; // selection moved on
    if (refresh && state.jrDetail && state.jrDetail.steps.length === d.steps.length) return; // nothing new
    state.jrDetail = d;
    renderJourneyDetail();
  } catch (e) { /* keep the last good detail */ }
}

function renderJourneyDetail() {
  const d = state.jrDetail;
  el.jrDetailEmpty.hidden = !!d;
  el.jrDetail.hidden = !d;
  if (!d) return;
  el.jrDetailTitle.textContent = d.id;
  const meta = el.jrDetailMeta;
  meta.replaceChildren(
    h("b", { text: String(d.steps.length) }), document.createTextNode(" steps · "),
    h("b", { text: String(d.tagged) }), document.createTextNode(" carried the header · "),
    h("b", { text: String(d.threaded || 0) }), document.createTextNode(" linked by thread · "),
    h("b", { text: String(d.contained) }), document.createTextNode(" attributed by timing"),
  );
  if (d.unattributed) meta.append(document.createTextNode(" · "), h("span", { class: "jr-unattr", text: d.unattributed + " overlapping calls left unattributed" }));
  meta.append(document.createTextNode(" · span " + Math.round(d.spanMs) + " ms · header " + (d.header || "?")));
  el.jrChain.replaceChildren(...chainNodes(d.services, "node"));
  el.jrExpJson.href = "/api/journeys/" + encodeURIComponent(d.id) + "/export";
  // Replay target defaults to where the recording was sent. A user-typed value
  // for THIS journey is kept; switching journeys re-derives it.
  if (el.jrReplayTarget && state.rpTargetFor !== d.id) {
    el.jrReplayTarget.value = d.replayTarget || "";
    el.jrReplayTarget.placeholder = d.replayTarget ? "" : "https://host or http://svc.ns.svc.cluster.local:8080";
    state.rpTargetFor = d.id;
    const hint = document.getElementById("jr-replay-target-hint");
    if (hint) hint.textContent = d.replayTarget ? "from the recording; change it to replay elsewhere" : "the recording carried no Host header, so a target is needed";
  }
  renderJourneySteps();
  renderJourneyStepDetail();
}

function renderJourneySteps() {
  const d = state.jrDetail;
  const total = Math.max(1, ...d.steps.map(s => s.offsetMs + (s.event.durationMs || 0)));
  const frag = document.createDocumentFragment();
  for (const s of d.steps) {
    const ev = s.event, req = ev.request || {}, status = ev.response ? ev.response.status : 0;
    const contained = s.attribution === "containment" || s.attribution === "thread";
    const row = h("div", { class: "jr-step" + (contained ? " contained" : "") + (s.seq === state.jrStepSel ? " selected" : ""), role: "option", "aria-selected": String(s.seq === state.jrStepSel) });
    const bar = h("div", { class: "jr-bar", title: `+${s.offsetMs.toFixed(1)} ms, ${Math.round(ev.durationMs || 0)} ms` });
    const width = Math.max(0.8, ((ev.durationMs || 0) / total) * 100);
    const left = Math.min((s.offsetMs / total) * 100, 100 - width); // keep the last bar inside the track
    bar.append(h("i", { class: (status >= 500 ? "err " : "") + (contained ? "contained" : ""), style: `left:${left}%;width:${width}%` }));
    row.append(
      h("span", { class: "seq", text: String(s.seq) }),
      h("span", { class: "c-method " + methodClass(req.method), text: req.method || "—" }),
      h("span", { class: "path", title: req.path || "" },
        ...(contained ? [h("span", { class: "depth", text: "↳ " })] : []), h("bdi", null, req.path || "—")),
      h("span", { class: "c-status " + statusClass(status), text: status ? String(status) : "—" }),
      h("span", { class: "c-dur tabular", text: ev.durationMs != null ? Math.round(ev.durationMs) : "" }),
      h("span", { class: "hop", title: s.caller + " → " + s.service + (contained ? ` (inside step ${s.parentSeq})` : "") },
        document.createTextNode(s.caller.replace(/^.*\//, "") + " → "), h("b", { text: s.service.replace(/^.*\//, "") })),
    );
    row.append(bar);
    row.addEventListener("click", () => { state.jrStepSel = s.seq; renderJourneySteps(); renderJourneyStepDetail(); });
    frag.append(row);
  }
  el.jrSteps.replaceChildren(frag);
}

function renderJourneyStepDetail() {
  const d = state.jrDetail;
  const s = d && d.steps.find(x => x.seq === state.jrStepSel);
  el.jrStepDetail.hidden = !s;
  if (!s) return;
  const ev = s.event, req = ev.request || {};
  el.jrStepTitle.textContent = `#${s.seq}  ${req.method || ""} ${req.path || ""}  ·  ${s.caller} → ${s.service}` +
    (s.attribution === "containment" ? `  ·  attributed by timing to step ${s.parentSeq}`
      : s.attribution === "thread" ? `  ·  linked by thread to step ${s.parentSeq}` : "  ·  carried the header");
  for (const b of el.jrStepTabs.children) {
    const on = b.dataset.tab === state.jrStepTab;
    b.classList.toggle("active", on); b.setAttribute("aria-selected", String(on));
  }
  el.jrPanelOverview.hidden = state.jrStepTab !== "overview";
  el.jrPanelRequest.hidden = state.jrStepTab !== "request";
  el.jrPanelResponse.hidden = state.jrStepTab !== "response";
  if (state.jrStepTab === "overview") el.jrPanelOverview.replaceChildren(renderOverview(ev));
  else if (state.jrStepTab === "request") el.jrPanelRequest.replaceChildren(bodyBlock(ev.request, "req"));
  else el.jrPanelResponse.replaceChildren(bodyBlock(ev.response, "resp"));
}

// wiring
el.tabJourneys.addEventListener("click", () => switchTab("journeys"));
el.jrFilter.addEventListener("input", () => { state.jrFilter = el.jrFilter.value.trim(); renderJourneyList(); });
el.jrRange.addEventListener("change", () => { state.jrRange = el.jrRange.value; fetchJourneys(); });
el.jrStepTabs.addEventListener("click", (e) => {
  const b = e.target.closest(".dtab"); if (!b) return;
  state.jrStepTab = b.dataset.tab; renderJourneyStepDetail();
});

// Deep links: #journeys opens the tab, #journeys/<id> selects that journey,
// #journeys/<id>/<seq> also opens one step.
function routeFromHash() {
  const simple = /^#(live|map|packets)$/.exec(location.hash || "");
  if (simple) { switchTab(simple[1]); return; }
  const m = /^#journeys(?:\/([^/]+))?(?:\/(\d+|replay))?$/.exec(location.hash || "");
  if (!m) return;
  switchTab("journeys");
  if (m[1]) {
    state.jrStepSel = m[2] && m[2] !== "replay" ? Number(m[2]) : null;
    selectJourney(decodeURIComponent(m[1]), true);
    if (m[2] === "replay" && typeof openReplayPanel === "function") openReplayPanel(true);
  }
}
window.addEventListener("hashchange", routeFromHash);

// ================= Replay =================
// Re-send a journey's client-driven steps at a target from the hub, chaining
// ids and diffing responses. Runs are polled until they finish.
Object.assign(el, {
  jrReplayToggle: document.getElementById("jr-replay-toggle"),
  jrReplay: document.getElementById("jr-replay"),
  jrReplayTarget: document.getElementById("jr-replay-target"),
  jrReplayHeaders: document.getElementById("jr-replay-headers"),
  jrReplayScope: document.getElementById("jr-replay-scope"),
  jrReplayRun: document.getElementById("jr-replay-run"),
  jrReplayRuns: document.getElementById("jr-replay-runs"),
  jrReplayResult: document.getElementById("jr-replay-result"),
});
Object.assign(state, { rpOpen: false, rpRuns: [], rpSelected: null, rpRun: null, rpTimer: null, rpOpenStep: null });


function parseHeaderOverrides(text) {
  const out = {};
  for (const part of (text || "").split(";")) {
    const i = part.indexOf(":");
    if (i > 0) out[part.slice(0, i).trim()] = part.slice(i + 1).trim();
  }
  return out;
}

async function fetchReplayRuns() {
  if (!state.jrSelected) return;
  try {
    const r = await fetch("/api/journeys/" + encodeURIComponent(state.jrSelected) + "/replays");
    state.rpRuns = (await r.json()).replays || [];
    renderReplayRuns();
  } catch (e) { /* ignore */ }
}

function renderReplayRuns() {
  const frag = document.createDocumentFragment();
  if (!state.rpRuns.length) frag.append(h("span", { class: "jr-replay-note", text: "No replays of this journey yet." }));
  for (const r of state.rpRuns) {
    const b = h("button", { type: "button", class: "jr-run " + r.status + (r.id === state.rpSelected ? " selected" : ""),
      title: `${r.target}\nstarted ${r.startedAt}`, text: `${r.id} · ${r.status}${r.status === "running" ? "" : ` ${r.passed}/${r.passed + r.failed}`} · ${relTime(r.startedAt)}` });
    b.addEventListener("click", () => selectReplayRun(r.id));
    frag.append(b);
  }
  el.jrReplayRuns.replaceChildren(frag);
}

async function selectReplayRun(id) {
  state.rpSelected = id; state.rpOpenStep = null;
  renderReplayRuns();
  await pollReplayRun();
}

async function pollReplayRun() {
  if (state.rpTimer) { clearTimeout(state.rpTimer); state.rpTimer = null; }
  if (!state.rpSelected) return;
  try {
    const r = await fetch("/api/replays/" + encodeURIComponent(state.rpSelected));
    if (!r.ok) throw new Error(r.status);
    state.rpRun = await r.json();
  } catch (e) { return; }
  renderReplayResult();
  if (state.rpRun.status === "running") state.rpTimer = setTimeout(pollReplayRun, 1000);
  else fetchReplayRuns();
}

function renderReplayResult() {
  const run = state.rpRun;
  el.jrReplayResult.hidden = !run;
  if (!run) return;
  const head = h("div", { class: "jr-rr-head" },
    h("span", { class: "st " + run.status, text: run.status.toUpperCase() }),
    h("span", { text: `${run.passed} passed · ${run.failed} failed · ${run.steps.length} sent` }),
    h("span", { class: "hop", text: run.target }),
    h("span", { class: "hop", title: "Replayed requests carry this journey id; open it to compare hop by hop", text: "recorded as " }),
    h("a", { href: "#journeys/" + encodeURIComponent(run.tag), class: "jr-c-id", text: run.tag }));
  const rows = [head];
  for (const s of run.steps) {
    const codes = h("span", { class: "codes" }, document.createTextNode(String(s.statusRecorded || "—") + " → "),
      s.statusGot && s.statusGot !== s.statusRecorded ? h("b", { text: String(s.statusGot) }) : document.createTextNode(String(s.statusGot || "—")));
    const row = h("div", { class: "jr-rr-step", role: "button" },
      h("span", { class: "mark " + (s.pass ? "ok" : "bad"), text: s.pass ? "✓" : "✗" }),
      h("span", { class: "c-method " + methodClass(s.method), text: s.method }),
      h("span", { class: "path", title: s.sentPath, text: s.sentPath }),
      codes,
      h("span", { class: "c-dur tabular", text: s.latencyMs != null ? Math.round(s.latencyMs) + " ms" : "" }),
      h("span", { class: "chained", title: (s.chained || []).join("\n"), text: s.error ? s.error : (s.chained || []).join(", ") }));
    row.addEventListener("click", () => { state.rpOpenStep = state.rpOpenStep === s.seq ? null : s.seq; renderReplayResult(); });
    rows.push(row);
    if (state.rpOpenStep === s.seq) {
      const lines = (s.diffs && s.diffs.length) ? s.diffs.join("\n") : (s.error ? s.error : "no differences (noisy fields and chained ids excused)");
      rows.push(h("pre", { class: "jr-rr-diffs" + ((s.diffs && s.diffs.length) || s.error ? "" : " empty"), text: lines + (s.body ? "\n\n— live response —\n" + s.body.slice(0, 2000) : "") }));
    }
  }
  el.jrReplayResult.replaceChildren(...rows);
}

async function startReplay() {
  const target = el.jrReplayTarget.value.trim();
  if (!state.jrSelected) return;
  el.jrReplayRun.disabled = true;
  try {
    const r = await fetch("/api/journeys/" + encodeURIComponent(state.jrSelected) + "/replay", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ target, scope: el.jrReplayScope.value, headers: parseHeaderOverrides(el.jrReplayHeaders.value) }),
    });
    if (!r.ok) { const msg = await r.text(); el.jrReplayResult.hidden = false; el.jrReplayResult.replaceChildren(h("div", { class: "jr-rr-head" }, h("span", { class: "st failed", text: "ERROR" }), h("span", { text: msg.trim() }))); return; }
    const run = await r.json();
    state.rpSelected = run.id; state.rpOpenStep = null;
    await fetchReplayRuns();
    await pollReplayRun();
  } finally { el.jrReplayRun.disabled = false; }
}

// openReplayPanel(true) also selects the most recent run, for deep links (#journeys/<id>/replay).
async function openReplayPanel(selectLatest) {
  state.rpOpen = true;
  el.jrReplay.hidden = false;
  el.jrReplayToggle.setAttribute("aria-expanded", "true");
  await fetchReplayRuns();
  if (selectLatest && state.rpRuns.length && !state.rpSelected) selectReplayRun(state.rpRuns[0].id);
}
el.jrReplayToggle.addEventListener("click", () => {
  if (state.rpOpen) { state.rpOpen = false; el.jrReplay.hidden = true; el.jrReplayToggle.setAttribute("aria-expanded", "false"); return; }
  openReplayPanel(false);
});
el.jrReplayRun.addEventListener("click", startReplay);
el.jrReplayTarget.addEventListener("keydown", (e) => { if (e.key === "Enter") startReplay(); });

// changing journey resets the replay panel state
const _selectJourneyForReplay = selectJourney;
selectJourney = function (id, keepStep) {
  state.rpSelected = null; state.rpRun = null; state.rpOpenStep = null;
  if (state.rpTimer) { clearTimeout(state.rpTimer); state.rpTimer = null; }
  el.jrReplayResult.hidden = true;
  _selectJourneyForReplay(id, keepStep);
  if (state.rpOpen) fetchReplayRuns();
};

// Route once everything above (journeys + replay panels) is wired.
routeFromHash();
