const $ = (id) => document.getElementById(id);

const esc = (s) =>
  String(s ?? "").replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));

const plural = (n, name) => `${n} ${name}${n === 1 ? "" : "s"}`;

// paint() runs on every snapshot and every second. These setters leave an unchanged
// node alone, so keyboard focus and text selection survive it.
function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}
function setClass(el, name) {
  if (el.className !== name) el.className = name;
}

// Convert a CIE xy colour to an approximate sRGB string for the tile. Brightness
// is intentionally NOT used: the swatch shows the lamp's colour only. We fix the
// luminance and normalise to the brightest channel so every hue renders at full,
// consistent brightness regardless of how dim the lamp actually is.
function xyToRGB(x, y) {
  if (!y) return "#1c1f28";
  const Y = 1;
  const X = (Y / y) * x;
  const Z = (Y / y) * (1 - x - y);
  let r = X * 1.656492 - Y * 0.354851 - Z * 0.255038;
  let g = -X * 0.707196 + Y * 1.655397 + Z * 0.036152;
  let b = X * 0.051713 - Y * 0.121364 + Z * 1.011530;
  // Drop out-of-gamut negatives, then scale to full brightness so only the hue
  // matters — the lamp's brightness must not dim the swatch.
  r = Math.max(r, 0);
  g = Math.max(g, 0);
  b = Math.max(b, 0);
  const max = Math.max(r, g, b, 1e-6);
  r /= max;
  g /= max;
  b /= max;
  const gamma = (c) => (c <= 0.0031308 ? 12.92 * c : 1.055 * Math.pow(c, 1 / 2.4) - 0.055);
  [r, g, b] = [gamma(r), gamma(g), gamma(b)].map((c) => Math.round(Math.min(Math.max(c, 0), 1) * 255));
  return `rgb(${r},${g},${b})`;
}

// jitterReduction is how much relume-tv's easing cut the biggest brightness jump of the
// last window, in percent. 0 without a current measurement.
function jitterReduction(s) {
  if (!s.jitterInBri) return 0;
  return Math.max(0, Math.round(100 * (1 - (s.jitterSentBri || 0) / s.jitterInBri)));
}

// forwardErrors counts since relume-tv started, so the warning is keyed off the age of
// the last failure: a long-resolved fault must not stay on the page forever.
const forwardErrDecayMs = 60000;
function forwardErrActive(s, now) {
  if (!(s.forwardErrors > 0) || !s.lastForwardErr) return false;
  return now - Date.parse(s.lastForwardErr) < forwardErrDecayMs;
}

// tvModel extracts the model name from a Hue "app#model" devicetype
// (e.g. "Ambilight#65OLED806" → "65OLED806"); falls back to the whole string.
function tvModel(dt) {
  const i = dt.indexOf("#");
  return i >= 0 ? dt.slice(i + 1) : dt;
}
const tvModels = (s) => [...new Set(s.tvClients.map(tvModel))].join(", ");

// bridgeLabel names the bridge by its address, plus its name when the owner gave it one.
function bridgeLabel(s) {
  const name = s.proName === "Hue Bridge Pro" ? "" : s.proName;
  return [name, s.proHost || s.discoveredHost].filter(Boolean).join(", ") || "Hue Bridge Pro";
}

// fmtUptime renders only the largest unit (e.g. "1 week", "2 days", "50 seconds").
function fmtUptime(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s >= 604800) return plural(Math.floor(s / 604800), "week");
  if (s >= 86400) return plural(Math.floor(s / 86400), "day");
  if (s >= 3600) return plural(Math.floor(s / 3600), "hour");
  if (s >= 60) return plural(Math.floor(s / 60), "minute");
  return plural(s, "second");
}

// clock is the browser's local HH:MM:SS; the log carries UTC timestamps.
function clock(t) {
  const d = new Date(t);
  return isNaN(d) ? "" : d.toTimeString().slice(0, 8);
}

// --- Lamps ---

// Up to six lamps share one row; more wrap into rows of 4 to 6, whichever leaves the
// fewest gaps.
function columns(n) {
  if (n <= 6) return n;
  const gaps = (c) => (c - (n % c)) % c;
  return [6, 5, 4].reduce((best, c) => (gaps(c) < gaps(best) ? c : best));
}

