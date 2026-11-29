// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// The traffic map draws the call graph of /api/echo: this browser, the pod that
// answered and every backend below it. Every echo sends a packet along each call.
// While an echo is on its way the map shows that it waits, and before the first
// answer it sketches this browser and the pod that served the page. The
// browser's call shows the time spent outside the pod when the answer tells it.

import { $, el, request, setText, still, TIMEOUT_MS } from "./helpers.js";

const ECHO_POLL_MS = 10000;
// An echo in flight for WAIT_NOTE_MS shows that the map waits, updated every
// WAIT_TICK_MS, or every WAIT_STILL_TICK_MS with reduced motion.
const WAIT_NOTE_MS = 1000;
const WAIT_TICK_MS = 100;
const WAIT_STILL_TICK_MS = 1000;
// Packets cross a call in CROSSING_MS, or in SLOW_CROSSING_MS when its own
// latency reaches SLOW_MS. A trip longer than TRIP_MS is sped up as a whole.
// The browser's call shows its network time from SLOW_MS.
// A call answered with an error turns back after TURN_MS.
const SLOW_MS = 100;
const CROSSING_MS = 400;
const SLOW_CROSSING_MS = 900;
const TRIP_MS = 3000;
const TURN_MS = 120;
const GLIDE_MS = 600;
const PULSE_MS = 150;

// Geometry in pixels. A map narrower than WIDE, or too narrow for the depth of
// the graph, is drawn as a list.
const WIDE = 640;
// Columns leave room on the left for the client's label and on the right for
// the labels beside the last column's leaves.
const COLUMN = { min: 150, max: 280, left: 80, right: 160 };
const ROW = { min: 112, max: 160, margin: 32 };
// A list is drawn at scale, at most width wide. indent shrinks towards
// minIndent to leave labels pixels beside the deepest hop.
const LIST = {
  scale: 0.8,
  width: 520,
  left: 34,
  top: 52,
  row: 100,
  indent: 40,
  minIndent: 12,
  labels: 200,
  corner: 12,
};
const RADIUS = { client: 22, pod: 26, backend: 18 };
const CORE = { pod: 7, backend: 5.5 };
const HALO = 10;
const DOT = { out: 4.5, back: 3.5, burst: 3 };
// A call that got no answer breaks off BURST_AT of the way, or BURST_BEFORE
// pixels short of its hop in a list, where siblings share a stem.
const BURST_AT = 0.6;
const BURST_BEFORE = 30;
// A packet waiting for the answer parks PARK_PAST pixels past the middle of
// the browser's call, clear of its time, and short of the pod's halo.
const PARK_PAST = 36;
// Wide hops sit LIFT above the middle of their row, which centres them with
// their labels. Labels start NAME_GAP under a hop or LABEL_GAP beside it, LINE
// apart. Times ride TIME_DY above their curves.
const LIFT = 22;
const NAME_GAP = 30;
const LABEL_GAP = 14;
const LINE = 19;
const TIME_DY = -9;
// The network time sits NETWORK_DY under the browser's call or, in a list, a
// NETWORK_LINE under its time, where the pod's line leaves it NETWORK_ROOM.
const NETWORK_DY = 17;
const NETWORK_LINE = 15;
const NETWORK_ROOM = 100;
// Labels stop EDGE short of the right edge. On wide screens, labels under a hop
// keep clear of the times between columns and labels beside a leaf keep clear
// of the next column. In a list, names leave TIME_ROOM for the times.
const EDGE = 4;
const CLEAR_OF_TIMES = 80;
const CLEAR_BESIDE_LEAF = 24;
const TIME_ROOM = 64;
// Labels shrink down to MIN_FONT before they are cut.
const MIN_FONT = 16;

const SVG = "http://www.w3.org/2000/svg";
const map = $(".map");
const summary = $(".map-sum");
const currents = $(".currents");
const canvas = $(".currents svg");
const callList = $(".map-calls");
const status = $(".map-status");

function svgEl(tag, attrs, parent) {
  const node = document.createElementNS(SVG, tag);
  setAttrs(node, attrs);
  if (parent) parent.append(node);
  return node;
}

function setAttrs(node, attrs) {
  for (const [name, value] of Object.entries(attrs))
    node.setAttribute(name, value);
}

function ease(k) {
  return k < 0.5 ? 2 * k * k : 1 - (-2 * k + 2) ** 2 / 2;
}

// Milliseconds as "8.5 ms" below ten, "12 ms" below a second, "1.20 s" above.
function millis(ms) {
  if (!(ms >= 0)) return "";
  if (ms < 9.95) return `${ms.toFixed(1)} ms`;
  if (ms < 999.5) return `${Math.round(ms)} ms`;
  return `${(ms / 1000).toFixed(2)} s`;
}

// A Go HTTP client error without its leading method and URL.
function detail(error) {
  return error.replace(/^[A-Za-z]+ "[^"]*": /, "");
}

// The last step of a call's error, without Go's note in parentheses:
// "connection refused", "context deadline exceeded", or "HTTP 503" for an
// error status.
function reason(error) {
  return detail(error)
    .split(": ")
    .at(-1)
    .replace(/ \([^)]*\)$/, "")
    .replace(/^response status code (\d+)$/, "HTTP $1");
}

// Matches <workload>-<ReplicaSet hash>-<suffix>, the last two in the alphabet
// Kubernetes generates names from: "nowcast-7b9d5c8f4-k2xvq" is pod k2xvq of
// nowcast.
const podName =
  /^(.+)-[bcdfghjklmnpqrstvwxz2456789]{6,10}-([bcdfghjklmnpqrstvwxz2456789]{5})$/;

// The line under a hop's name: the pod suffix, or the whole host name unless
// it repeats the hop's name. The client shows its device.
function podLabel(hop) {
  if (hop.kind === "client") return hop.pod;
  const m = podName.exec(hop.pod);
  if (m) return `pod ${m[2]}`;
  return hop.pod === hop.name ? "" : hop.pod;
}

