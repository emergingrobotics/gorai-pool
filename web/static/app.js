// Pool control site: applies each change as it is made, asks before a change
// that restarts the robot, and keeps the status fresh.
"use strict";

const csrf = document.querySelector('meta[name="csrf"]').content;
const page = document.querySelector('meta[name="page"]').content;
const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

// ---- messages -------------------------------------------------------------

let toastTimer;
function toast(msg, isError) {
  const t = $("#toast");
  t.textContent = msg;
  t.className = isError ? "error" : "";
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, isError ? 8000 : 4000);
}

// confirmRestart shows the restart warning; resolves true on "Restart and apply".
function confirmRestart(message, action) {
  return new Promise((resolve) => {
    const box = $("#confirm");
    $("#confirm-text").textContent = message;
    $("#confirm-yes").textContent = action || "Restart and apply";
    box.hidden = false;
    const done = (ok) => {
      box.hidden = true;
      $("#confirm-yes").onclick = null;
      $("#confirm-no").onclick = null;
      resolve(ok);
    };
    $("#confirm-yes").onclick = () => done(true);
    $("#confirm-no").onclick = () => done(false);
    $("#confirm-yes").focus();
  });
}

// post sends a change. A 409 "confirm" reply asks first and resends with
// confirm: true. Returns the reply, or null when cancelled or failed.
async function post(url, body) {
  for (;;) {
    let res, data;
    try {
      res = await fetch(url, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify(body),
        credentials: "same-origin",
      });
      data = await res.json();
    } catch (e) {
      toast("Could not reach the site: " + e.message, true);
      return null;
    }
    if (res.status === 409 && data.status === "confirm") {
      if (!(await confirmRestart(data.message, data.action))) {
        toast("Not changed");
        return null;
      }
      body = Object.assign({}, body, { confirm: true });
      continue;
    }
    if (res.status === 401) {
      toast("Your login has expired: reloading", true);
      setTimeout(() => location.reload(), 1500);
      return null;
    }
    if (!res.ok || data.status !== "ok") {
      toast(data.error || "Failed", true);
      return null;
    }
    toast(data.message || "Done");
    return data;
  }
}

// ---- settings inputs ----------------------------------------------------------

// Each input remembers the value in force, so a failed change puts it back.
function currentValue(el) {
  return el.type === "checkbox" ? el.checked : el.value;
}

// ---- robot on/off ----------------------------------------------------------------
//
// The switch shows "working" from the click until the robot reports the new
// state, and while switched off with the heat pump not yet off (the robot waits
// for a sample to end, or 5 minutes since its last power command).
let robotWant = null; // the state asked for, until the robot reports it
let robotWantUntil = 0;
let robotLast = null; // the last status

function robotShow(st) {
  if (st) robotLast = st;
  st = robotLast;
  const en = $('input[data-setting="enabled"]');
  const label = $("#robot-state");
  if (!en || !label) return;
  if (robotWant !== null && st && (st.enabled === robotWant || Date.now() > robotWantUntil)) robotWant = null;
  const sending = en.disabled;
  let on = st ? !!st.enabled : en.checked;
  let text = on ? "On" : "Off";
  let working = false;
  if (sending || robotWant !== null) {
    on = sending ? en.checked : robotWant;
    text = on ? "Turning on…" : "Turning off…";
    working = true;
  } else if (st && st.heat_pump_stopping) {
    text = "Turning the heat pump off…";
    working = true;
  }
  if (!sending) {
    en.checked = on;
    en.dataset.applied = JSON.stringify(robotWant !== null ? robotWant : on);
  }
  label.textContent = text;
  label.classList.toggle("working", working);
  en.closest(".switch").classList.toggle("working", working);
  // Look again soon while it settles (the normal refresh is every 10 s).
  clearTimeout(robotTimer);
  if (working && !sending) robotTimer = setTimeout(refresh, 2000);
}
let robotTimer;

async function applySetting(el, key, value) {
  el.disabled = true;
  if (key === "enabled") robotShow();
  const reply = await post("/api/setting", { key, value });
  el.disabled = false;
  if (key === "enabled") {
    if (reply) {
      robotWant = value;
      robotWantUntil = Date.now() + 90000;
    }
    robotShow();
  }
  if (reply) {
    el.dataset.applied = JSON.stringify(value);
    if (page === "pool") refresh();
  } else {
    restore(el);
  }
}