const lampHTML = `<div class="lamp"><div class="light"></div><div class="name">&nbsp;</div><div class="state">&nbsp;</div></div>`;
let lampKey = null;

function paintLamps(s) {
  // Only the lamps the TV drives right now; all of them while it drives none.
  const driven = s.lights.filter((l) => l.driven);
  const shown = driven.length > 0 ? driven : s.lights;
  const key = JSON.stringify(shown.map((l) => l.id));
  if (key !== lampKey) {
    lampKey = key;
    const n = shown.length;
    // Narrow screens: 2 or 3 per row. 7, 13, … leave one over either way; it spans the row.
    const narrow = n === 1 ? 1 : n % 3 === 0 || n % 6 === 5 ? 3 : 2;
    $("stage").hidden = n === 0;
    // The glow layer repeats the whole lamp cell so its rows line up with the lamps.
    for (const row of [$("glow"), $("lamps")]) {
      row.style.setProperty("--cols", columns(n));
      row.style.setProperty("--cols-narrow", narrow);
      row.classList.toggle("wide-last", narrow === 2 && n % 2 === 1);
      row.innerHTML = lampHTML.repeat(n);
    }
  }
  shown.forEach((l, i) => {
    const color = l.on ? xyToRGB(l.x, l.y) : "";
    for (const row of [$("glow"), $("lamps")]) {
      const light = row.children[i].firstElementChild;
      if (light.style.getPropertyValue("--c") !== color) light.style.setProperty("--c", color);
    }
    const lamp = $("lamps").children[i];
    setClass(lamp, l.on ? "lamp" : "lamp off");
    setText(lamp.querySelector(".name"), l.name);
    setText(lamp.querySelector(".state"), !l.on ? "Off" : l.driven ? "Driven by TV" : "On");
  });
}

// --- Dashboard ---

// status is the one sentence of the dashboard and the line below it. The Pro and a TV are
// always paired here: without them the backend runs the wizard. now is the server's time.
function status(s, now) {
  if (lost) {
    return { headline: "Lost connection to relume-tv.", detail: `This page shows the state from ${clock(seenAt)}. Retrying.` };
  }
  if (forwardErrActive(s, now)) {
    const ago = fmtUptime(now - Date.parse(s.lastForwardErr));
    return {
      headline: "Writes to the Hue Bridge Pro are failing.",
      detail: `${plural(s.forwardErrors, "write")} failed since relume-tv started, the last one ${ago} ago. ${lagCause(s) || "The lamps may lag behind the picture."}`,
    };
  }
  if (s.health !== "idle") {
    const n = s.lights.filter((l) => l.driven).length;
    return {
      headline: n > 0 ? `The TV is lighting ${plural(n, "lamp")}.` : "The TV is lighting your lamps.",
      detail: `${signalSentence(s)} ${lagCause(s)}`.trim(),
    };
  }
  const last = s.lastActivity
    ? `Last update ${fmtUptime(now - Date.parse(s.lastActivity))} ago.`
    : "No update since relume-tv started.";
  return {
    headline: "The TV is not sending Ambilight.",
    detail: s.lights.length ? `${last} The lamps show what the Hue Bridge Pro reports.` : last,
    hint: true,
  };
}

// The path each hop uses right now, "" while nothing flows. The sentence and the rates
// below it both start here, so they cannot contradict each other. The rates trail by a
// short window, so a stream that has ended still counts frames: whether one is up comes
// from the backend's own state of that hop.
const inboundPath = (s) => (s.dtlsStreamUp && s.streamFps > 0 ? "stream" : s.restRecvRate > 0 ? "rest" : "");
const outboundPath = (s) => (s.forwardPath === "dtls" && s.proSendFps > 0 ? "stream" : s.proWriteRate > 0 ? "rest" : "");

function inboundRate(s) {
  return { stream: `${s.streamFps} frames/s`, rest: `${s.restRecvRate} calls/s` }[inboundPath(s)] || "";
}

function outboundRate(s) {
  return { stream: `${s.proSendFps} frames/s`, rest: `${s.proWriteRate} writes/s` }[outboundPath(s)] || "";
}