// The browser and device, from the client hints where available and the user
// agent otherwise. Safari is matched last, as the other browsers claim it too.
const viewer = (() => {
  const ua = navigator.userAgent;
  const hints = navigator.userAgentData;
  const brands = (hints?.brands || []).map((b) => b.brand);
  const browser =
    ["Microsoft Edge", "Opera", "Brave", "Google Chrome", "Chromium"].find(
      (b) => brands.includes(b),
    ) ||
    [
      [/Edg[/]|EdgiOS[/]/, "Microsoft Edge"],
      [/OPR[/]/, "Opera"],
      [/Firefox[/]|FxiOS[/]/, "Firefox"],
      [/Chrome[/]|CriOS[/]/, "Chrome"],
      [/Safari[/]/, "Safari"],
    ].find(([pattern]) => pattern.test(ua))?.[1] ||
    "Browser";
  const device =
    [
      [/iPhone/, "iPhone"],
      [/iPad/, "iPad"],
      [/Android/, "Android"],
      [/CrOS/, "ChromeOS"],
      [/Mac OS X/, "macOS"],
      [/Windows/, "Windows"],
      [/Linux/, "Linux"],
    ].find(([pattern]) => pattern.test(ua))?.[1] ||
    hints?.platform ||
    "";
  return {
    // Lower-case initial, like the service names beside it.
    browser: browser
      .replace(/^(Google|Microsoft) /, "")
      .replace(/^./, (c) => c.toLowerCase()),
    device,
    mobile: Boolean(hints?.mobile) || /Mobi|iPhone|iPad|Android/.test(ua),
  };
})();