function restore(el) {
  if (el.dataset.applied === undefined) return;
  const v = JSON.parse(el.dataset.applied);
  if (el.type === "checkbox") el.checked = v;
  else el.value = v;
}

for (const el of $$("input[data-setting]")) {
  el.dataset.applied = JSON.stringify(currentValue(el));
  el.addEventListener("change", () => {
    if (el.type === "number" && !el.checkValidity()) {
      toast(`Must be between ${el.min} and ${el.max}`, true);
      restore(el);
      return;
    }
    applySetting(el, el.dataset.setting, currentValue(el));
  });
}

for (const b of $$("button.step")) {
  b.addEventListener("click", () => {
    const el = $(`input[data-setting="${b.dataset.for}"]`);
    const v = Math.round((parseFloat(el.value) + parseFloat(b.dataset.delta)) * 2) / 2;
    if (v < parseFloat(el.min) || v > parseFloat(el.max)) return;
    el.value = v;
    el.dispatchEvent(new Event("change"));
  });
}

// ---- windows editors -----------------------------------------------------------

function windowRow(container, start, end) {
  const row = document.createElement("div");
  row.innerHTML = '<input type="time" class="s" required> – <input type="time" class="e" required> <button type="button" aria-label="Remove">✕</button>';
  $(".s", row).value = start || "";
  $(".e", row).value = end || "";
  $("button", row).addEventListener("click", () => {
    row.remove();
    container.dispatchEvent(new Event("windows-changed"));
  });
  for (const i of $$("input", row)) i.addEventListener("change", () => container.dispatchEvent(new Event("windows-changed")));
  $(".rows", container).appendChild(row);
}

function readWindows(container) {
  const out = [];
  for (const row of $$(".rows > div", container)) {
    const s = $(".s", row).value, e = $(".e", row).value;
    if (!s || !e) return null; // incomplete
    out.push(`${s}-${e}`);
  }
  return out;
}

function fillWindows(container, list) {
  $(".rows", container).innerHTML = "";
  for (const w of list || []) {
    const [s, e] = w.split("-");
    windowRow(container, s, e);
  }
}

for (const c of $$(".windows")) {
  fillWindows(c, JSON.parse(c.dataset.value || "[]"));
  $(".add", c).addEventListener("click", () => windowRow(c, "", ""));
  if (c.dataset.setting) {
    c.dataset.applied = c.dataset.value;
    c.addEventListener("windows-changed", async () => {
      const ws = readWindows(c);
      if (ws === null) return; // wait until both times are set
      const reply = await post("/api/setting", { key: c.dataset.setting, value: ws });
      if (reply) {
        c.dataset.applied = JSON.stringify(ws);
        if (page === "pool") refresh();
      } else {
        fillWindows(c, JSON.parse(c.dataset.applied));
      }
    });
  }
}

// ---- page 1 ----------------------------------------------------------------------

function field(name, text, show) {
  for (const el of $$(`[data-field="${name}"]`)) {
    el.textContent = text ?? "";
    if (show !== undefined) el.hidden = !show;
  }
}

let preheatSkipped = false;

