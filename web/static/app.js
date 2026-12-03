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
function confirmRestart(message) {
  return new Promise((resolve) => {
    const box = $("#confirm");
    $("#confirm-text").textContent = message;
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
      if (!(await confirmRestart(data.message))) {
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

async function applySetting(el, key, value) {
  el.disabled = true;
  const reply = await post("/api/setting", { key, value });
  el.disabled = false;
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

function spark(points, ptt) {
  const svg = $("#spark");
  if (!svg) return;
  svg.innerHTML = "";
  if (!points || points.length < 2) {
    field("spark_range", "no readings yet");
    return;
  }
  const t0 = points[0].t, t1 = points[points.length - 1].t;
  let lo = Math.min(...points.map((p) => p.f)), hi = Math.max(...points.map((p) => p.f));
  if (ptt) { lo = Math.min(lo, ptt); hi = Math.max(hi, ptt); }
  if (hi - lo < 2) { lo -= 1; hi += 1; }
  const x = (t) => ((t - t0) / Math.max(1, t1 - t0)) * 300;
  const y = (f) => 56 - ((f - lo) / (hi - lo)) * 52;
  const ns = "http://www.w3.org/2000/svg";
  if (ptt) {
    const l = document.createElementNS(ns, "line");
    l.setAttribute("x1", 0); l.setAttribute("x2", 300);
    l.setAttribute("y1", y(ptt)); l.setAttribute("y2", y(ptt));
    svg.appendChild(l);
  }
  const pl = document.createElementNS(ns, "polyline");
  pl.setAttribute("points", points.map((p) => `${x(p.t).toFixed(1)},${y(p.f).toFixed(1)}`).join(" "));
  svg.appendChild(pl);
  field("spark_range", `${Math.min(...points.map((p) => p.f)).toFixed(1)}–${Math.max(...points.map((p) => p.f)).toFixed(1)}°F`);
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
    let s = h.held_off ? "Heat pump held off" : h.power ? `Heat pump on, ${h.state}` : "Heat pump off";
    if (h.compressor) s += ` · compressor ${h.compressor_pct ?? ""}%`;
    if (h.target_f) s += ` · target ${h.target_f}°F`;
    if (h.air_f) s += ` · air ${h.air_f}°F`;
    field("heat_pump", s);
  }
  const today = st.swim_today || [];
  let t = today.length ? today.join(", ") : "No swimming today";
  if (st.swim_override) t += " (today only)";
  if (st.in_swim_window) t += " · swimming window now";
  field("swim_today", t);
  const clear = $("#clear-today");
  if (clear) clear.hidden = !st.swim_override;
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
  const en = $('input[data-setting="enabled"]');
  if (en && !en.disabled && document.activeElement !== en) {
    en.checked = !!st.enabled;
    en.dataset.applied = JSON.stringify(!!st.enabled);
  }
  spark(st.history, st.ptt_f);
}

if (page === "pool") {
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