function signalSentence(s) {
  const arrives = { stream: "an entertainment stream", rest: "single REST calls" }[inboundPath(s)];
  const leaves = { stream: "over DTLS", rest: "as REST writes" }[outboundPath(s)];
  if (arrives && leaves) return `Ambilight arrives as ${arrives} and goes on to the Hue Bridge Pro ${leaves}.`;
  if (arrives) return `Ambilight arrives as ${arrives}. Nothing goes on to the Hue Bridge Pro right now.`;
  if (leaves) return `No new colours arrive from the TV right now. relume-tv still sends to the Hue Bridge Pro ${leaves}.`;
  return "No new colours arrive from the TV right now.";
}

// lagCause names the hop that is stuck on REST. fallback is about the TV: it asked for an
// entertainment stream but never opened it. forwardPath is about the Hue Bridge Pro; why
// DTLS to it is not up (no clientkey, refused, still connecting) is only in the log.
function lagCause(s) {
  if (inboundPath(s) === "stream") {
    return s.forwardPath === "rest"
      ? "relume-tv has no DTLS stream to the Hue Bridge Pro, so the lamps can lag behind the picture."
      : "";
  }
  return s.fallback ? "The TV did not open its entertainment stream, so the lamps can lag behind the picture." : "";
}

// relumeWork says what relume-tv does to the stream on its way through. Merged frames
// are healthy: they spare the bridge writes it could not keep up with.
function relumeWork(s) {
  const work = [];
  if (s.coalesceRate > 0) work.push(`merges ${s.coalesceRate} frames/s the bridge cannot take`);
  // Easing and the spike filter work on the DTLS stream to the bridge only.
  if (s.forwardPath === "dtls") {
    const cut = jitterReduction(s);
    if (cut > 0) work.push(`cuts brightness jumps by ${cut}%`);
    if (s.medianWindow > 1) work.push(`dropped ${plural(s.spikesSuppressed || 0, "flicker spike")} in the last 5 s`);
  }
  if (work.length) return work.join(", ");
  if (!inboundPath(s)) return "waiting for the TV";
  if (!outboundPath(s)) return "passes nothing on right now";
  return inboundPath(s) === "stream" ? "passes every frame on" : "passes every call on";
}

function paintDashboard(s, now) {
  const bad = forwardErrActive(s, now);
  document.body.classList.toggle("fault", bad);

  paintLamps(s);

  const st = status(s, now);
  setText($("headline"), st.headline);
  setText($("detail"), st.detail);
  $("hint").hidden = !st.hint;

  const inbound = inboundRate(s);
  const outbound = outboundRate(s);
  setText($("path-tv"), tvModels(s));
  setText($("rate-in"), inbound || "no frames");
  setClass($("hop-in"), inbound ? "hop" : "hop quiet");
  setText($("path-relume"), relumeWork(s));
  setText($("rate-out"), outbound || "no frames");
  setClass($("hop-out"), bad ? "hop bad" : outbound ? "hop" : "hop quiet");
  setText($("path-pro"), bad ? plural(s.forwardErrors, "failed write") : s.proHost);
  setClass($("path-pro"), bad ? "what bad" : "what");

  setText($("fact-pro"), `${bridgeLabel(s)}, paired`);
  setText($("fact-bridge-id"), s.proBridgeId ? s.proBridgeId.toUpperCase() : "Unknown");
  setText($("fact-tv"), `${tvModels(s)}, paired`);
  setText($("fact-uptime"), s.startedAt ? fmtUptime(now - Date.parse(s.startedAt)) : "Unknown");
}

// --- Setup wizard ---

