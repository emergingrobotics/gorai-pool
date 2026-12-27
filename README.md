# gorai-pool

A [GoRAI](https://github.com/emergingrobotics/gorai) robot for a backyard pool. To
start, it is a **data-collection bot**: it reads the pool pump and the heat pump from
their vendor clouds, publishes both on the gorai NATS bus, and records every reading
into [VictoriaMetrics](https://victoriametrics.com/) for graphing and analysis.

| Part | What it does |
|---|---|
| [`gorai-pentair`](https://github.com/emergingrobotics/gorai-pentair) `sensor/pentair-pump` | Pentair IntelliFlo 3 pump: power, speed, flow, running program, alarms. WebSocket push plus a 60s poll. |
| [`gorai-aquatemp`](https://github.com/emergingrobotics/gorai-aquatemp) `sensor/aquatemp` | Aqua Temp heat pump: water/air/coil temperatures, compressor, operating state, faults. Polled every 2m. |
| `services/clock` `clock/tick` | Time tick on `gorai.pool.clock.data`, on the minute, in UTC and local time. |
| `services/thermostat` `thermostat/pool` | Pool thermostat: stops the pump once the pool reaches its target (PTT), after the day's minimum filtration. See [Pool thermostat](#pool-thermostat). |
| `services/sampler` `sampler/pool` | Hourly pool sample: briefly runs the `Gorai` pump program (heat pump off) so the heat pump reads real water temperature. See [Hourly pool sample](#hourly-pool-sample). |
| `services/recorder` `recorder/victoriametrics` | Subscribes to the pump, heat pump and sampler subjects and writes them to VictoriaMetrics. |
| `services/weather` `weather/conditions` | Weather conditions tick, specified in [docs/weather.md](docs/weather.md). Built but **not in `robot.json`** until a data source is chosen. |

The robot does not embed NATS. It connects to a **separate, external NATS bus**
(`NATS_URL`, default `nats://localhost:4222`), so the bus outlives robot restarts and
other robots, dashboards or the [gorai-mcp](https://github.com/emergingrobotics/gorai-mcp)
server can share it.

Disclaimer: This works for me — that's the entire guarantee. Built with AI in the loop, so check your own biases before you love it or hate it on principle. Use at your own risk, fork freely, and don't @ me when it explodes. (But do drop me a note if it helps — pay it forward.)

## Quick start: the pool host

The robot runs on the pool host (er-pool) as systemd services: NATS (JetStream),
VictoriaMetrics (2-year retention), the robot, and monitoring (node_exporter, vmalert,
Alertmanager; see [Monitoring and alerts](#monitoring-and-alerts)). All start at boot and
restart whenever they exit. No Docker. Details: [Running on the pool host](#running-on-the-pool-host-systemd).

```bash
cp .envrc.example .envrc     # logins + GORAI_POOL_HOST / _CPU / _DATA_DIR (.envrc is gitignored)
make install-services        # once (sudo password on the host)
make deploy                  # after every change to the code or robot.json
make watch HOST=nano1        # live view (Ctrl-C to quit)
make host-status             # the three services
make host-logs               # follow the robot's journal
make sample-now HOST=nano1   # run a pool sample now and watch it
```

### Runbook

1. **Update:** `make deploy` cross-compiles this checkout, validates `robot.json` on the
   host and restarts the robot. JetStream state (filtration time, swim overrides) and
   metrics are kept.
2. **Watch:** `make watch HOST=nano1` in a terminal (or a `tmux`/`screen` pane). Times are
   in the `timezone` from `robot.json`. Expect:
   - `PP` a pump line when it starts/stops or changes program, and once a minute while it runs
   - `HP` a heat pump line every 2 minutes
   - `--` a separator at the top of every hour, then `SM sample OK ...` within ~2 minutes
   - `!!` anything that needs attention (below)
3. **Check later:** vmui (`make tunnel HOST=nano1`, then <http://localhost:18428/vmui>) graphs everything
   (`sample_pool_temp_c` is the hourly pool temperature).
4. **Stop:** `ssh nano1 sudo systemctl stop gorai-pool` (no password needed). Stopping
   mid-sample is safe: the robot gets 3 minutes to stop `Gorai` and turn the heat pump
   back on, and finishes the job on its next start if it could not. It starts again at
   the next boot unless disabled (`sudo systemctl disable gorai-pool`, password).

What a `!!` line means:

| Watcher line | Meaning | Do |
|---|---|---|
| `heat_pump_restore_failed` (red background) | A sample turned the heat pump off and could not turn it back on | Check the heat pump in the Aqua Temp app and turn it on |
| `pool-pump source_down reason=reauth_required` | The Pentair session is dead or the password was rejected | Set `PENTAIR_PASSWORD` in `.envrc`, `make install-services` |
| `heat-pump source_down reason=auth_failed` | Aqua Temp rejected the login | Fix `AQUATEMP_PASSWORD`, `make install-services` |
| `source_down reason=connect_failed` / `api_error` | Vendor cloud unreachable; retrying on its own | Nothing, unless it lasts |
| `sample FAILED ... TIMED OUT` | No valid heat pump reading within 5 min (pump and heat pump were still restored) | One-off: ignore. Every hour: `Gorai`'s speed may be too low for the heat pump's flow switch |
| `sampler sample_skipped reason=...` | A sample did not run (device unavailable, or one already running) | Usually transient |
| `no ... messages for ...` | A device, or the robot itself (`clock tick`), went quiet | `make host-status`, `make host-logs` |
| `lost the NATS bus` | The host's NATS is down or restarting | `make host-status` |

The logins reach the host only through `make install-services` (`/etc/gorai-pool/env`);
`make deploy` copies just the binary and `robot.json`.

## Running on AWS (er-pool)

`er/aws/servers/terraform/pool.tf` builds **er-pool**: an Ubuntu 24.04 arm64 instance
with no inbound ports (SSM only; ssh runs over SSM, `Host er-pool` with `ssm-ssh`) that runs the same systemd services and
doubles as a dev box. **Every step is explicit; nothing starts the robot on its own:**

```bash
make aws-env       # PENTAIR_*/AQUATEMP_* from .envrc -> SSM SecureString /er/pool/gorai-pool-env
make aws-publish   # build the committed HEAD (clean export, GOWORK=off; uncommitted work is
                   # never published) and copy it (arm64 binary, robot.json, installer,
                   # VERSION) to s3://er-gorai-pool-<account>/release/. Installs nothing.
make aws-install   # er-pool installs the published release + logins (via SSM). Never starts,
                   # stops, enables or disables the robot; a running robot is restarted only
                   # if the release changed it.
make aws-start     # enable + start the robot: from now on it drives the pump
make aws-stop      # stop + disable it (stays off across reboots and later installs)
make aws-status    # robot, NATS, VictoriaMetrics, monitoring, dev bootstrap; the release
make aws-alerts    # what is firing (Watchdog always is) and the silences
make aws-test-alert  # a test warning through Alertmanager: proves delivery to your phone
make watch HOST=<pool-host>   # over an ssh tunnel (ssh over SSM): NATS listens on er-pool's localhost only
make tunnel HOST=<pool-host>  # NATS on localhost:14222, vmui on http://localhost:18428/vmui until Ctrl-C
```

The AWS key and the GitHub token are sops-encrypted and unlocked by the YubiKey. Each
`aws-*` command re-runs itself under `withaws`, so the whole command (even
`make aws-publish aws-install`) asks for **one PIN + touch**; `--profile` is dropped
inside it, because with it the CLI ignores that key and asks again.
`scripts/aws-ssm.sh` and `scripts/aws-web-cognito.sh` wrap themselves the same way
when run directly. `make release V=vX.Y.Z` runs under `withgh`: one PIN + touch
for the fetch, the atomic push of main + the tag (git over HTTPS with the token),
and `gh run watch` of the release build.

At first boot er-pool installs NATS, VictoriaMetrics and, if a release and the logins
are already published, the robot, but leaves the robot stopped and disabled. A rebuilt
instance installs whatever is in S3, so publish with `make aws-publish`, not
`make deploy`, for er-pool. Only one robot may drive the pump: `make aws-start` only
while nano1's `gorai-pool` is stopped and disabled.

### Control web site

`https://pool.emergingrobotics.ai` (Cognito login, `pool` group): the pool's state, robot
on/off, swimming temperature and windows, every other setting, and every earlier
`robot.json` with Restore. It runs on er-pool next to the robot; `make aws-publish
aws-install` ships and updates it. See [web/README.md](web/README.md) and
[web/VISION.md](web/VISION.md).

With the site installed, `robot.json` on the host lives in `/opt/gorai-pool/conf/` and a
deploy **merges** the release's `robot.json` with the settings people changed on the site
(`pool-web render`) instead of overwriting them; every replaced version is kept.

```bash
make aws-web-cognito      # once: Cognito group + app client, site settings into SSM
make aws-ports            # what listens on er-pool, what the security group lets in
make web-run HOST=<pool-host>   # local read-only preview against er-pool's data (ssh tunnel)
```

## Local testing (Docker)

Docker is only for trying things on a dev machine; never run it on the pool host as well,
or two robots drive the same pump. `compose.yaml` runs the same three pieces locally:

```bash
make stack-up             # build the robot image and start NATS, VictoriaMetrics and the robot
make watch                # live view of the local bus
make stack-status         # containers, recorder health, latest value of every series
make stack-logs           # follow the robot's own log
make stack-down           # stop (data stays in ./data)
```

Or just the bus and the database in Docker, with the robot from `go build`:

```bash
make nats-up              # NATS (JetStream) on :4222, data in ./data/nats
make vm-up                # VictoriaMetrics on :8428, data in ./data/vm
make run                  # reads .envrc; connects to NATS_URL; dashboard on :10101
```

- The local stack restarts on failure but not at boot: start it when you need it.
- Data lives in `POOL_DATA_DIR` (`./data/nats`, `./data/vm`). Every container runs as
  `POOL_UID:POOL_GID`, so those files stay yours.
- The robot mounts `~/.config/pentair` (the `pentair` CLI's session cache), so with a live
  session the Pentair password can stay empty.
- Host ports are in `.envrc`: NATS `NATS_PORT`, NATS monitor `8222` (localhost only),
  VictoriaMetrics `8428`, dashboard `10101` (localhost only).
- `.envrc` is never copied into the image (`.dockerignore`). It is direnv-compatible
  (`direnv allow`), but the `make` targets read it directly, so direnv is optional.
- **The local robot drives the real pump and heat pump** (same Pentair and Aqua Temp
  accounts). Stop the pool host's robot first, or point the local one at test devices.

## Looking at the data

Open **vmui**: `make tunnel HOST=<pool host>` and <http://localhost:18428/vmui> (NATS and
VictoriaMetrics listen on the pool host's localhost only; set `NATS_LISTEN`/`VM_LISTEN=0.0.0.0`
in `INSTALL_ENV` to open them to the network, and anyone who can reach NATS can run the pump),
or <http://localhost:8428/vmui> for the local Docker stack. Try:

```promql
pool_pump_power_w                         # pump power, W
pool_pump_flow_gpm                        # flow
heat_pump_inlet_temp_c                    # water in (raw; see pool_temp_c)
heat_pump_pool_temp_c                     # water temperature, only when flow makes it trustworthy
heat_pump_state                           # 0 off, 1 idle, 2 heating, 3 cooling, 4 defrosting
increase(pool_pump_events_total[1d])      # run changes, alarms, source up/down per day
heat_pump_inverter_input_v * heat_pump_compressor_current_a   # rough compressor W (no fan/controls)
increase(heat_pump_energy_total_kwh[1d])  # heat pump energy per day (Z06; probably kWh, unverified)
heat_pump_real_power_raw                  # Z04 as reported; unit unverified
```

Point at another bus or VictoriaMetrics with
`NATS_URL=nats://host:4222 VM_URL=http://host:8428 make run`.

**NATS:** `robot.json` sets `"external": true`, so the robot never starts its own
server, even for a `localhost` URL; if no bus is reachable it fails at startup rather
than silently creating one. Any NATS 2.10+ server with JetStream enabled works
(the components register on the mesh through JetStream KV). `make nats-up` is just
a convenient local one; if another bus already holds `:4222` (for example
`gorai-pentair`'s `make nats-up`), skip it and use that bus.

**Startup never depends on the clouds.** Both components (v0.2.0+) log in in the
background: if Pentair or Aqua Temp is unreachable the robot still starts, the clock
and the other device keep running, and the failing one publishes
`source_down`/`connect_failed` and retries with backoff. A rejected login publishes
`source_down` (`reauth_required` for the pump, `auth_failed` for the heat pump) once and
is not retried, so a wrong password cannot lock the account; fix it and restart.

## Hourly pool sample

The heat pump only measures pool water while water flows past it. So at the top of
every hour (`at_minute`) the `sampler` service takes a sample:

- **Pump already running** (any program): nothing is changed. The current pump and
  heat pump readings are recorded as an `observed` sample.
- **Pump off**: a `forced` sample.
  1. Note whether the heat pump is on, and turn it off, so the flow does not start
     its compressor for a minute or two (short-cycling).
  2. Start the pump program **`Gorai`** (a manual program in the Pentair app, at the
     lowest speed that still trips the heat pump's flow switch).
  3. Wait for a pump reading with flow and a heat pump reading with valid water
     temperature, at most `max_wait` (8m). A temperature only counts once water has
     flowed for `min_flow_time` (5m; the heat pump's reading lags 1–4 minutes behind
     the water, see [docs/preheat.md](docs/preheat.md)), so it is pool water rather than water that sat
     in the pipe. Once water moves, the heat pump is asked for a fresh poll every 30s
     instead of waiting for its 2m interval. The recorded pump flow and power are the
     latest reading, i.e. settled rather than priming values.
  4. Stop `Gorai`, then turn the heat pump back on if it was on before.

**No-sample windows** (`no_sample_windows`, in `timezone`; `["20:00-08:00"]` in
`robot.json`, none by default; Settings page, *Hourly sample*): no forced sample starts the
pump there, scheduled or startup; each skipped hour sends a `sample_quiet` event instead. An
observed sample (the pump already running) is still recorded, and `make sample-now` still
samples. Air temperature does not depend on samples: the heat pump component reports
`ambient_temp_c` every `poll_interval` (`heat_pump_ambient_temp_c`). `check-config` refuses
windows that overlap a swimming window or the `preheat_max` before one (the thermostat acts
only on a sample at most `max_sample_age` old), or a `timezone` other than the thermostat's.
A one-day override (`make swim-today`) is not checked against them: a pre-heat for an early
override window waits for the first sample after the no-sample window ends.

**On robot start** (`sample_on_start`, default true) a sample is also taken as soon as
both the pump and heat pump report fresh readings (waiting at most `startup_wait`, 10m),
so a restart is not blind to the pool temperature until the next `at_minute`. It runs
after any leftover cleanup (below), and is dropped if a scheduled or manual sample
has already run.

Cleanup (step 4) always runs, even if a step fails or the robot is stopping, and is
retried; the systemd unit gives it a 3-minute stop timeout. A marker in
NATS JetStream KV records a sample in progress, so after a crash the robot finishes
the cleanup on its next start. If the heat pump's state can't be read, no forced sample
runs (it could not be restored correctly).

A first live run took 83s: the pump primed for ~40s (about 1,100 W), water flowed
at +44s, the heat pump reported pool water at +74s with its compressor off throughout,
and both were back to normal at +83s.

Each sample is one message on `gorai.pool.sampler.data`, recorded as `sample_*`:

| Field | Notes |
|---|---|
| `mode` | `observed` (0) or `forced` (1) |
| `trigger` | `schedule` (0), `manual` (1) or `startup` (2) |
| `ok` | Both readings arrived |
| `pool_temp_c`, `inlet_temp_c`, `outlet_temp_c`, `ambient_temp_c` | From the heat pump reading used |
| `flow_gpm`, `power_w`, `speed_pct` | The latest pump reading, from when the temperature was taken |
| `timed_out`, `pump_stopped`, `heat_pump_was_on`, `heat_pump_restored` | Forced samples |
| `pump_reading_after_s`, `heat_pump_reading_after_s`, `run_s` | Forced samples |

Events on `gorai.pool.sampler.event`: `sample_started`, `sample_done`,
`sample_incomplete`, `sample_skipped` (with `reason`), `sample_quiet` (in `no_sample_windows`), `sample_recovered`, and
**`heat_pump_restore_failed`**, which means the heat pump may have been left off.

```bash
make sample-now                    # run a sample now and watch it
```

`sample_pool_temp_c` in vmui gives an hourly pool temperature.

## Pool thermostat

Two targets:

- **HPTT**, the heat pump's own target, set high (`hptt_c` in `robot.json`, 40°C = 104°F).
  The heat pump then heats hard whenever water flows. The thermostat keeps it there:
  whenever a heat pump reading shows another target (at start-up, or after a change in
  the Aqua Temp app) it sends the heat pump `set_temperature`, at most every 10 minutes
  (`hptt_set` / `hptt_set_failed` events). Leave `hptt_c` out to manage HPTT in the app
  instead. It must be above PTT. Why high: the compressor seems to slow as the water nears
  HPTT (full speed only with HPTT ≥ 5°C, setting `H35`, above the water; 62 Hz at 32.2°C, 70 Hz at 34.4°C).
- **PTT**, the pool target (`ptt_f` in `robot.json`, 88°F). The `thermostat` service
  stops the pump once the pool reaches it.

The heat pump only heats while the pump runs, so pump run time is what spends the
energy. The thermostat:

1. Trusts a pool temperature only when the heat pump reports water flowing and valid
   water temperatures, the reading is at most `max_reading_age` (10m) old, and water
   has flowed for `min_flow_time` (5m), so it is pool water, not pipe water.
2. When such a reading is at or above PTT while a program runs, sends the pump
   `stop`. The check repeats each time water flows.
3. **Filtration first**: it does not stop a program until the pump has run the day's
   filtration (below) today, in the robot's `timezone`. Until then it publishes
   `stop_deferred` and the pump keeps filtering, with the heat pump off. Run time is
   counted from the pump's readings (any program: heating, samples, schedules) and kept
   in NATS KV across restarts.
4. **Heat pump on only while heating** (below), and leaves the sampler's forced sample
   (and its `Gorai` program) alone. After a stop it waits `stop_cooldown` (3m) before
   trying again.

### Filtration

`filter_windows` (`["10:00-14:00"]`; Settings page, *Filtration*) sets the day's
filtration: **their total length** (4 h). The robot does not rely on Pentair schedules:

- In a filtration window, with the pump off and today's run time short of that, it starts
  `heat_program` (`filter_started`), heat pump **off**, and stops it once the day's run
  time is met (`filter_met`), inside the window or after it. Pump time from heating
  earlier in the day counts, so after a long heat it may not run at all, or only to make
  up the rest.
- **Heating comes first**: when heating is wanted during a filtration run (a cold pool in
  a swimming window, a pre-heat due), the run becomes a heating run (same program, no
  pump command; `heat_started`/`preheat_started` with `from_filter`) and the heat pump
  comes on. Its time still counts as filtration.
- If the pump stops mid-run (someone, a power cut) it is started again while in the window,
  after `start_cooldown`.
- Windows must not cross midnight (run time is counted per local day). They may overlap
  any other window. Robot off: no filtration runs (hands-off).
- Without `filter_windows`, `min_filter_hours` (default 0) only holds stops back and the
  robot starts no filtration; the two cannot be set together.
- State: `filtering`, `filter_windows`, `filter_s`, `min_filter_s`, `filter_met`.

### Heat pump power

Left on, the heat pump heats through every pump run, filtration included. So the
thermostat switches it (`set_power`) **on only while it is heating the pool**:

- **On**: the robot is enabled, the pool is below PTT, and either the thermostat's own
  heating run is on (a swimming window's, or a pre-heat still wanted for its window), or
  some other program runs the pump inside a swimming window.
- **Off** at every other time: the robot switched off, no swimming today (`make swim-today
  W=none`), the no-swim window, filtration (the robot's own runs, or schedules) outside
  swimming windows, the pool at PTT, a run held on only for filtration (`stop_deferred`).
- Someone turning it on in the Aqua Temp app is undone; to heat, use a swimming window.
- Power commands are at least 5 minutes apart (the compressor's sake), and none during a
  sample or until a heat pump reading taken after it (the sampler switches it off and back
  as it found it).
- Events `heat_pump_on` / `heat_pump_off` (with `reason`), `heat_pump_power_failed`. State
  `heat_pump_power`, `heat_pump_wanted` and `heat_pump_why` (the reason). Alert
  `HeatPumpHeatingWhenNotWanted` fires if it heats for 15m while not wanted.

The heat pump reads in 0.5°C steps, so 88°F (31.1°C) trips at the 31.5°C reading
(88.7°F); set 87.8°F to stop at 31.0°C.

### Swimming windows

Daily time ranges in the robot's `timezone`, set in `robot.json` as `"HH:MM-HH:MM"`
lists (a range may cross midnight; the two kinds must not overlap):

| Window | `robot.json` | What the thermostat does |
|---|---|---|
| Swimming | `swim_windows` (`14:00-18:00`) | If the pump is off and the pool is at or below PTT − `restart_margin_f` (1°F, so 87°F: the 30.5°C reading), starts `heat_program` (`TemperatureUp`, a manual program, so it runs until stopped). The PTT stop above ends the run. A run it started is stopped when the window ends, even across a robot restart (saved in KV as `heat_run`; a run replaced by another program is no longer its own). |
| Never swimming | `no_swim_windows` (`21:00-09:00`) | Never starts the pump, except to pre-heat (below) or to filter in a filtration window that overlaps it. Stops any running program (Pentair schedules included; not its own pre-heat or filtration run), whatever the temperature, once the day's filtration is met. |
| Neither | | Only the PTT stop. |

- With the pump off, the only pool temperature is the sampler's hourly reading, so a cold
  pool is noticed at most an hour late; a reading older than `max_sample_age` (90m) never
  starts heating. The sampler keeps sampling in every window.
- The sampler's `Gorai` program and a sample in progress are always left alone.
- After a start it waits `start_cooldown` (10m) before starting again.

**Today only.** Change the swimming windows for the rest of today's local date; at
midnight it goes back to `swim_windows`. The override is kept in the thermostat's KV
bucket (`swim.<date>`), so a restart keeps it. Windows must end the same day and stay
clear of `no_swim_windows`. Shortening the window while a heating run it started is on
stops that run (`swim_window_ended`), once filtration is met.

```bash
make swim-today W=12:00-14:00              # today: swim noon to 2pm
make swim-today W=10:00-11:00,15:00-17:00  # two windows today
make swim-today W=none                     # no swimming (no heating) today
make swim-today W=clear                    # back to swim_windows today
make swim-today                            # show today's windows
```

(These send `{"command":"set_swim_today","windows":["12:00-14:00"]}` and
`{"command":"clear_swim_today"}` on `gorai.pool.thermostat.command`.)

### Pre-heating

With `preheat: true` the thermostat starts `heat_program` before a swimming window so the
pool is at PTT when it opens ([docs/preheat.md](docs/preheat.md) has the data behind it):

- With the pump off and outside a swimming window, it plans for the next window's start
  (today's override or `swim_windows`, else tomorrow's): `(PTT − pool °F) / rate ×
  preheat_margin` hours before it, but never more than `preheat_max` (6h) before. With
  `14:00-18:00` that is 08:00 at the earliest.
- Only when the pool is at or below PTT − `restart_margin_f`, from a reading at most
  `max_sample_age` old, with the same cooldowns as a swim-window start.
- That run is not stopped by the no-swim window or for being outside a swimming window
  until its window starts; then it is that window's run (PTT stop, ends with the window).
  Reaching PTT first stops it as usual. If the window goes away (`make swim-today W=none`,
  `preheat_today`) the run is stopped (`preheat_cancelled`), once filtration is met.
- When the gap needs more than `preheat_max` it still starts at the cap and sends
  `preheat_short` with the temperature it expects at the window start.
- The rate starts at `heat_rate_f_per_h` (0.45 °F/h, from the history) and is learned from
  each of its own runs of 3h or more that rose 1 °C or more: `0.7 × old + 0.3 × run`,
  clamped to 0.1–2 °F/h, saved in KV (`heat_rate`).
- Skip it for the rest of today:
  `nats req gorai.pool.thermostat.command '{"command":"preheat_today","set":false}'`
  (`"set":true` undoes it; saved in KV as `preheat_skip.<date>`).

State is published every minute on `gorai.pool.thermostat.data` and recorded as
`thermostat_*` (`ptt_f`, `pool_temp_c`, `at_target`, `filter_s`, `filter_met`,
`pump_running`, `in_swim_window`, `in_no_swim_window`, `heating_run`, `filtering`, `preheating`,
`heat_rate_f_per_h`, `hptt_c`, `heat_pump_target_c` (as the heat pump reports it), and while a pre-heat is planned `preheat_start_at_s`,
`preheat_ready_by_s`, `preheat_need_h`, `expected_f_at_ready`, `preheat_short`). Events on
`gorai.pool.thermostat.event`: `heat_started`, `preheat_started`, `preheat_short`, `filter_started`,
`start_failed`, the reason for a stop (`ptt_reached`, `no_swim_window`,
`swim_window_ended`, `preheat_cancelled`, `filter_met`) followed by `pump_stopped` or `stop_failed`,
`stop_deferred` (with the stop it held back in `deferred`), `ptt_changed`,
`swim_windows_changed`, `preheat_today`, `heat_rate_learned`, `hptt_set`, `hptt_set_failed`,
`hptt_changed`. `get_state` also returns `swim_windows` (today's) and `swim_override`.
`pool-watch` shows a `TH` line when its state changes.

Change PTT, HPTT or every day's swimming windows without a restart, with the
[nats CLI](https://github.com/nats-io/natscli) (lasts until the next restart; edit `ptt_f` /
`hptt_c` / `swim_windows` in `robot.json` to keep it; the [web site](web/VISION.md) does both):

```bash
nats req gorai.pool.thermostat.command '{"command":"set_ptt","f":86}'
nats req gorai.pool.thermostat.command '{"command":"set_hptt","c":36}'   # 0 = leave HPTT alone
nats req gorai.pool.thermostat.command '{"command":"set_swim_windows","windows":["14:00-18:00"]}'
nats req gorai.pool.thermostat.command '{"command":"get_state"}'
```

### Robot on/off

`"enabled": false` on the thermostat and the sampler (or `set_enabled` live, on both) makes
the robot **hands-off**: it keeps reading, recording and alerting, but commands no equipment.

- The thermostat starts and stops nothing. If its own heating run is on, it stops it first
  (`robot_disabled`, once filtration is met).
- It **holds the heat pump off** (`heat_pump_off`, reason `robot_disabled`), and off again
  if someone turns it on in the app (at most every 5 minutes). The heat pump target is left
  alone.
- The sampler takes no forced samples (`sample_skipped`, reason `disabled`; `sample_now`
  is refused); an observed sample while a schedule runs the pump is still recorded.
- Enabling hands the heat pump back to the usual rule (on only while heating), and the
  thermostat and sampler carry on.
- State: `thermostat_enabled`, `thermostat_heat_pump_held_off`. Alerts: `SamplesFailing`
  and `PumpRunningInNoSwimWindow` are quiet while disabled; `HeatPumpHeatingWhenNotWanted`
  fires if the heat pump heats for 15m anyway.

```bash
nats req gorai.pool.thermostat.command '{"command":"set_enabled","enabled":false}'
nats req gorai.pool.sampler.command '{"command":"set_enabled","enabled":false}'
```

### Checking settings

`gorai validate` checks only the shape of `robot.json`. `gorai-pool check-config robot.json`
also runs the thermostat's and sampler's own settings checks (the ones they apply at
start-up), so a bad value is caught before a restart:

```bash
./gorai-pool validate robot.json && ./gorai-pool check-config robot.json
```

## Heating

The pool is a ~9,800 gal kidney (24 × 17 ft, 4 ft deep): about 43 kWh per °C. The heat
pump has been putting in roughly 25–30 kW, so each °C takes a bit under 2 hours before
losses, while the pump runs. [docs/heating.md](docs/heating.md) has the dimensions, the
PromQL for heat output, and how to estimate time to target.

## Ticks on the bus

**Time** (`gorai.pool.clock.data`), once per `interval` (default `1m`) on the
wall-clock boundary, with every field always present:

```json
{"ts":"2026-11-27T12:00:00Z","ts_ms":1795780800000,"seq":42,"interval_s":60,
 "local":"2026-11-27T04:00:00-08:00","tz":"America/Los_Angeles","utc_offset_s":-28800,
 "date":"2026-11-27","weekday":"friday","hour":4,"minute":0,"second":0,"day_of_year":331}
```

`seq` restarts at 1 when the robot starts, so a gap shows a missed tick and a reset
shows a restart. Set the zone with `timezone` in `robot.json`. The clock tick is not recorded; it exists for rules and other robots on the bus.

**Weather** (`gorai.pool.weather.data`) is specified in [docs/weather.md](docs/weather.md)
and the service is built, but it is **not enabled in `robot.json`** until a data source
is chosen. With `provider: "none"` it would only publish `stale` ticks.

## What gets recorded

The recorder turns each JSON message into samples:

- **Metric name** = source name + field: `power_w` from source `pool_pump` becomes
  `pool_pump_power_w`.
- **Numbers** are recorded as-is; **booleans** as `0`/`1` (`pool_pump_running`,
  `heat_pump_water_flowing`).
- **Strings** are dropped unless the source maps them to numbers under `enums`
  (`heat_pump_state`, `heat_pump_mode`, `heat_pump_water_temp_status`) or lists them in
  `label_fields`, which puts them on every sample as a label (`device_ref`, `device_code`).
- **Arrays and objects** (pump `programs`, heat pump `faults`) are not recorded yet.
- **Timestamp** is the message's `ts`, so samples line up with when the device was read.
  Messages without a parseable `ts` use the time they arrived.
- **Events** are counted by `kind` into `<source>_events_total{kind="..."}`.

Every sample also carries `robot="pool"` and `source="<name>"`.

The recorder writes its own health on every flush:

| Metric | Meaning |
|---|---|
| `gorai_recorder_uptime_seconds` | Heartbeat. **Alert when it goes absent**: push has no scrape `up` signal. |
| `gorai_recorder_messages_total{source}` | Messages received per source. Flat for a source = that device stopped publishing. |
| `gorai_recorder_samples_written_total` | Samples accepted by VictoriaMetrics. |
| `gorai_recorder_write_errors_total` | Failed writes (the batch is kept and retried). |
| `gorai_recorder_pending_samples` | Samples waiting for the next flush. |
| `gorai_recorder_dropped_samples_total` | Samples dropped because the buffer exceeded `max_buffer`. |
| `gorai_recorder_decode_errors_total{source}` | Messages that were not a JSON object. |

## Recorder configuration

```json
{
  "name": "recorder", "type": "recorder", "model": "victoriametrics",
  "attributes": {
    "victoria_metrics_url": "${VM_URL:-http://localhost:8428}",
    "flush_interval": "15s",
    "max_buffer": 100000,
    "labels": { "site": "home" },
    "sources": [
      {
        "name": "heat_pump",
        "subject": "gorai.pool.heat-pump.data",
        "event_subject": "gorai.pool.heat-pump.event",
        "label_fields": ["device_code"],
        "enums": { "state": { "off": 0, "idle": 1, "heating": 2 } }
      }
    ]
  }
}
```

| Attribute | Default | Notes |
|---|---|---|
| `victoria_metrics_url` | required | Base URL (`/api/v1/import/prometheus` is added) or a full import URL |
| `flush_interval` | `10s` | Minimum `1s` |
| `max_buffer` | `100000` | Samples held across failed writes before the oldest are dropped |
| `labels` | | Extra labels on every sample |
| `sources[].name` | required | Metric prefix and `source` label; `[a-zA-Z_][a-zA-Z0-9_]*` |
| `sources[].subject` | required | NATS subject; wildcards (`gorai.*.pool-pump.data`) work |
| `sources[].event_subject` | | Events counted by `kind` |
| `sources[].label_fields` | | String fields to use as labels. Keep these low-cardinality |
| `sources[].enums` | | `field -> {string value -> number}` |

Buffering is in memory: a VictoriaMetrics outage is ridden out up to `max_buffer`
samples, but a robot restart during an outage loses what was pending.

## Running on the pool host (systemd)

The host that drives the equipment (nano1, or any Linux amd64/arm64 box with systemd)
runs these services, all enabled at boot and restarted whenever they exit
(`Restart=always`, no retry limit):

| Unit | What | Where |
|---|---|---|
| `nats-server` | NATS 2.12.15, JetStream, `:4222` (monitor `127.0.0.1:8222`) | data in `$DATA_DIR/nats` |
| `victoriametrics` | VictoriaMetrics 1.110.0, `:8428`, 2y retention; scrapes the targets below | data in `$DATA_DIR/vm` |
| `gorai-pool` | the robot: `/opt/gorai-pool/gorai-pool run /opt/gorai-pool/robot.json`, `/metrics` on `127.0.0.1:9101` | Pentair session in `$DATA_DIR/pentair` |
| `node_exporter` | 1.9.1, host and systemd unit metrics, `127.0.0.1:9100` | |
| `vmalert` | 1.110.0, evaluates `/etc/gorai-pool/alerts.yml`, `127.0.0.1:8880` | alert state in VictoriaMetrics |
| `alertmanager` | 0.28.1, delivers alerts, `127.0.0.1:9093` | `/etc/alertmanager`, `$DATA_DIR/alertmanager` |

All run as the `gorai` system user. The logins are in `/etc/gorai-pool/env`
(root:gorai, 0640), taken from the `PENTAIR_*` and `AQUATEMP_*` lines of `.envrc`.
Stopping the robot gives a running sample 3 minutes to finish (`TimeoutStopSec`).

Set the host in `.envrc`:

```bash
export GORAI_POOL_HOST=nano1               # ssh host or user@host
export GORAI_POOL_CPU=arm64                # amd64 or arm64
export GORAI_POOL_DATA_DIR=/data/gorai-pool
```

```bash
make install-services   # once, and after changing .envrc logins or versions (sudo password there)
make deploy             # update the robot: cross-compile, copy, validate robot.json, restart (no password)
make host-status        # the three units
make host-logs          # follow the robot's journal
make uninstall-services UNINSTALL_HOST=nano1   # remove the whole stack from a host (sudo there);
                        # its data is archived to ~ here (and ~ there) before it is deleted
make swim-today HOST=nano1 W=12:00-14:00   # watch, sample-now and swim-today all take HOST=
```

`make install-services` cross-compiles the robot and copies it, `robot.json`, `.envrc`
and `scripts/install-services.sh` to a private temp directory on the host. It runs the
script there under sudo and deletes the directory afterwards. The script:

- installs the checksum-verified NATS, VictoriaMetrics, vmalert, node_exporter and
  Alertmanager release binaries;
- installs `alerts.yml` (checked with `vmalert -dryRun`) and builds the Alertmanager config
  from the `ALERT_*` lines of `.envrc` (checked with `amtool check-config`);
- installs the robot under `/opt/gorai-pool`, owned by your ssh user. A sudoers drop-in
  lets that user start, stop and restart `gorai-pool` without a password, and it is
  added to `systemd-journal`. That is what lets `make deploy` work without a password;
- chowns any existing data in `DATA_DIR` to `gorai`, so data copied from another host
  (JetStream state: filtration time, swim overrides; metrics) is picked up;
- seeds the robot's Pentair session from `~/.config/pentair/tokens.json` if it has none.

It is safe to re-run: it restarts only what changed. Its settings are listed at the top.
`INSTALL_ENV="VM_RETENTION=5y"` passes extra ones. It can also be run on the host
itself: `sudo ROBOT_BIN=... ROBOT_CONFIG=... ROBOT_ENV=... ./install-services.sh`.
Make sure no other robot (another host, or a local `make stack-up`) is running against
the same pump and heat pump.

## Monitoring and alerts

Everything ends up in the same VictoriaMetrics:

- **Pool readings**: the recorder (pump, heat pump, sampler, thermostat, its own `gorai_recorder_*`).
- **Scraped every 30s** (`/etc/victoriametrics/scrape.yml`): node_exporter (`node_*`: disk,
  memory, CPU, clock; `node_systemd_unit_state` and restart counts for the stack's units), the
  robot's Go runtime and process metrics (`go_*`, `process_*`, job `gorai-pool`),
  VictoriaMetrics, vmalert and Alertmanager themselves. `up{job=...}` says whether each was reached.

**vmalert** evaluates [`alerts.yml`](alerts.yml) every 30s and writes alert state back
(`ALERTS`); vmui's **Alerts** tab shows it. Robot alerts only fire while `gorai-pool` is
active, so `make aws-stop` does not page; a crash loop or failed unit does.

| Alert | Severity | When |
|---|---|---|
| `RobotHung` | critical | robot active but nothing recorded for 5m (covers a hang that systemd cannot see) |
| `UnitCrashLooping` / `UnitFailed` | critical | a stack unit restarted >2 times in 30m / is failed |
| `ServiceDown` | critical | NATS, VictoriaMetrics, vmalert, Alertmanager, pool web or Caddy not running for 2m |
| `PumpOffline` / `PumpAlarm` | critical | pump offline in Pentair Home 15m / reports an alarm |
| `HeatPumpFault` | critical | heat pump reports a fault |
| `EquipmentReadingsMissing` | critical | robot active but no pump or heat pump readings for 15m |
| `DiskAlmostFull` | critical | `/` or `/data` under 5% free |
| `HeatPumpOffline` | warning | heat pump offline in Aqua Temp 15m |
| `SamplesFailing` | warning | no successful pool sample in 2.5h |
| `PumpRunningInNoSwimWindow` | warning | pump ran 30m in the no-swim window after filtration was met |
| `PoolOverTarget` | warning | pump still running 30m with the pool >1 °C over target |
| `RecorderErrors` | warning | recorder write, drop or decode errors |
| `ScrapeTargetDown`, `DiskFilling`, `MemoryLow`, `ClockNotSynced` | warning | the host |
| `Watchdog` | none | always firing: the dead man's switch below |

**Alertmanager** delivers them, configured from `.envrc` (any combination; `make aws-env`
then `make aws-install` on er-pool, `make install-services` elsewhere):

```bash
export ALERT_PUSHOVER_USER_KEY=...   # Pushover: your user key
export ALERT_PUSHOVER_TOKEN=...      #   + an application's API token (pushover.net/apps/build)
export ALERT_NTFY_URL=https://ntfy.sh/<long-random-topic>   # ntfy topic (the name is the secret)
export ALERT_NTFY_TOKEN=tk_...       #   optional, for a protected topic / own server
export ALERT_HEARTBEAT_URL=https://hc-ping.com/<uuid>       # dead man's switch
```

Critical alerts go to Pushover at high priority; repeats every 4h while firing; resolved
messages too. Secrets live in `/etc/alertmanager/secrets` (root:gorai, 0640), never in the
config. With no delivery set, alerts are only visible in vmui.

The `Watchdog` alert is POSTed to `ALERT_HEARTBEAT_URL` every minute. Configure that check
(healthchecks.io: period 1 min, grace 5 min) to notify you when the pings stop: it is the
only way to hear that the host, vmalert or Alertmanager itself is down.

Change rules in `alerts.yml`, `make alerts-check`, commit, then `make aws-publish aws-install`.
Silence something for a while on the host:
`amtool --alertmanager.url=http://127.0.0.1:9093 silence add alertname=PumpOffline -d 2h -c "pump serviced"`.
The UIs listen on 127.0.0.1 only: `ssh -L 9093:localhost:9093 er-pool` for Alertmanager.

`make build-cross` (or `make build-arm64`) only builds `bin/gorai-pool-linux-$GORAI_POOL_CPU`,
to run the robot by hand elsewhere: `./gorai-pool-linux-arm64 run robot.json` with
`NATS_URL` / `VM_URL` pointing at a NATS (with `-js`) and a VictoriaMetrics.

## Development

```bash
make check        # gofmt, go vet, tests with -race
```

The recorder tests run a real in-process NATS server against a fake VictoriaMetrics
endpoint, including the failed-write retry path. In the
[gorai-all](https://github.com/emergingrobotics/gorai-all) workspace, `go.work` resolves
`gorai`, `gorai-pentair` and `gorai-aquatemp` to the local checkouts.

## Roadmap

- Choose and implement a weather data source ([docs/weather.md](docs/weather.md) lists
  the options and open questions).
- Record pump programs and heat pump faults (arrays) as labelled series.
- Durable buffering (JetStream) so restarts during a VictoriaMetrics outage lose nothing.
- Move the recorder into its own repo once a second robot wants it.
- Thermostat: a daily run-time or kWh budget for heating; per-weekday windows; sampling
  more often than hourly inside a swimming window.
- Heating ETA: measure losses from `sample_pool_temp_c` over several days
  ([docs/heating.md](docs/heating.md)), then publish a time-to-target and show it in
  `pool-watch`.
- Control: pool rules such as "only call for heat while the pump moves at least N GPM".