async function refresh() {
  let st;
  try {
    const res = await fetch("/api/status", { credentials: "same-origin" });
    if (res.status === 401) { location.reload(); return; }
    st = await res.json();
  } catch (e) {
    field("doing", "Cannot reach the site");
    return;
  }
  const probs = $("#problems");
  probs.innerHTML = "";
  for (const p of st.problems || []) {
    const el = document.createElement("p");
    el.textContent = p;
    probs.appendChild(el);
  }
  probs.hidden = !(st.problems || []).length;

  field("pool_f", st.pool ? st.pool.f.toFixed(1) : "–");
  field("pool_c", st.pool ? `${st.pool.c.toFixed(1)}°C` : "no reading");
  field("pool_age", st.pool ? st.pool.age || "" : "");
  field("doing", st.doing);
  field("ptt", st.ptt_f !== undefined ? `${st.ptt_f}°F` : "–");
  field("ptt_c", st.ptt_f !== undefined ? `(${((st.ptt_f - 32) * 5 / 9).toFixed(1)}°C)` : "");
  field("at_target", "at temperature", !!(st.pool && st.pool.at_target));
  if (st.pump) {
    field("pump", st.pump.running
      ? `Pump running ${st.pump.program || ""} · ${st.pump.flow_gpm ?? "?"} gpm · ${st.pump.power_w ?? "?"} W`
      : "Pump off");
  }
  if (st.heat_pump) {
    const h = st.heat_pump;
    let s = h.held_off ? "Heat pump held off"
      : h.power ? `Heat pump on, ${h.state}`
      : h.wanted === false ? "Heat pump off (not heating)" : "Heat pump off";
    if (h.compressor) s += ` · compressor ${h.compressor_pct ?? ""}%`;
    if (h.target_f) s += ` · target ${h.target_f}°F`;
    if (h.air_f) s += ` · air ${h.air_f}°F`;
    field("heat_pump", s);
  }
  const today = st.swim_today;
  let t = today === undefined ? "–" : today.length ? today.join(", ") : "No swimming today";
  if (st.swim_override) t += " (today only)";
  if (st.in_swim_window) t += " · swimming window now";
  field("swim_today", t);
  // Anything out of the ordinary, in red at the top.
  const flags = [];
  if (st.enabled === false) flags.push("Robot OFF");
  if (st.swim_override) flags.push((today || []).length ? "Alternate schedule today" : "No swimming today");
  const head = $("#alert-head");
  if (head) {
    head.textContent = flags.join(" · ");
    head.hidden = !flags.length;
  }
  // Today's choice in force shows green.
  const choice = !st.swim_override ? "clear-today" : (today || []).length ? "edit-today" : "no-swim-today";
  for (const id of ["clear-today", "no-swim-today", "edit-today"]) {
    const b = $("#" + id);
    if (!b) continue;
    b.classList.toggle("chosen", id === choice);
    b.setAttribute("aria-pressed", String(id === choice));
  }
  const pre = st.preheat || {};
  preheatSkipped = !!pre.skipped_today;
  field("preheat", pre.skipped_today ? "Pre-heating skipped today." : pre.text || (pre.on ? "No pre-heat needed." : "Pre-heating is off."));
  const pb = $("#preheat-today");
  if (pb) {
    pb.hidden = !pre.on;
    pb.textContent = pre.skipped_today ? "Pre-heat today after all" : "Skip pre-heat today";
  }
  if (st.sample) {
    field("sample", `${st.sample.ok ? "OK" : "Failed"} · ${st.sample.mode || ""} · ${st.sample.age || ""}`);
  }
  robotShow(st);
  if (st.timezone) chartTZ = st.timezone;
}

// ---- page 1: temperature chart -------------------------------------------------------
//
// Pool and heat pump outlet over the last 24 h by default; ranges 6 h – 7 d;
// lines can be switched on and off (remembered in this browser). One °F axis.
// Crosshair + tooltip on hover/touch/arrow keys, a direct label at each line's
// end, a table view. Refreshes every minute; a refresh keeps the old drawing
// (faded) until the new data is in.

let chartTZ = undefined; // the robot's time zone, from /api/status
const CHART_SERIES = {
  pool: { cls: 1, short: "Pool" },
  outlet: { cls: 2, short: "Outlet" },
  air: { cls: 3, short: "Air" },
  ptt: { cls: 0, short: "Target" }, // reference line
};
const chart = {
  range: "24h",
  shown: new Set(["pool", "outlet", "ptt"]),
  data: null,
  hoverIdx: null,
};

function store(k, v) { try { localStorage.setItem(k, JSON.stringify(v)); } catch (e) { /* private mode */ } }
function recall(k) { try { return JSON.parse(localStorage.getItem(k)); } catch (e) { return null; } }

function chartInit() {
  const r = recall("pool.chart.range");
  if (r && ["6h", "24h", "3d", "7d"].includes(r)) chart.range = r;
  const s = recall("pool.chart.series");
  if (Array.isArray(s)) chart.shown = new Set(s);
  for (const b of $$(".seg [data-range]")) {
    b.setAttribute("aria-pressed", b.dataset.range === chart.range ? "true" : "false");
    b.addEventListener("click", () => {
      chart.range = b.dataset.range;
      store("pool.chart.range", chart.range);
      for (const o of $$(".seg [data-range]")) o.setAttribute("aria-pressed", o === b ? "true" : "false");
      chartLoad();
    });
  }
  const wrap = $("#chart-wrap");
  wrap.tabIndex = 0;
  wrap.addEventListener("pointermove", (e) => chartHover(e.clientX));
  wrap.addEventListener("pointerdown", (e) => chartHover(e.clientX));
  wrap.addEventListener("pointerleave", () => { chart.hoverIdx = null; chartDrawHover(); });
  wrap.addEventListener("blur", () => { chart.hoverIdx = null; chartDrawHover(); });
  wrap.addEventListener("keydown", (e) => {
    if (!chart.data || !["ArrowLeft", "ArrowRight", "Escape"].includes(e.key)) return;
    e.preventDefault();
    const n = chartTimes().length;
    if (e.key === "Escape") chart.hoverIdx = null;
    else chart.hoverIdx = Math.max(0, Math.min(n - 1, (chart.hoverIdx ?? n - 1) + (e.key === "ArrowLeft" ? -1 : 1)));
    chartDrawHover();
  });
  $("#chart-table-toggle").addEventListener("click", () => {
    const t = $("#chart-table");
    t.hidden = !t.hidden;
    $("#chart-table-toggle").textContent = t.hidden ? "Show as table" : "Hide table";
    if (!t.hidden) chartTable();
  });
  let resizeTimer;
  window.addEventListener("resize", () => { clearTimeout(resizeTimer); resizeTimer = setTimeout(chartRender, 150); });
  chartLoad();
  setInterval(() => { if (!document.hidden) chartLoad(); }, 60000);
}