// The part of a round trip spent outside the pod: the round trip minus the dur
// of the app entry of Server-Timing, a header proxies may add entries to.
// Undefined without the entry or when its time does not fit in the round trip,
// so a pod older than the header gets no guess.
function networkTime(header, rtt) {
  for (const entry of (header || "").split(",")) {
    const [name, ...params] = entry.split(";").map((part) => part.trim());
    if (name !== "app") continue;
    const dur = parseFloat(
      params.find((param) => /^dur=/i.test(param))?.replace(/^dur="?/i, ""),
    );
    return dur >= 0 && dur <= rtt ? rtt - dur : undefined;
  }
}

// "3.00 s network" for a network time that reaches SLOW_MS, else nothing.
function networkNote(ms) {
  return ms >= SLOW_MS ? `${millis(ms)} network` : "";
}

// Posts an echo and resolves to the answer, with the round trip this browser
// measured and its network time if known, and its call graph. A pod without
// backends, or older than the call graph, answers without one and is drawn
// alone. A malformed graph rejects.
function postEcho() {
  const started = performance.now();
  return request(
    "/api/echo",
    {
      method: "POST",
      headers: {
        "Content-Type": "application/json; charset=UTF-8",
        "X-APP": String(Math.random()),
      },
      body: JSON.stringify({ random: Math.random() }),
    },
    TIMEOUT_MS,
  )
    .then((res) => {
      const rtt = performance.now() - started;
      const hostname = res.headers.get("X-Hostname") || "";
      const network = networkTime(res.headers.get("Server-Timing"), rtt);
      const alone = { hostname, backends: [], rtt, network };
      if (res.status !== 200) return alone;
      return res.json().then((body) => {
        if (body?.backends === undefined || Array.isArray(body)) return alone;
        return {
          hostname: String(body.hostname || hostname),
          backends: body.backends,
          rtt,
          network,
        };
      });
    })
    .then((answer) => ({ answer, graph: callGraph(answer) }));
}

// Builds the hops of an echo: the client, the pod that answered and the calls
// below it. A hop's key is the path of calls to it, each named by its URL and
// its index among its caller's calls to that URL, so a sibling with another URL
// can come or go without changing it. slot orders the hops across the graph:
// leaves count up, callers sit midway between their first and last call.
// Throws on a malformed answer.
function callGraph(answer) {
  const list = [];
  let leaves = 0;
  const add = (hop, parent, calls, name) => {
    if (!Array.isArray(calls)) throw new Error("unexpected response");
    hop.parent = parent;
    hop.depth = parent.depth + 1;
    hop.key = `${parent.key}/${name}`;
    list.push(hop);
    const before = new Map();
    hop.children = calls.map((call) => {
      if (typeof call?.url !== "string") throw new Error("unexpected response");
      const n = before.get(call.url) || 0;
      before.set(call.url, n + 1);
      return add(
        {
          kind: "backend",
          name: service(call.url),
          url: call.url,
          pod: String(call.hostname || ""),
          status: call.status,
          ms: parseFloat(call.duration) * 1000,
          error: String(call.error || ""),
        },
        hop,
        call.error ? [] : call.backends || [],
        `${call.url}#${n}`,
      );
    });
    nameApart(hop.children);
    hop.slot = hop.children.length
      ? (hop.children[0].slot + hop.children.at(-1).slot) / 2
      : leaves++;
    return hop;
  };
  const client = {
    kind: "client",
    name: viewer.browser,
    pod: viewer.device,
    error: "",
    depth: 0,
    key: "client",
  };
  const m = podName.exec(answer.hostname);
  const pod = add(
    {
      kind: "pod",
      name: m ? m[1] : answer.hostname || "podinfo",
      pod: answer.hostname,
      status: 200,
      ms: answer.rtt,
      network: answer.network,
      error: "",
    },
    client,
    answer.backends,
    "pod",
  );
  client.children = [pod];
  client.slot = pod.slot;
  list.unshift(client);
  return {
    list,
    leaves,
    depth: Math.max(...list.map((hop) => hop.depth)),
  };
}

// Names a backend by its host name without the Kubernetes service suffix, or
// by its URL when that has no host name.
function service(url) {
  try {
    const { hostname } = new URL(url);
    return (
      hostname.replace(/\.svc(\.cluster\.local)?$/, "") || url || "unnamed"
    );
  } catch {
    return url || "unnamed";
  }
}

// Tells apart siblings that share a name: by host when those differ, like
// localhost:9898 and localhost:9899, else by path, else by number, like "radar"
// and "radar 2".
function nameApart(siblings) {
  const groups = new Map();
  for (const hop of siblings)
    groups.set(hop.name, [...(groups.get(hop.name) || []), hop]);
  for (const group of groups.values()) {
    if (group.length < 2) continue;
    const parts = (pick) =>
      group.map((hop) => {
        try {
          return pick(new URL(hop.url));
        } catch {
          return "";
        }
      });
    const apart = (names) =>
      names.every(Boolean) && new Set(names).size === group.length;
    const hosts = parts((u) => u.host);
    const paths = parts((u) => u.pathname);
    const names = apart(hosts)
      ? hosts
      : apart(paths)
        ? paths
        : group.map((hop, i) => (i ? `${hop.name} ${i + 1}` : hop.name));
    group.forEach((hop, i) => {
      hop.name = names[i];
    });
  }
}

function keysOf(graph) {
  return graph.list.map((hop) => hop.key).join("|");
}

function tally(graph) {
  const calls = graph.list.filter((hop) => hop.kind === "backend");
  return { calls: calls.length, failed: calls.filter((h) => h.error).length };
}

// The size the layout depends on. A list depends on the width alone, so a
// summary that wraps to two lines does not redraw it.
function mapSize() {
  const w = currents.clientWidth;
  return w < WIDE ? `${w}` : `${w}x${currents.clientHeight}`;
}

// The length of the edge fade set in podinfo.css.
const FADE = parseFloat(getComputedStyle(currents).getPropertyValue("--fade"));

// A drawing that scrolls is FADE taller, so its end clears the bottom fade.
function scrollHeight(content) {
  return content > currents.clientHeight ? content + FADE : content;
}

// Places the hops and returns the layout. A map at least WIDE with room for a
// column per depth reads left to right, the graph centred. Any other is a
// list, one hop per row, indented by depth.
function layoutMap(graph) {
  const w = currents.clientWidth;
  const h = currents.clientHeight;
  const size = mapSize();
  const room = w - COLUMN.left - COLUMN.right;
  const across = graph.depth * COLUMN.min <= room;
  if (w >= WIDE && across) {
    const column = Math.min(COLUMN.max, room / Math.max(1, graph.depth));
    const row = Math.max(
      ROW.min,
      Math.min(ROW.max, (h - ROW.margin) / graph.leaves),
    );
    const content = row * graph.leaves + ROW.margin;
    const height = Math.max(h, content);
    const left = COLUMN.left + (room - column * graph.depth) / 2;
    const top = (height - row * graph.leaves) / 2;
    for (const hop of graph.list) {
      hop.x = left + hop.depth * column;
      hop.y = top + (hop.slot + 0.5) * row - LIFT;
    }
    return { wide: true, scale: 1, column, right: w, width: w, height, size };
  }
  const span = Math.min(w / LIST.scale, LIST.width);
  const left = (w / LIST.scale - span) / 2;
  const indent = Math.min(
    LIST.indent,
    Math.max(
      LIST.minIndent,
      (span - LIST.left - LIST.labels) / Math.max(1, graph.depth),
    ),
  );
  let row = 0;
  const walk = (hop) => {
    hop.x = left + LIST.left + hop.depth * indent;
    hop.y = LIST.top + row++ * LIST.row;
    hop.children.forEach(walk);
  };
  walk(graph.list[0]);
  const content = row * LIST.row * LIST.scale;
  return {
    wide: false,
    scale: LIST.scale,
    column: 0,
    right: left + span,
    width: w,
    height: scrollHeight(content),
    content,
    size,
  };
}

// On wide screens a call curves from its caller to its hop. In a list it runs
// down the caller's stem, shared with its siblings, and rounds the corner into
// its hop.
function curve(a, b, wide) {
  if (wide) {
    const mx = (a.x + b.x) / 2;
    return `M${a.x} ${a.y}C${mx} ${a.y} ${mx} ${b.y} ${b.x} ${b.y}`;
  }
  const r = Math.min(LIST.corner, b.x - a.x, b.y - a.y);
  return `M${a.x} ${a.y}V${b.y - r}Q${a.x} ${b.y} ${a.x + r} ${b.y}H${b.x}`;
}

// The elements of each hop, by key. A hop is drawn around its own centre and
// placed with a transform, so it can glide while its calls are rerouted.
const drawing = new Map();
let layout = null;
let layers = null;
let drawn = null;
let callIds = 0;

// Sizes the drawing to fit all the given layouts, which share a scale.
function sizeMap(...layouts) {
  const width = Math.max(...layouts.map((l) => l.width));
  const height = Math.max(...layouts.map((l) => l.height));
  const { scale } = layouts[0];
  setAttrs(canvas, {
    width,
    height,
    viewBox: `0 0 ${width / scale} ${height / scale}`,
  });
  markScroll();
}

// Marks a map that overflows, for the edge fades, and makes it a tab stop so
// keyboards can scroll it. When it stops overflowing, its focus moves to the map.
function markScroll() {
  const scrolls = currents.scrollHeight > currents.clientHeight;
  currents.classList.toggle("scrolls", scrolls);
  currents.classList.toggle("scrolled", scrolls && currents.scrollTop > 0);
  if (scrolls) {
    currents.tabIndex = 0;
    currents.setAttribute("role", "group");
    currents.setAttribute("aria-label", "Traffic map, scrollable");
    return;
  }
  if (document.activeElement === currents) map.focus({ preventScroll: true });
  for (const name of ["tabindex", "role", "aria-label"])
    currents.removeAttribute(name);
}

currents.addEventListener(
  "scroll",
  () => currents.classList.toggle("scrolled", currents.scrollTop > 0),
  { passive: true },
);

// Draws the graph from scratch: on the first echo, a new map size or a switch
// between wide and list. Keeps the scroll position unless the width changed.
function drawMap(graph) {
  const scrolled =
    layout?.width === currents.clientWidth ? currents.scrollTop : 0;
  setAttrs(canvas, { width: 0, height: 0 });
  layout = layoutMap(graph);
  canvas.replaceChildren();
  drawing.clear();
  layers = {
    calls: svgEl("g", {}, canvas),
    hops: svgEl("g", {}, canvas),
    packets: svgEl("g", {}, canvas),
  };
  for (const hop of graph.list) placeHop(drawHop(hop), hop.x, hop.y);
  routeCalls();
  sizeMap(layout);
  currents.scrollTop = scrolled;
}

function drawHop(hop) {
  const d = { hop };
  drawing.set(hop.key, d);
  if (hop.parent) drawCall(d);
  const r = RADIUS[hop.kind];
  d.g = svgEl("g", { class: `hop ${hop.kind}` }, layers.hops);
  d.title = svgEl("title", {}, d.g);
  if (hop.kind === "client") {
    drawDevice(d);
  } else {
    svgEl("circle", { r: r + HALO, class: "halo" }, d.g);
    d.ring = svgEl("circle", { r, class: "ring" }, d.g);
    svgEl("circle", { r, class: "disc" }, d.g);
    d.core = svgEl("circle", { r: CORE[hop.kind], class: "core" }, d.g);
  }
  d.name = svgEl("text", { class: "name" }, d.g);
  d.sub = svgEl("text", { class: "sub" }, d.g);
  d.why = svgEl("text", { class: "why" }, d.g);
  return d;
}

// Labels go beside a hop in a list and beside a wide leaf, which has nothing
// to its right, and under any other hop. Runs on every echo, as a hop can gain
// or lose calls.
function placeLabels(d) {
  const { hop } = d;
  const r = RADIUS[hop.kind];
  d.beside = !layout.wide || (hop.kind === "backend" && !hop.children.length);
  d.labelX = d.beside ? r + LABEL_GAP : 0;
  d.nameY = d.beside ? -EDGE : r + NAME_GAP;
  const anchor = d.beside ? "start" : "middle";
  for (const [node, line] of [
    [d.name, 0],
    [d.sub, 1],
  ])
    setAttrs(node, {
      x: d.labelX,
      y: d.nameY + line * LINE,
      "text-anchor": anchor,
    });
  setAttrs(d.why, { x: d.labelX, "text-anchor": anchor });
}

// A call is a curve with its time riding on it. In a list, where the curves
// are short, the times line up at the right edge. The browser's call has a
// second line for the network time.
function drawCall(d) {
  d.call = svgEl("g", { class: "call" }, layers.calls);
  d.track = svgEl("path", { class: "track" }, d.call);
  const id = `call-${++callIds}`;
  d.glow = svgEl("path", { id, class: "glow" }, d.call);
  const line = (name, dy) => {
    if (!layout.wide)
      return svgEl("text", { class: name, "text-anchor": "end" }, d.call);
    const text = svgEl(
      "text",
      { class: name, dy, "text-anchor": "middle" },
      d.call,
    );
    return svgEl("textPath", { href: `#${id}`, startOffset: "50%" }, text);
  };
  d.latency = line("latency", TIME_DY);
  if (d.hop.kind === "pod") d.network = line("network", NETWORK_DY);
}

// The client is drawn as its device: a screen on a stand, or a phone.
function drawDevice(d) {
  const [w, h, rx, dy] = viewer.mobile ? [28, 44, 7, 0] : [46, 32, 6, -4];
  const box = (grow) => ({
    x: -w / 2 - grow,
    y: dy - h / 2 - grow,
    width: w + 2 * grow,
    height: h + 2 * grow,
    rx: rx + grow,
  });
  svgEl("rect", { ...box(HALO), class: "halo" }, d.g);
  d.ring = svgEl("rect", { ...box(0), class: "ring" }, d.g);
  svgEl("rect", { ...box(0), class: "disc" }, d.g);
  const mark = viewer.mobile ? "M-4 -15h8" : "M0 12v6M-9 18h18";
  svgEl("path", { d: mark, class: "glyph" }, d.g);
}

function placeHop(d, x, y) {
  d.x = x;
  d.y = y;
  d.g.setAttribute("transform", `translate(${x} ${y})`);
}

// Routes each call between the current places of its caller and its hop. A
// packet handed from the wait to the trip moves with the browser's call.
function routeCalls() {
  for (const d of drawing.values()) {
    if (!d.call) continue;
    const path = curve(drawing.get(d.hop.parent.key), d, layout.wide);
    d.track.setAttribute("d", path);
    d.glow.setAttribute("d", path);
    if (layout.wide) continue;
    const at = { x: layout.right - EDGE, y: d.y - EDGE };
    setAttrs(d.latency, at);
    if (d.network) setAttrs(d.network, { ...at, y: at.y + NETWORK_LINE });
  }
  if (handed) placeOnCall(handed.dot, handed.at);
}

// Redraws the map for a graph with different hops. Hops that stay glide to
// their new places, hops that are gone fade out and new hops stay hidden until
// the trip reaches them. Calls done once the hops are in place.
let gliding = null;
function reshapeMap(graph, animate, done) {
  const before = layout;
  const next = layoutMap(graph);
  if (next.wide !== before.wide) {
    drawMap(graph);
    done();
    return;
  }
  layout = next;
  sizeMap(before, next);
  const keep = new Set(graph.list.map((hop) => hop.key));
  for (const [key, d] of drawing) {
    if (keep.has(key)) continue;
    drawing.delete(key);
    leaveHop(d, animate);
  }
  const moves = [];
  for (const hop of graph.list) {
    const d = drawing.get(hop.key);
    if (d) {
      d.hop = hop;
      moves.push({ d, x: d.x, y: d.y, tx: hop.x, ty: hop.y });
    } else {
      const added = drawHop(hop);
      placeHop(added, hop.x, hop.y);
      if (animate) {
        added.g.classList.add("entering");
        added.call?.classList.add("entering");
      }
    }
  }
  const land = () => {
    for (const m of moves) placeHop(m.d, m.tx, m.ty);
    routeCalls();
    sizeMap(layout);
    gliding = null;
    done();
  };
  if (!animate) {
    land();
    return;
  }
  routeCalls();
  const start = performance.now();
  gliding = land;
  const step = (now) => {
    if (gliding !== land) return;
    const k = Math.min(1, (now - start) / GLIDE_MS);
    if (k === 1) {
      land();
      return;
    }
    const e = ease(k);
    for (const m of moves)
      placeHop(m.d, m.x + (m.tx - m.x) * e, m.y + (m.ty - m.y) * e);
    routeCalls();
    requestAnimationFrame(step);
  };
  requestAnimationFrame(step);
}

function leaveHop(d, animate) {
  const parts = [d.g, d.call].filter(Boolean);
  if (!animate) {
    for (const part of parts) part.remove();
    return;
  }
  for (const part of parts) {
    part.classList.add("leaving");
    setTimeout(() => part.remove(), GLIDE_MS);
  }
}

// Sets the text of a label. Text wider than max shrinks down to MIN_FONT, then
// is cut with an ellipsis. A label already fitted to the same text and max is
// left alone.
function fit(node, text, max) {
  const key = `${text}\n${max}`;
  if (node.dataset.fit === key) return;
  node.dataset.fit = key;
  node.style.fontSize = "";
  node.textContent = text;
  const width = node.getComputedTextLength();
  if (width <= max) return;
  const size = parseFloat(getComputedStyle(node).fontSize);
  // Aims just under max to absorb rounding.
  const smaller = Math.max(MIN_FONT, (size * max * 0.98) / width);
  if (smaller < size) node.style.fontSize = `${smaller}px`;
  if (smaller > MIN_FONT) return;
  let lo = 1;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    node.textContent = `${text.slice(0, mid)}…`;
    if (node.getComputedTextLength() <= max) lo = mid;
    else hi = mid - 1;
  }
  node.textContent = `${text.slice(0, lo)}…`;
}