// The state machine lives in the backend, this only renders s.currentStep. done() is
// plain text, active() returns { h, p, wait } where p is ready-to-insert HTML.
const SETUP_STEPS = [
  {
    title: "Pair the Hue Bridge Pro",
    done: (s) => `Paired with ${bridgeLabel(s)}${s.certPinned ? ", certificate pinned" : ""}`,
    active: (s) =>
      s.discoveredHost
        ? {
            h: "Press the link button on the Hue Bridge Pro.",
            p: `Found it at <b>${esc(s.discoveredHost)}</b>. A short tap on the button on top is enough.`,
            wait: "Waiting for the button",
          }
        : {
            h: "Looking for your Hue Bridge Pro.",
            p: "It should be on the same network as this host.",
            wait: "Searching",
          },
  },
  {
    title: "Unplug the Hue Bridge Pro",
    done: (s) => (s.powerCycleSkipped ? "Skipped, the TV is already paired" : "Bridge Pro went offline"),
    active: (s) => ({
      h: "Unplug the Hue Bridge Pro.",
      p: "The TV only lists relume-tv while the Bridge Pro is off the network. This page notices when it is gone.",
      wait: s.proReachable ? `Still reachable at ${s.proHost || s.discoveredHost}` : "Waiting for the Hue Bridge Pro to go offline",
    }),
  },
  {
    title: "Restart the TV",
    done: (s) => (s.powerCycleSkipped ? "Not needed, the TV is already paired" : "TV restarted"),
    active: () => ({
      h: "Restart your TV.",
      p: "On the TV: <b>Android Settings → Device Preferences → Restart</b>. It finds relume-tv again after booting.",
      wait: "Waiting for the TV to come back",
    }),
  },
  {
    title: "Link relume-tv on the TV",
    done: () => "TV linked",
    active: (s) => ({
      h: "Link relume-tv on your TV.",
      p: `In the TV's <b>Ambilight+Hue</b> settings, start the bridge search, pick <b>${esc(s.bridgeName)}</b> and link it. Confirm the pairing on the TV; selecting it is not enough. Do not assign bulbs yet, that is the last step.`,
      wait: "Waiting for the TV to link",
    }),
  },
  {
    title: "Plug the Hue Bridge Pro back in",
    done: (s) => (s.powerCycleSkipped ? "Not needed, the Hue Bridge Pro stayed on" : "Bridge Pro back online"),
    active: () => ({
      h: "Plug the Hue Bridge Pro back in.",
      p: "relume-tv reconnects on its own.",
      wait: "Waiting for the Hue Bridge Pro",
    }),
  },
  {
    title: "Assign bulbs on the TV",
    done: () => "",
    active: (s) => ({
      h: "Assign your colour bulbs on the TV, then press Finish.",
      p: `${plural(s.lights.length, "light")} loaded from the Hue Bridge Pro. Assign them in the TV's Ambilight+Hue menu.`,
      wait: "Waiting for the first Ambilight data",
    }),
  },
];

function stepHTML(step, n, s) {
  if (n < s.currentStep) {
    return `<div class="mark" role="img" aria-label="Done">✓</div><div><div class="t">${esc(step.title)}</div><div class="r">${esc(step.done(s))}</div></div>`;
  }
  if (n > s.currentStep) return `<div class="mark">${n}</div><div><div class="t">${esc(step.title)}</div></div>`;
  const { h, p, wait } = step.active(s);
  return `<div class="mark">${n}</div><div><h1>${esc(h)}</h1><p>${p}</p><div class="wait">${esc(wait)}</div></div>`;
}

const stepPainted = [];

function paintSetup(s) {
  const blocked = Boolean(s.precondMsg) && s.currentStep === 1;
  setClass($("setup-intro"), blocked && !lost ? "setup-intro blocked" : "setup-intro");
  setText(
    $("setup-intro"),
    lost
      ? `Lost connection to relume-tv. This page shows the state from ${clock(seenAt)}. Retrying.`
      : blocked
        ? s.precondMsg
        : "Six steps until your Ambilight TV drives the Hue Bridge Pro.",
  );
  const list = $("setup");
  SETUP_STEPS.forEach((step, i) => {
    const n = i + 1;
    const li = list.children[i] || list.appendChild(document.createElement("li"));
    const html = stepHTML(step, n, s);
    if (stepPainted[i] === html) return;
    stepPainted[i] = html;
    li.className = n < s.currentStep ? "done" : n === s.currentStep ? "active" : "";
    if (n === s.currentStep) li.setAttribute("aria-current", "step");
    else li.removeAttribute("aria-current");
    li.innerHTML = html;
  });
}

// --- State and painting ---

let latest = null; // the last snapshot received
let seenAt = 0; // when it arrived (ms epoch, the browser's clock)
// Server clock minus browser clock. The timestamps in a snapshot are the server's, so
// their ages are measured against its clock: the browser's may be off.
let clockOffsetMs = 0;
let lost = false; // no connection to relume-tv, latest is stale