async function chartLoad() {
  const wrap = $("#chart-wrap");
  wrap.classList.add("loading");
  try {
    const res = await fetch("/api/history?range=" + encodeURIComponent(chart.range), { credentials: "same-origin" });
    if (res.status === 401) { location.reload(); return; }
    const d = await res.json();
    if (d.status !== "ok") throw new Error(d.error || "failed");
    chart.data = d;
    if (d.timezone) chartTZ = d.timezone;
    $("#chart-note").textContent = "Outlet shown only while water flows · updated " + fmtTime(Date.now() / 1000, false);
  } catch (e) {
    $("#chart-note").textContent = "History not available: " + e.message;
  } finally {
    wrap.classList.remove("loading");
  }
  chartLegend();
  chartRender();
  if (!$("#chart-table").hidden) chartTable();
}

function fmtTime(unix, withDay) {
  const opts = { hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: chartTZ };
  if (withDay) opts.weekday = "short";
  try { return new Intl.DateTimeFormat(undefined, opts).format(new Date(unix * 1000)); }
  catch (e) { return new Date(unix * 1000).toLocaleTimeString(); }
}

function chartLegend() {
  const box = $("#chart-legend");
  box.textContent = "";
  for (const s of chart.data ? chart.data.series : []) {
    const meta = CHART_SERIES[s.key];
    if (!meta) continue;
    const label = document.createElement("label");
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.checked = chart.shown.has(s.key);
    cb.addEventListener("change", () => {
      if (cb.checked) chart.shown.add(s.key); else chart.shown.delete(s.key);
      store("pool.chart.series", [...chart.shown]);
      chartRender();
      if (!$("#chart-table").hidden) chartTable();
    });
    const key = document.createElement("span");
    key.className = "lkey " + (meta.cls ? "k" + meta.cls : "kref dash");
    const name = document.createElement("span");
    name.textContent = s.label;
    label.append(cb, key, name);
    box.appendChild(label);
  }
}

function visibleSeries() {
  return chart.data ? chart.data.series.filter((s) => chart.shown.has(s.key) && CHART_SERIES[s.key]) : [];
}

// chartTimes: every step from start to end (the x positions a hover snaps to).
function chartTimes() {
  const d = chart.data, out = [];
  for (let t = d.start; t <= d.end; t += d.step) out.push(t);
  return out;
}

function valueAt(series, t) {
  // points are on the step grid; find an exact match (binary search)
  const p = series.points;
  let lo = 0, hi = p.length - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (p[mid][0] === t) return p[mid][1];
    if (p[mid][0] < t) lo = mid + 1; else hi = mid - 1;
  }
  return null;
}

function niceStep(span, target) {
  const raw = span / target, mag = Math.pow(10, Math.floor(Math.log10(raw)));
  for (const m of [1, 2, 2.5, 5, 10]) if (raw <= m * mag) return m * mag;
  return 10 * mag;
}

const NS = "http://www.w3.org/2000/svg";
function svgEl(tag, attrs, parent) {
  const el = document.createElementNS(NS, tag);
  for (const k in attrs) el.setAttribute(k, attrs[k]);
  if (parent) parent.appendChild(el);
  return el;
}