// The width a hop's labels may take: up to the right edge in a list, short of
// the next column beside a leaf, clear of the times under any other hop.
function labelRoom(d) {
  if (!layout.wide) return layout.right - EDGE - d.x - d.labelX;
  if (!d.beside) return layout.column - CLEAR_OF_TIMES;
  return Math.min(
    layout.right - EDGE - d.x - d.labelX,
    layout.column - d.labelX - CLEAR_BESIDE_LEAF,
  );
}

// Labels the hops of a new echo. The time and outcome of each call are settled
// now or, when moving, as the trip reaches the call.
function labelMap(graph, moving) {
  for (const hop of graph.list) {
    const d = drawing.get(hop.key);
    d.hop = hop;
    placeLabels(d);
    const room = labelRoom(d) - (layout.wide || !hop.parent ? 0 : TIME_ROOM);
    fit(d.name, hop.name, room);
    setText(
      d.title,
      [hop.name, hop.pod, hop.url, hop.error].filter(Boolean).join("\n"),
    );
    d.time = millis(hop.ms);
    // The client has no call for a trip to reach.
    if (!moving || !hop.parent) settleCall(d);
  }
  drawn = graph;
}

// Shows the time and outcome of the call to a hop: the pod that answered and,
// for a failed call, the reason. Reveals a hop new to the map. A failed call
// moves under the others, so it does not dash a stem it shares with them. In a
// list, the pod's line stops short of a network time.
function settleCall(d) {
  const { hop } = d;
  const failed = Boolean(hop.error);
  d.g.classList.remove("entering");
  d.g.classList.toggle("failed", failed);
  if (d.call) {
    d.call.classList.remove("entering", "waiting");
    d.call.classList.toggle("failed", failed);
    if (failed) layers.calls.prepend(d.call);
    setText(d.latency, d.time);
  }
  const network = d.network ? networkNote(hop.network) : "";
  if (d.network) setText(d.network, network);
  fit(
    d.sub,
    podLabel(hop),
    labelRoom(d) - (network && !layout.wide ? NETWORK_ROOM : 0),
  );
  // Without a pod, the reason takes the pod line. In a list, where touch has no
  // tooltip, it wraps to a second line before it is cut.
  d.why.setAttribute("y", d.nameY + (d.sub.textContent ? 2 : 1) * LINE);
  const why = failed ? reason(hop.error) : "";
  if (layout.wide) fit(d.why, why, labelRoom(d));
  else fitLines(d.why, why, labelRoom(d));
}