function paint() {
  document.body.classList.toggle("lost", lost);
  if (!latest) {
    setText($("loading"), lost ? "No connection to relume-tv. Retrying." : "Connecting to relume-tv…");
    return;
  }
  const s = latest;
  // The backend decides when the setup is complete, not the live TV activity, so an idle
  // TV keeps the dashboard.
  const dashboard = s.setupComplete;
  $("loading").hidden = true;
  $("dash").hidden = !dashboard;
  $("wizard").hidden = dashboard;
  setText($("ver"), `v${s.version}${!dashboard && s.firstRun ? " · first run" : ""}`);
  if (dashboard) {
    // Durations stand still while the connection is lost, like everything else shown.
    paintDashboard(s, (lost ? seenAt : Date.now()) + clockOffsetMs);
  } else {
    document.body.classList.remove("fault");
    paintSetup({ ...s, currentStep: s.currentStep || 1 });
  }
}

function receive(s) {
  latest = s;
  seenAt = Date.now();
  clockOffsetMs = Date.parse(s.now) - seenAt || 0;
  lost = false;
  paint();
}

// --- Live events ---

const maxEvents = 100;

// Mapped from known prefixes, so a level string never becomes a class name.
function levelClass(level) {
  const l = (level || "").toUpperCase();
  if (l.startsWith("WARN")) return "lvl warn";
  if (l.startsWith("ERROR")) return "lvl error";
  return "lvl";
}

function span(className, text) {
  const el = document.createElement("span");
  el.className = className;
  el.textContent = text;
  return el;
}

function pushEvent(e) {
  const msg = span("m", e.msg);
  if (e.attrs) msg.append(" ", span("attrs", e.attrs));
  const row = document.createElement("div");
  row.className = "ev";
  row.append(span("t", clock(e.time)), span(levelClass(e.level), e.level), msg);
  const events = $("events");
  events.prepend(row);
  while (events.children.length > maxEvents) events.lastElementChild.remove();
}

// --- Connection ---

// The server pushes a snapshot every second. A host that loses power or drops off the
// network closes nothing, so EventSource reports no error for minutes: silence is the only
// sign. Silence alone proves nothing though (a background tab is throttled), so it only
// triggers a check, and the answer to /api/state decides.
const silentAfterMs = 4000;
const checkEveryMs = 3000;
const checkTimeoutMs = 5000;

// Ages use performance.now(): a corrected system clock must not stall the checks.
let source = null; // the one open EventSource
let heardAt = 0; // last snapshot, from the stream or a check
let checkedAt = -Infinity; // start of the last check
let checking = false;
let polled = false; // the last snapshot came from a check, not from the stream

async function check() {
  if (checking || performance.now() - checkedAt < checkEveryMs) return;
  checking = true;
  checkedAt = performance.now();
  const before = latest;
  let s = null;
  try {
    const r = await fetch("/api/state", { signal: AbortSignal.timeout(checkTimeoutMs) });
    if (r.ok) s = await r.json();
  } catch (_) {
    // s stays null: relume-tv is unreachable
  }
  checking = false;
  if (latest !== before) return; // the stream delivered a newer snapshot meanwhile
  // A second answer in a row with nothing from the stream between: the stream is dead.
  const streamDead = !s || polled || source.readyState === EventSource.CLOSED;
  if (s) {
    heardAt = performance.now();
    polled = true;
    receive(s);
  } else {
    lost = true;
    paint();
  }
  if (streamDead) connect();
}

function connect() {
  source?.close();
  const es = new EventSource("/api/events");
  source = es;
  polled = false;
  // Every (re)connect replays the recent events, so the old rows would show up twice.
  es.onopen = () => $("events").replaceChildren();
  es.onmessage = (msg) => {
    let f;
    try {
      f = JSON.parse(msg.data);
    } catch (_) {
      return; // one malformed frame must not wedge the stream
    }
    if (f.kind === "snapshot") {
      heardAt = performance.now();
      polled = false;
      receive(f.snapshot);
    } else if (f.kind === "event") pushEvent(f.event);
  };
  // EventSource reconnects on its own after a dropped connection, but gives up for good on
  // an HTTP error (a proxy's 502 while relume-tv restarts). check() reopens it then.
  es.onerror = check;
}

connect();
check();
setInterval(() => {
  if (performance.now() - heardAt > silentAfterMs) check();
  paint();
}, 1000);