function chartGeom() {
  const wrap = $("#chart-wrap");
  const w = wrap.clientWidth, h = wrap.clientHeight;
  const narrow = w < 480;
  const m = { l: 36, r: narrow ? 56 : 92, t: 10, b: 22 };
  const d = chart.data, vis = visibleSeries();
  let lo = Infinity, hi = -Infinity;
  for (const s of vis) for (const [, v] of s.points) { if (v < lo) lo = v; if (v > hi) hi = v; }
  if (!isFinite(lo)) { lo = 80; hi = 90; }
  if (hi - lo < 4) { const mid = (hi + lo) / 2; lo = mid - 2; hi = mid + 2; }
  const ystep = niceStep(hi - lo, 4);
  lo = Math.floor((lo - 0.5) / ystep) * ystep;
  hi = Math.ceil((hi + 0.5) / ystep) * ystep;
  const x = (t) => m.l + ((t - d.start) / Math.max(1, d.end - d.start)) * (w - m.l - m.r);
  const y = (v) => m.t + (1 - (v - lo) / (hi - lo)) * (h - m.t - m.b);
  return { w, h, m, x, y, lo, hi, ystep, narrow };
}

function chartRender() {
  const svg = $("#chart");
  svg.textContent = "";
  const d = chart.data;
  if (!d) return;
  const g = chartGeom();
  svg.setAttribute("viewBox", `0 0 ${g.w} ${g.h}`);
  const vis = visibleSeries();
  const names = vis.map((s) => s.label).join(", ");
  svg.setAttribute("aria-label", `${names || "No lines"}, °F, ${chart.range}`);

  // Grid and y axis (°F).
  const grid = svgEl("g", { class: "grid" }, svg);
  const axis = svgEl("g", { class: "axis" }, svg);
  for (let v = g.lo; v <= g.hi + 1e-9; v += g.ystep) {
    svgEl("line", { x1: g.m.l, x2: g.w - g.m.r, y1: g.y(v), y2: g.y(v) }, grid);
    const t = svgEl("text", { x: g.m.l - 6, y: g.y(v) + 4, "text-anchor": "end" }, axis);
    t.textContent = `${+v.toFixed(1)}°`;
  }
  // x axis: ticks on whole hours/days in the robot's time zone.
  const span = d.end - d.start;
  const every = span <= 6 * 3600 ? 3600 : span <= 24 * 3600 ? 3 * 3600 : span <= 72 * 3600 ? 12 * 3600 : 24 * 3600;
  const ticks = [];
  for (let t = Math.ceil(d.start / 900) * 900; t <= d.end; t += 900) {
    const hm = fmtTime(t, false); // HH:MM in the robot's zone
    const [hh, mm] = hm.split(":").map(Number);
    if (mm !== 0) continue;
    if ((hh * 3600) % every === 0 || (every === 24 * 3600 && hh === 0)) ticks.push(t);
  }
  let lastX = -Infinity;
  for (const t of ticks) {
    const xx = g.x(t);
    if (xx - lastX < (g.narrow ? 44 : 52) || xx > g.w - g.m.r) continue;
    lastX = xx;
    svgEl("line", { x1: xx, x2: xx, y1: g.m.t, y2: g.h - g.m.b }, grid);
    const label = svgEl("text", { x: xx, y: g.h - 6, "text-anchor": "middle" }, axis);
    const hm = fmtTime(t, false);
    label.textContent = every >= 12 * 3600 && hm === "00:00" ? fmtTime(t, true).split(" ")[0] : hm;
  }

  // Lines: break where data is missing (longer than 2.5 steps).
  const ends = [];
  for (const s of vis) {
    const meta = CHART_SERIES[s.key];
    let path = "", prev = null;
    for (const [t, v] of s.points) {
      const cmd = prev !== null && t - prev <= 2.5 * d.step ? "L" : "M";
      path += `${cmd}${g.x(t).toFixed(1)},${g.y(v).toFixed(1)}`;
      prev = t;
    }
    if (!path) continue;
    svgEl("path", { d: path, class: meta.cls ? `series s${meta.cls}` : "ref" }, svg);
    const last = s.points[s.points.length - 1];
    ends.push({ y: g.y(last[1]), text: `${meta.short} ${last[1].toFixed(1)}°` });
  }
  // Direct labels at the right end, nudged apart.
  ends.sort((a, b) => a.y - b.y);
  for (let i = 1; i < ends.length; i++) if (ends[i].y - ends[i - 1].y < 13) ends[i].y = ends[i - 1].y + 13;
  for (const e of ends) {
    const t = svgEl("text", { x: g.w - g.m.r + 6, y: e.y + 4, class: "end-label" }, svg);
    t.textContent = g.narrow ? e.text.replace(/^\S+ /, "") : e.text;
  }
  svgEl("g", { id: "chart-hover" }, svg);
  chartDrawHover();
}