// Sets a label on up to two lines, breaking between words and cutting a line
// that is still too wide.
function fitLines(node, text, max) {
  const key = `${text}\n${max}`;
  if (node.dataset.fit === key) return;
  node.dataset.fit = key;
  node.textContent = text;
  if (node.getComputedTextLength() <= max) return;
  const x = node.getAttribute("x");
  const words = text.split(" ");
  node.textContent = "";
  const first = svgEl("tspan", { x }, node);
  let n = 1;
  first.textContent = words[0];
  while (n < words.length) {
    first.textContent = words.slice(0, n + 1).join(" ");
    if (first.getComputedTextLength() > max) break;
    n++;
  }
  first.textContent = words.slice(0, n).join(" ");
  if (first.getComputedTextLength() > max) fit(first, first.textContent, max);
  if (n === words.length) return;
  const second = svgEl("tspan", { x, dy: LINE }, node);
  fit(second, words.slice(n).join(" "), max);
}

// The time a packet takes to cross a call. A call's own latency is its network
// time if known, else its latency minus that of the slowest call it made.
function crossing(hop) {
  const below = Math.max(0, ...hop.children.map((c) => c.ms || 0));
  const own = hop.network ?? (hop.ms || 0) - below;
  return own >= SLOW_MS ? SLOW_CROSSING_MS : CROSSING_MS;
}

