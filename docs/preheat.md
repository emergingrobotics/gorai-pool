# Pre-heating and pool readings: design

Status: **built** (`services/thermostat/preheat.go`); on in `robot.json` with swimming
window `14:00-18:00`. Two parts:

1. **Trustworthy pool readings** (config only): wait 5 minutes of flow before a
   temperature counts, in the sampler and the thermostat.
2. **Pre-heating** (thermostat code): start `heat_program` early enough that the pool
   is at PTT when a swimming window opens, within a cap.

Part 2 plans from pool readings, so it depends on Part 1: before it, night readings
were ~2 °F low.

All times are the robot's local time (`America/Regina`, UTC−6, no DST).

## What the history shows (2026-11-27 to 2026-12-02)

From the heat pump's inlet temperature while water flows (0.5 °C steps), pump speed and
flow, compressor state. See [heating.md](heating.md) for the pool and energy numbers.

### Heating rate

| Run | Pump | Pool | Rate |
|---|---|---|---|
| Nov 27 12:00–17:00 | 32.5% / 30 gpm | 85.6 → 87.8 °F | **~0.55 °F/h** |
| Nov 28 12:00–14:00 | 32.5% / 30 gpm | 84.7 → 85.9 °F | ~0.6 °F/h |
| Nov 28 14:00–20:00 | 40% / 35 gpm | 85.9 → 87.8 °F | ~0.35 °F/h (air cooling) |
| Nov 28 20:00 – Nov 29 06:00 | 40% / 35 gpm | 87.8 → 88.7 °F | **~0.1 °F/h** (air ~20 °C) |
| Dec 1 14:52–17:30 | 32.5–50% / 30–43 gpm | flat at 85.1 °F | < 0.3 °F/h |
| Nov 27 17:00 → Nov 28 12:00, pump off | — | 87.8 → 84.3 °F | **−3.5 °F overnight** |

- **Pump speed does not buy heat.** Heat pump output is ~25–32 kW at every flow from 20 to
  43 gpm; more flow only lowers the rise across it. Air temperature and compressor speed
  matter more. `TemperatureUp` runs at 32.5% (30 gpm, ~110 W): keep it.
- **Losses are about half the input by day, nearly all of it by night.** 27 kW into
  ~9,800 gal would be ~1.1 °F/h with no losses.
- **Night heating barely beats losses**, so pre-heating has to be capped, not allowed to
  run all night to close a big gap.

### Readings settle in 1–4 minutes, not 30 seconds

Around every pump start, the inlet reading at first is water that sat in the pipe and
heat pump, then moves to pool temperature:

| Start | Inlet after flow starts (minute: °C) |
|---|---|
| Nov 28 03:00 (sample) | 0: 27, 1: 28.5, 3: 29 |
| Dec 2 01:00 (sample) | 0: 27.5, 1: 27.5, 3: 28.5 |
| Nov 27 12:01 (run) | 0: 30, 2: 30, 4: 29.5, then flat for 3 h |
| Nov 29 10:01, Nov 28 12:00, Dec 1 14:52 (runs) | flat from minute 0 |

No long run changed after minute 4. The pipes are short; the lag is mostly the heat
pump's own reading (it reports through the vendor cloud, about every 30 s–2 min).

The sampler takes the first reading made **30 s** after flow (`min_flow_time: "30s"`) and
each sample flows ~2 minutes, so night samples record pipe water: Dec 2 01:00 and 05:00
recorded 27.5 °C with 28.5 °C two or three minutes later. **Night samples read ~1 °C
(~2 °F) low.** By day the pipe can be sun-warmed and read high instead (the 32 °C
startup sample on Dec 1 at 17:42; 29.5 °C an hour later).

## Part 1: wait 5 minutes of flow (config only)

| `robot.json` | Now | New | Why |
|---|---|---|---|
| sampler `min_flow_time` | `30s` | **`5m`** | first reading that counts is pool water |
| sampler `max_wait` | `5m` | **`8m`** | must exceed `min_flow_time` (validated), with room for the reading to arrive |
| thermostat `min_flow_time` | `30s` | **`5m`** | `ptt_reached` must not trust a sun-warmed pipe at the start of a run and stop it at once |

- Cost: each hourly sample flows ~7 minutes instead of ~2 at `Gorai` (19%, ~50 W):
  ~4 Wh per sample, ~100 Wh a day. The heat pump stays off during samples, as now.
- The thermostat's `samplerBusyMax` (10 m: a `sample_started` with no end counts as over)
  stays above the 8 m `max_wait`; no change needed.
- Both validators already accept these values; no code change.
- Deploy: commit, `make aws-publish aws-install`. The robot restarts and takes a startup
  sample with the new timing; a heating run in progress resumes (`heat_run` in KV).
- Effect: overnight pool readings rise ~1 °C to the truth, so PTT − 1 °F starts and the
  pre-heat estimate below start from the real gap.

## Part 2: pre-heating (thermostat)

### Behaviour

On every clock tick, with `preheat` on, the pump off, and now outside a swimming window:

1. **Next window:** the start of the next swimming window today, from today's override
   if set, otherwise `swim_windows`; after the last window of the day, tomorrow's first
   from `swim_windows` (an override is set on the day, so tomorrow has none yet).
2. **Hours needed:** `(PTT − pool °F) / heat_rate × preheat_margin`; zero when the pool is
   already above PTT − `restart_margin_f`.
3. **Start time:** `window start − min(hours needed, preheat_max)`.
4. **At or after the start time** (and before the window): start `heat_program` and
   record the run as ours, of kind `preheat`, targeting that window.