function chartHover(clientX) {
  if (!chart.data) return;
  const wrap = $("#chart-wrap"), g = chartGeom();
  const px = clientX - wrap.getBoundingClientRect().left;
  const frac = (px - g.m.l) / Math.max(1, g.w - g.m.l - g.m.r);
  const n = chartTimes().length;
  chart.hoverIdx = Math.max(0, Math.min(n - 1, Math.round(frac * (n - 1))));
  chartDrawHover();
}

function chartDrawHover() {
  const layer = $("#chart-hover"), tip = $("#chart-tip");
  if (!layer) return;
  layer.textContent = "";
  if (chart.hoverIdx === null || !chart.data) { tip.hidden = true; return; }
  const g = chartGeom();
  const t = chartTimes()[chart.hoverIdx];
  const xx = g.x(t);
  svgEl("line", { x1: xx, x2: xx, y1: g.m.t, y2: g.h - g.m.b, class: "crosshair" }, layer);
  tip.textContent = "";
  const head = document.createElement("div");
  head.className = "t";
  head.textContent = fmtTime(t, chart.range !== "6h" && chart.range !== "24h");
  tip.appendChild(head);
  for (const s of visibleSeries()) {
    const meta = CHART_SERIES[s.key], v = valueAt(s, t);
    if (v !== null && meta.cls) svgEl("circle", { cx: xx, cy: g.y(v), r: 4, class: `dot d${meta.cls}` }, layer);
    const row = document.createElement("div");
    row.className = "r";
    const key = document.createElement("span");
    key.className = "lkey " + (meta.cls ? "k" + meta.cls : "kref dash");
    const val = document.createElement("b");
    val.textContent = v === null ? "–" : `${v.toFixed(1)}°F`;
    const name = document.createElement("span");
    name.textContent = s.label;
    row.append(key, val, name);
    tip.appendChild(row);
  }
  tip.hidden = false;
  const tw = tip.offsetWidth;
  tip.style.left = `${xx + 12 + tw > g.w ? Math.max(0, xx - 12 - tw) : xx + 12}px`;
}

function chartTable() {
  const box = $("#chart-table");
  box.textContent = "";
  if (!chart.data) return;
  const vis = visibleSeries();
  const table = document.createElement("table");
  const head = table.createTHead().insertRow();
  for (const h of ["Time", ...vis.map((s) => s.label + " °F")]) {
    const th = document.createElement("th");
    th.textContent = h;
    head.appendChild(th);
  }
  const body = table.createTBody();
  const every = chart.range === "6h" ? 900 : 3600; // a row every 15 min / hour
  const times = chartTimes().filter((t) => t % every === 0).reverse();
  for (const t of times) {
    const vals = vis.map((s) => valueAt(s, t));
    if (vals.every((v) => v === null)) continue;
    const tr = body.insertRow();
    tr.insertCell().textContent = fmtTime(t, chart.range !== "6h" && chart.range !== "24h");
    for (const v of vals) tr.insertCell().textContent = v === null ? "–" : v.toFixed(1);
  }
  box.appendChild(table);
}

if (page === "pool") {
  chartInit();
  $("#no-swim-today").addEventListener("click", async () => {
    if (await post("/api/today", { windows: [] })) refresh();
  });
  $("#clear-today").addEventListener("click", async () => {
    if (await post("/api/today", { clear: true })) refresh();
  });
  $("#edit-today").addEventListener("click", () => {
    const ed = $("#today-editor");
    ed.hidden = !ed.hidden;
    if (!ed.hidden && !$$(".rows > div", ed).length) windowRow($(".windows", ed), "", "");
  });
  $("#set-today").addEventListener("click", async () => {
    const ws = readWindows($("#today-editor .windows"));
    if (ws === null) { toast("Set both times of each window", true); return; }
    if (await post("/api/today", { windows: ws })) {
      $("#today-editor").hidden = true;
      refresh();
    }
  });
  $("#preheat-today").addEventListener("click", async () => {
    if (await post("/api/preheat-today", { set: preheatSkipped })) refresh();
  });
  $("#sample-now").addEventListener("click", async () => {
    await post("/api/sample-now", {});
  });
  refresh();
  setInterval(() => { if (!document.hidden) refresh(); }, 10000);
  document.addEventListener("visibilitychange", () => { if (!document.hidden) refresh(); });
}