let open = false;
function canAnimate() {
  return open && !still.matches && !document.hidden;
}

// Schedules the packets of a trip. A request leaves when the one above it
// arrives, a response once every call below has answered. A call with no
// answer bursts on the way. Calls keep their previous time, dimmed, until
// their packets land. A packet handed from the wait carries the request on
// from where it was parked, in the share of the crossing left.
let packets = [];
let tripFrame = 0;
let landed = null;
function startTrip(graph) {
  const visit = (hop, at) => {
    let done = at;
    for (const c of hop.children) {
      const d = drawing.get(c.key);
      const dur = crossing(c);
      if (c.error && !c.status) {
        packets.push({ d, at, dur, from: 0, to: BURST_AT, burst: true });
        done = Math.max(done, at + dur);
        continue;
      }
      const carried = c.kind === "pod" ? takeHanded() : null;
      const from = carried?.at || 0;
      const out = dur * (1 - from);
      packets.push({
        d,
        at,
        dur: out,
        from,
        to: 1,
        arrive: true,
        dot: carried?.dot,
      });
      const back = c.error ? at + out + TURN_MS : visit(c, at + out);
      packets.push({ d, at: back, dur, from: 1, to: 0, bad: !!c.error });
      done = Math.max(done, back + dur);
    }
    return done;
  };
  const total = visit(graph.list[0], 0);
  const scale = Math.min(1, TRIP_MS / total);
  const start = performance.now();
  for (const p of packets) {
    p.d.call.classList.add("waiting");
    p.at = start + p.at * scale;
    p.dur *= scale;
  }
  tripFrame = requestAnimationFrame(moveTrip);
}

function moveTrip(now) {
  packets = packets.filter((p) => {
    const k = (now - p.at) / p.dur;
    if (k < 0) return true;
    if (!p.length) {
      const back = p.from > p.to;
      p.dot ||= svgEl(
        "circle",
        {
          r: back ? DOT.back : DOT.out,
          class: `packet${back ? " back" : ""}${p.bad ? " bad" : ""}`,
        },
        layers.packets,
      );
      p.length = p.d.glow.getTotalLength();
      if (p.burst && !layout.wide)
        p.to = Math.max(0.3, 1 - BURST_BEFORE / p.length);
      p.d.glow.classList.add("lit");
      p.d.call.classList.remove("entering");
    }
    const pt = p.d.glow.getPointAtLength(
      p.length * (p.from + (p.to - p.from) * ease(Math.min(k, 1))),
    );
    setAttrs(p.dot, { cx: pt.x, cy: pt.y });
    if (k < 1) return true;
    p.dot.remove();
    p.d.glow.classList.remove("lit");
    if (p.burst) {
      settleCall(p.d);
      const burst = svgEl(
        "circle",
        { cx: pt.x, cy: pt.y, r: DOT.burst, class: "burst" },
        layers.packets,
      );
      burst.addEventListener("animationend", () => burst.remove());
    } else if (p.arrive) {
      p.d.g.classList.remove("entering");
      if (p.d.hop.error) settleCall(p.d);
      pulseHop(p.d);
    } else {
      settleCall(p.d);
      pulseHop(drawing.get(p.d.hop.parent.key));
    }
    return false;
  });
  if (packets.length) {
    tripFrame = requestAnimationFrame(moveTrip);
  } else {
    endTrip();
    applyHeld();
  }
}

function pulseHop(d) {
  d.ring.classList.remove("hit");
  void d.ring.getBoundingClientRect();
  d.ring.classList.add("hit");
  d.ring.addEventListener(
    "animationend",
    () => d.ring.classList.remove("hit"),
    {
      once: true,
    },
  );
  if (d.core) {
    d.core.classList.add("on");
    setTimeout(() => d.core.classList.remove("on"), PULSE_MS);
  }
}

// Lands the trip in flight at once, settling every call.
function cancelTrip() {
  cancelAnimationFrame(tripFrame);
  for (const p of packets) p.dot?.remove();
  packets = [];
  for (const d of drawing.values()) {
    d.glow?.classList.remove("lit");
    settleCall(d);
  }
  endTrip();
}

function endTrip() {
  const report = landed;
  landed = null;
  report?.();
}

// The map holds still during a glide or a trip. Of the answers and failures
// that arrive meanwhile, the latest is applied when the trip lands.
let held = null;
function applyHeld() {
  const apply = held;
  held = null;
  apply?.();
}

function busy() {
  return packets.length > 0 || gliding !== null;
}

// Draws an answer, in place of the sketch if that is drawn. The summary and the
// call list follow when the trip lands. The first answer shows them at once,
// and an answer after a failed echo first restores the last good ones.
let restore = null;
function showGraph(answer, graph) {
  if (busy()) {
    held = () => showGraph(answer, graph);
    return;
  }
  sketched = false;
  delete map.dataset.sketch;
  const recovered = "down" in map.dataset;
  delete map.dataset.down;
  failure = "";
  if (recovered && open) announce("Echo answered");
  const moving = canAnimate();
  const report = () => {
    restore = () => describeMap(graph, answer);
    restore();
    noteFailures(graph);
  };
  const begin = () => {
    labelMap(graph, moving);
    if (!moving) {
      dropHanded();
      report();
      return;
    }
    if (!restore) describeMap(graph, answer);
    else if (recovered) restore();
    landed = report;
    startTrip(graph);
  };
  if (!layout || mapSize() !== layout.size) {
    drawMap(graph);
    begin();
  } else if (keysOf(graph) !== keysOf(drawn)) {
    reshapeMap(graph, moving, begin);
  } else {
    begin();
  }
}