5. **Too far to go:** if the hours needed exceed `preheat_max`, still start at the capped
   time and send a `preheat_short` event with the temperature expected at window start.

Same preconditions as a swim-window start: a pool reading no older than
`max_sample_age`, a recent pump reading, the start/stop cooldowns, the sampler not busy.

At the window start the pre-heat run simply becomes the swim-window run; the existing
rules carry on (stop at PTT, restart at PTT − 1 °F, stop when the window ends). If the
pool reaches PTT before the window, `ptt_reached` stops the pump as now and the swim-window
restart rule takes over.

Pre-heat time counts toward the day's filtration (it is pump run time like any other).

### Changes to the existing rules

| Where | Change |
|---|---|
| `evaluateLocked`, `no_swim_window` stop | Not for our own `preheat` run before its target window starts. Otherwise the 21:00–09:00 no-swim window would stop a 07:00 pre-heat on the next tick. |
| `evaluateLocked`, `swim_window_ended` stop | "our run and not in a swim window" becomes "our run, not in a swim window, and not a `preheat` before its target window". |
| `heat_run` in KV | JSON `{started, kind: "heat"\|"preheat", ready_by}` instead of a bare RFC3339 time, so a restart resumes a pre-heat with its target. Still read the bare form (kind `heat`). |
| `swim_today` override | Setting no windows for today also cancels a pre-heat for today (and stops one in progress, as `swim_window_ended`). |
| `alerts.yml` | `PumpRunningInNoSwimWindow` gains `and thermostat_preheating == 0`, or every pre-heat warns. |

### Config (`thermostat` attributes)

```json
"preheat": true,            // off by default in code; on in robot.json
"heat_rate_f_per_h": 0.45,  // starting estimate; replaced by the learned rate (below)
"preheat_margin": 1.2,      // pad the estimate 20%
"preheat_max": "6h"         // never start more than 6h before a window: no all-night runs
```

Validation: `heat_rate_f_per_h` in (0, 3]; `preheat_margin` in [1, 3]; `preheat_max` in
[0, 12h]; `preheat` needs `heat_program` and at least one swimming window.

With the `14:00-18:00` window the earliest start is 08:00: at most 08:00–18:00, ~10 h of
heating a day, the warmest part of it.

### Learning the heating rate

At the end of each of our own runs (`heat` or `preheat`):

- Measure from the first pool reading taken 5 minutes after flow began (`min_flow_time`)
  to the last one before the stop.
- Use it only if the run lasted at least 3 h and the pool rose at least 1 °C (the 0.5 °C
  steps make shorter runs noise).
- Fold the °F/h into a running average (`new = 0.7 × old + 0.3 × run`), clamped to
  0.1–2 °F/h, saved in KV `heat_rate` (bucket `gorai_pool_thermostat`) and used instead of
  `heat_rate_f_per_h` from then on.

One rate to start. If estimates keep coming up short in the morning, split it later by
start time of day.

### What it publishes

| Field (`thermostat` data; `thermostat_*` in VictoriaMetrics) | Meaning |
|---|---|
| `preheating` | 1 while our `preheat` run is on, before its window |
| `preheat_start_at_s` | the planned start, Unix seconds (0 when none is planned) |
| `preheat_ready_by_s` | the window start it plans for |
| `heat_rate_f_per_h` | the rate in use (learned or configured) |
| `expected_f_at_ready` | pool temperature expected at the window start |

| Event | When |
|---|---|
| `preheat_started` | pre-heat begins: pool °F, hours needed, rate, ready_by |
| `preheat_short` | the gap needs more than `preheat_max`: expected °F at ready_by |
| `heat_rate_learned` | a run updated the rate: run's °F/h, new average |

`pool-watch` shows e.g. `preheat 08:10 (3.1 h at 0.48 °F/h) → 88 °F by 12:00`.

Command `preheat_today` `{ "set": false }` skips pre-heating for the rest of today (saved
in KV like `swim_today`); `{ "set": true }` undoes it.

### Worked example: Dec 2/3, window 14:00-18:00

The hourly samples said 81.5 °F; with Part 1 it reads about 83 °F. 5 °F at 0.45 °F/h
= 11.1 h, × 1.2 = 13.3 h: more than `preheat_max`, so it starts at 08:00 and sends
`preheat_short`, expecting ~85.7 °F at 14:00. The run continues through the window and
should be near 88 °F by its 18:00 end. The next day, after ~3 °F overnight loss, the gap
is ~3 °F: ~8 h, so 08:00 again, close to 88 °F by 14:00.

## Tests

Fake clock, pump and heat pump, as in the existing thermostat harness:

- Pre-heat starts at the computed time, not a tick before.
- A gap bigger than `preheat_max` starts at the cap and sends `preheat_short`.
- The no-swim window does not stop our pre-heat; it still stops anyone else's run.
- `swim_window_ended` does not stop a pre-heat before its window; does after the window.
- PTT reached before the window stops the pump; the window restarts it at PTT − 1 °F.
- A restart during a pre-heat resumes it (new `heat_run` JSON); the old bare-time value
  still loads as kind `heat`.
- `swim_today` with no windows cancels and stops a pre-heat; `preheat_today` false skips.
- The rate learner ignores runs under 3 h or under 1 °C, and clamps.
- `preheat` false changes nothing (all existing tests pass unchanged).

## Not in scope

- Weather-driven rates: needs a real provider for [weather.md](weather.md); the learned
  rate stands in for now.
- Changing pump speed: it does not change the heat output (above).
- A solar cover would cut the overnight loss, mostly evaporation, by more than any of this.