// ---- settings page: history --------------------------------------------------------

async function loadVersions() {
  const box = $("#versions");
  let data;
  try {
    const res = await fetch("/api/versions", { credentials: "same-origin" });
    data = await res.json();
  } catch (e) {
    box.textContent = "Could not load the history.";
    return;
  }
  box.innerHTML = "";
  if (!data.versions || !data.versions.length) {
    box.innerHTML = '<p class="muted">No earlier versions yet.</p>';
    return;
  }
  for (const v of data.versions) {
    const div = document.createElement("div");
    div.className = "version";
    const when = v.replaced_at ? new Date(v.replaced_at).toLocaleString() : v.version;
    const head = document.createElement("div");
    head.className = "row between";
    const txt = document.createElement("div");
    txt.innerHTML = "<b></b><div class='small muted'></div>";
    $("b", txt).textContent = when;
    $("div", txt).textContent = `replaced by ${v.by || "?"} (${v.reason || "?"})${v.release ? " · release " + v.release : ""}`;
    head.appendChild(txt);
    const btn = document.createElement("button");
    btn.textContent = "Restore";
    btn.disabled = !v.changes || !v.changes.length;
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      const r = await post("/api/restore", { version: v.version });
      btn.disabled = false;
      if (r) setTimeout(() => location.reload(), 1500);
    });
    head.appendChild(btn);
    div.appendChild(head);
    const ul = document.createElement("ul");
    ul.className = "small";
    if (!v.changes || !v.changes.length) {
      const li = document.createElement("li");
      li.textContent = "Same settings as now";
      li.className = "muted";
      ul.appendChild(li);
    }
    for (const c of v.changes || []) {
      const li = document.createElement("li");
      li.textContent = `${c.label}: ${c.to} (now ${c.from})`;
      ul.appendChild(li);
    }
    div.appendChild(ul);
    box.appendChild(div);
  }
}

if (page === "settings") loadVersions();

// ---- Admin: the robot's service state, log and restart ----------------------------
//
// The log loads the newest N lines, then follows (every 5 s, the lines after the
// last one seen) while "Follow" is on and the page is visible. Level and text
// filters work on what is loaded. Log text is only ever set as textContent.

const LEVELS = { debug: 0, info: 1, warn: 2, error: 3 };
let logEntries = [];
let logCursor = "";
let logTZ;
let logBusy = false;
const LOG_KEEP = 4000;