// Dims the map and reports the echo that failed at the given time. The report
// is kept in failure until an answer.
let failure = "";
function graphFailed(err, at) {
  if (busy()) {
    held = () => graphFailed(err, at);
    return;
  }
  const first = !("down" in map.dataset);
  map.dataset.down = "";
  const time = at.toLocaleTimeString([], { hour12: false });
  // A network error, a TypeError, has no detail worth showing.
  const why =
    err.name === "AbortError"
      ? `: timed out after ${TIMEOUT_MS / 1000} s`
      : err.status
        ? `: HTTP ${err.status}`
        : err.name === "TypeError"
          ? ""
          : ": unexpected response";
  failure = `Echo failed at ${time}${why}`;
  summary.textContent = `${failure}, retrying`;
  if (first && open) announce("Echo failed, retrying");
}

// Writes the summary and the call list that screen readers get in place of the
// drawing. The summary ends with the round trip of the answer and its network
// time.
function describeMap(graph, answer) {
  const { calls, failed } = tally(graph);
  const network = networkNote(answer.network);
  const trip = `${millis(answer.rtt)} round trip${network && `, ${network}`}`;
  if (calls) {
    summary.replaceChildren(
      `${calls} hop${calls > 1 ? "s" : ""}, `,
      failed ? el("span", "bad", String(failed)) : "0",
      ` failed, ${trip}`,
    );
  } else {
    summary.replaceChildren(trip);
  }
  listCalls(graph);
}

// Announces the number of failed calls once it has held for two echoes, so a
// flapping backend does not chatter.
let failedSeen = { count: 0, echoes: 0 };
let failedAnnounced = 0;
function noteFailures(graph) {
  const { calls, failed } = tally(graph);
  if (failed !== failedAnnounced) status.textContent = "";
  failedSeen =
    failedSeen.count === failed
      ? { count: failed, echoes: failedSeen.echoes + 1 }
      : { count: failed, echoes: 1 };
  if (failedSeen.echoes === 2 && failed !== failedAnnounced) {
    failedAnnounced = failed;
    announce(
      failed
        ? `${failed} of ${calls} call${calls > 1 ? "s" : ""} failed`
        : "All calls answered",
    );
  }
}

// Keeps one list item per hop, so an echo does not throw a screen reader out
// of the list.
const items = new Map();
function listCalls(graph) {
  const keys = new Set();
  graph.list.slice(1).forEach((hop, i) => {
    keys.add(hop.key);
    let li = items.get(hop.key);
    if (!li) {
      li = el("li");
      items.set(hop.key, li);
    }
    const pod = hop.pod && hop.pod !== hop.name ? `, pod ${hop.pod}` : "";
    const outcome = hop.error
      ? `failed: ${detail(hop.error)}`
      : millis(hop.ms) || "answered";
    const network = networkNote(hop.network);
    setText(
      li,
      `${hop.name}${pod}, called by ${hop.parent.name}, ${outcome}${network && `, ${network}`}`,
    );
    if (callList.children[i] !== li)
      callList.insertBefore(li, callList.children[i] || null);
  });
  for (const [key, li] of items) {
    if (keys.has(key)) continue;
    li.remove();
    items.delete(key);
  }
}

// Clears the status first, so a repeated text is announced again.
function announce(text) {
  status.textContent = "";
  setTimeout(() => {
    status.textContent = text;
  }, 50);
}

// Pings and polls share one sequence, and a response older than the last one
// kept is dropped. While the map is closed the latest is kept for openTraffic.
// pending holds the send time of each echo in flight, by sequence. Keeping a
// response ends the wait for it, handing a parked packet to the trip of an
// answer, and one that came within WAIT_NOTE_MS lets the next wait be
// announced again.
let echoSent = 0;
let echoKept = 0;
let latest = null;
let inFlight = null;
const pending = new Map();
function echo() {
  const seq = ++echoSent;
  const sent = performance.now();
  pending.set(seq, sent);
  const keep = (show, answered) => {
    if (seq <= echoKept) return;
    echoKept = seq;
    if (performance.now() - sent < WAIT_NOTE_MS) waitAnnounced = false;
    latest = { show, at: performance.now(), shown: open };
    stopWait(answered && canAnimate());
    if (open) show();
    startWait();
  };
  const run = postEcho().then(
    ({ answer, graph }) => {
      keep(() => showGraph(answer, graph), true);
      return answer;
    },
    (err) => {
      const at = new Date();
      keep(() => graphFailed(err, at));
      throw err;
    },
  );
  inFlight = run;
  if (!waitTimer) startWait();
  run
    .finally(() => {
      pending.delete(seq);
      if (inFlight === run) inFlight = null;
    })
    .catch(() => {});
  return run;
}

// The send time of the oldest echo in flight that is newer than the last one
// kept, or undefined when the map waits for none.
function waitingSince() {
  for (const [seq, at] of pending) if (seq > echoKept) return at;
}

// While the map waits for an answer, a packet is parked on the browser's call,
// at a share of its length, and the summary counts the time waited. A redraw
// or a trip that overwrites them is repaired on the next tick. The wait is
// announced no sooner than WAIT_NOTE_MS after the map opens, so it does not
// cut off the announcement of the map taking focus.
let waitTimer = 0;
let parked = null;
let parkedAt = 0;
let handed = null;
let waitShown = false;
let waitAnnounced = false;
let openedAt = 0;

// Ticks the waiting state while the map is open, the page visible and an echo
// in flight. Restarting it picks up a change of reduced motion.
function startWait() {
  clearInterval(waitTimer);
  waitTimer = 0;
  if (!open || document.hidden || waitingSince() === undefined) return;
  waitTimer = setInterval(
    showWait,
    still.matches ? WAIT_STILL_TICK_MS : WAIT_TICK_MS,
  );
  showWait();
}

// Parks the packet at once on the sketch, else once the echo is WAIT_NOTE_MS
// in flight, when the summary starts counting. The wait is announced once,
// and again only after an echo that answered sooner.
function showWait() {
  const ms = performance.now() - waitingSince();
  if (ms < WAIT_NOTE_MS && !sketched) return;
  const d = drawing.get("client/pod");
  if (parked?.parentNode !== layers.packets)
    parked = svgEl(
      "circle",
      { r: DOT.out, class: "packet parked" },
      layers.packets,
    );
  const length = d.glow.getTotalLength();
  parkedAt =
    Math.min(length / 2 + PARK_PAST, length - RADIUS.pod - HALO - 2 * DOT.out) /
    length;
  placeOnCall(parked, parkedAt);
  if (ms < WAIT_NOTE_MS) return;
  const waited = still.matches
    ? `${Math.floor(ms / 1000)} s`
    : `${(ms / 1000).toFixed(1)} s`;
  setText(
    summary,
    failure
      ? `${failure}, retrying for ${waited}`
      : `Waiting for the answer, ${waited}`,
  );
  waitShown = true;
  if (waitAnnounced || performance.now() - openedAt < WAIT_NOTE_MS) return;
  waitAnnounced = true;
  announce("Waiting for the answer");
}

// Places a packet at a share of the browser's call and lights the call.
function placeOnCall(dot, at) {
  const { glow } = drawing.get("client/pod");
  const pt = glow.getPointAtLength(glow.getTotalLength() * at);
  setAttrs(dot, { cx: pt.x, cy: pt.y });
  glow.classList.add("lit");
}

// Stops the ticker and puts back the summary the wait replaced: the failure,
// else the last answer's. Before the first answer the waiting text stays until
// the answer replaces it, so the map keeps its size. The parked packet is
// handed to the next trip when carry is set, else removed.
function stopWait(carry) {
  clearInterval(waitTimer);
  waitTimer = 0;
  dropHanded();
  if (parked && carry) handed = { dot: parked, at: parkedAt };
  else if (parked) unpark(parked);
  parked = null;
  if (!waitShown) return;
  waitShown = false;
  if (failure) summary.textContent = `${failure}, retrying`;
  else if (restore) restore();
}

// Removes a parked packet. The browser's call stays lit while a trip's packet
// crosses it.
function unpark(dot) {
  dot.remove();
  const d = drawing.get("client/pod");
  if (d && !packets.some((p) => p.dot && p.d === d))
    d.glow.classList.remove("lit");
}

// The packet handed to the trip, if a redraw has not removed it since.
function takeHanded() {
  const carried = handed;
  handed = null;
  if (carried?.dot.parentNode !== layers.packets) return null;
  carried.dot.classList.remove("parked");
  return carried;
}

function dropHanded() {
  if (handed) unpark(handed.dot);
  handed = null;
}

// Echoes every ECHO_POLL_MS while the map is open and the page visible. An
// echo already in flight, like a Ping's, counts as the next one.
let echoLoop = 0;
let echoTimer = 0;
function echoPoll() {
  clearTimeout(echoTimer);
  const loop = ++echoLoop;
  (inFlight || echo())
    .catch((err) => console.log("Request failed", err))
    .finally(() => {
      if (loop === echoLoop && open && !document.hidden)
        echoTimer = setTimeout(echoPoll, ECHO_POLL_MS);
    });
}

// Echoes once the latest echo is a poll interval old, so reopening the map or
// the page in quick turns sends no burst.
function resume() {
  const age = latest ? performance.now() - latest.at : Infinity;
  if (age >= ECHO_POLL_MS) {
    echoPoll();
    return;
  }
  clearTimeout(echoTimer);
  echoLoop++;
  echoTimer = setTimeout(echoPoll, ECHO_POLL_MS - age);
}

// Lands the glide, which may start a trip, then the trip. Held answers are
// left for the caller to apply.
function stopMotion() {
  gliding?.();
  cancelTrip();
}

// Stops polling and the waiting state, lands any motion and applies the held
// answer.
function pause() {
  clearTimeout(echoTimer);
  echoLoop++;
  stopWait();
  stopMotion();
  applyHeld();
}

// Opens the map and resumes polling. Draws the latest echo if it arrived while
// the map was closed. With nothing drawn, sketches this browser and the pod
// hostname, the one that served the page, until the first answer.
export function openTraffic(hostname) {
  if (open) return;
  open = true;
  openedAt = performance.now();
  if (latest && !latest.shown) {
    latest.shown = true;
    latest.show();
  }
  if (!drawn) sketchMap(hostname);
  resume();
  startWait();
}

// The sketch is drawn like any graph, its pod dimmed as a guess.
let sketched = false;
function sketchMap(hostname) {
  const graph = callGraph({ hostname, backends: [] });
  drawMap(graph);
  labelMap(graph, false);
  sketched = true;
  map.dataset.sketch = "";
}

// Sends one echo when the page loads, without showing it, so the map opens on
// a graph. A hidden page sends it once it is shown. A no-op after any echo.
export function prefillTraffic() {
  if (echoSent) return;
  if (document.hidden) {
    document.addEventListener("visibilitychange", prefillTraffic, {
      once: true,
    });
    return;
  }
  echo().catch((err) => console.log("Request failed", err));
}

// Closes the map and stops polling.
export function closeTraffic() {
  if (!open) return;
  open = false;
  pause();
}

// Sends an echo for the Ping button and resolves to its answer. Rejects when
// the echo fails or its answer is malformed.
export function pingEcho() {
  return echo();
}

// Polling and the waiting state pause while the page is hidden, as each echo
// fans out to every backend.
document.addEventListener("visibilitychange", () => {
  if (!open) return;
  if (document.hidden) {
    pause();
    return;
  }
  resume();
  startWait();
});

// A new map size redraws it, landing any motion. A list that only changed
// height rechecks whether it scrolls.
new ResizeObserver(() => {
  if (!drawn) return;
  if (mapSize() === layout.size) {
    if (!layout.wide) {
      layout.height = scrollHeight(layout.content);
      sizeMap(layout);
    }
    return;
  }
  stopMotion();
  drawMap(drawn);
  labelMap(drawn, false);
  applyHeld();
}).observe(currents);

// Turning on reduced motion lands any motion. The waiting state ticks at the
// rate of the new setting.
still.addEventListener("change", () => {
  if (waitTimer) startWait();
  if (!still.matches) return;
  stopMotion();
  applyHeld();
});