function logTime(ms) {
  const d = new Date(ms);
  const opts = { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" };
  if (logTZ) opts.timeZone = logTZ;
  let t;
  try { t = new Intl.DateTimeFormat(undefined, opts).format(d); } catch (e) { t = d.toLocaleTimeString(); }
  const day = (x) => { try { return new Intl.DateTimeFormat("en-CA", logTZ ? { timeZone: logTZ } : {}).format(x); } catch (e) { return x.toDateString(); } };
  if (day(d) !== day(new Date())) {
    const o = { month: "short", day: "numeric" };
    if (logTZ) o.timeZone = logTZ;
    try { t = new Intl.DateTimeFormat(undefined, o).format(d) + " " + t; } catch (e) { /* keep the time */ }
  }
  return t;
}

function fieldText(v) {
  return typeof v === "string" ? v : JSON.stringify(v);
}

function logMatches(e, minLevel, needle) {
  if ((LEVELS[e.level] ?? 1) < minLevel) return false;
  if (!needle) return true;
  const hay = [e.msg, e.service || "", e.level, ...Object.entries(e.fields || {}).map(([k, v]) => k + "=" + fieldText(v))].join(" ").toLowerCase();
  return hay.includes(needle);
}

function logRender() {
  const box = $("#log");
  const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 40;
  const minLevel = LEVELS[$("#log-level").value] ?? 1;
  const needle = $("#log-filter").value.trim().toLowerCase();
  const frag = document.createDocumentFragment();
  let shown = 0;
  for (const e of logEntries) {
    if (!logMatches(e, minLevel, needle)) continue;
    shown++;
    const row = document.createElement("div");
    row.className = "ll lv-" + (e.level in LEVELS ? e.level : "info");
    const add = (cls, text) => {
      const el = document.createElement("span");
      el.className = cls;
      el.textContent = text;
      row.appendChild(el);
    };
    add("lt", logTime(e.ts));
    add("lvl", e.level.toUpperCase());
    if (e.service) add("svc", e.service);
    add("msg", e.msg);
    const f = Object.entries(e.fields || {});
    if (f.length) add("kv", f.map(([k, v]) => k + "=" + fieldText(v)).join("  "));
    frag.appendChild(row);
  }
  box.replaceChildren(frag);
  if (!shown) {
    const p = document.createElement("p");
    p.className = "muted small";
    p.textContent = logEntries.length ? "No lines match." : "No log lines.";
    box.appendChild(p);
  }
  $("#log-note").textContent = `${shown} of ${logEntries.length} lines` + ($("#log-follow").checked ? " · following" : "");
  if (atBottom || box.dataset.fresh) {
    box.scrollTop = box.scrollHeight;
    delete box.dataset.fresh;
  }
}

async function logLoad(follow) {
  if (logBusy) return;
  if (follow && !logCursor) return;
  logBusy = true;
  try {
    const url = follow ? "/api/logs?after=" + encodeURIComponent(logCursor) : "/api/logs?lines=" + $("#log-lines").value;
    const res = await fetch(url, { credentials: "same-origin" });
    if (res.status === 401) { location.reload(); return; }
    const d = await res.json();
    if (d.status !== "ok") {
      $("#log-note").textContent = d.error || "The log is not available";
      return;
    }
    if (d.timezone) logTZ = d.timezone;
    if (follow) {
      if (!d.entries.length) return;
      logEntries = logEntries.concat(d.entries).slice(-LOG_KEEP);
    } else {
      logEntries = d.entries;
      $("#log").dataset.fresh = "1";
    }
    if (logEntries.length) logCursor = logEntries[logEntries.length - 1].cursor;
    logRender();
  } catch (e) {
    $("#log-note").textContent = "Could not reach the site: " + e.message;
  } finally {
    logBusy = false;
  }
}

async function serviceLoad() {
  const el = $("#svc-state");
  try {
    const res = await fetch("/api/service", { credentials: "same-origin" });
    if (res.status === 401) { location.reload(); return; }
    const d = await res.json();
    if (d.status !== "ok") { el.textContent = d.error || "Unknown"; el.className = "small bad"; return; }
    if (!d.known) { el.textContent = "Not available in this preview"; el.className = "small muted"; return; }
    const words = { active: "Running", activating: "Starting", deactivating: "Stopping", reloading: "Reloading", inactive: "Stopped", failed: "Failed" };
    let t = words[d.active] || d.active;
    if (d.sub && d.sub !== "running" && d.sub !== d.active) t += ` (${d.sub})`;
    if (d.since && d.active === "active") t += " since " + logTime(d.since * 1000);
    if (d.pid) t += ` · pid ${d.pid}`;
    if (d.restarts) t += ` · ${d.restarts} automatic restart${d.restarts === 1 ? "" : "s"}`;
    el.textContent = t;
    el.className = "small " + (d.active === "active" ? "good" : d.active === "failed" || d.active === "inactive" ? "bad" : "warn");
  } catch (e) {
    el.textContent = "Could not reach the site";
    el.className = "small bad";
  }
}

if (page === "admin") {
  for (const id of ["log-level", "log-filter"]) $("#" + id).addEventListener("input", logRender);
  $("#log-lines").addEventListener("change", () => logLoad(false));
  $("#log-follow").addEventListener("change", logRender);
  $("#log-more").addEventListener("click", () => {
    const box = $("#log");
    box.classList.toggle("wrap");
    $("#log-more").textContent = box.classList.contains("wrap") ? "Less detail" : "Show detail";
  });
  $("#restart-robot").addEventListener("click", async () => {
    const b = $("#restart-robot");
    b.disabled = true;
    const r = await post("/api/restart", {});
    b.disabled = false;
    if (r) {
      // Watch it go down and come back.
      for (const ms of [1000, 3000, 6000, 10000, 20000, 40000]) setTimeout(serviceLoad, ms);
    }
  });
  // Phones: wrap long lines rather than scroll sideways.
  if (window.matchMedia("(max-width: 600px)").matches) {
    $("#log").classList.add("wrap");
    $("#log-more").textContent = "Less detail";
  }
  serviceLoad();
  logLoad(false);
  setInterval(() => { if (!document.hidden) serviceLoad(); }, 15000);
  setInterval(() => { if (!document.hidden && $("#log-follow").checked) logLoad(true); }, 5000);
}
