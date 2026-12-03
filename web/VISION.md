# Pool control website: vision

Status: **built** (2026-12-02). How it works and where things live: [README.md](README.md).
Decisions taken 2026-12-02 are at the end; where the build differs from the first draft
below, the text says so.

## Why

Today every change to the pool robot is a `nats req …`, a `make swim-today`, or an edit to
`robot.json` followed by a deploy. That works from a laptop with the repo and AWS
credentials. It does not work from a phone at the pool, or for anyone else in the house.

The website puts the few things people actually change — **when we swim**, **how warm**,
and **robot on/off** — one tap away on a phone, behind a login, and keeps every other
setting reachable on a second page without a deploy.

## What it is

- A small Go web server in `./web`, running on **er-pool** (the EC2 host that already runs
  the robot, NATS and VictoriaMetrics) as its own systemd unit, `gorai-pool-web`.
- Login with **AWS Cognito**, the same way the Emerging Robotics website does: invite-only
  user pool, Cognito Hosted UI, OAuth authorization code + PKCE (see
  `../../../www/docs/cognito-design.md`).
- When logged in, it shows the pool's live state and controls the robot by sending it
  commands over NATS on the same host. Changes take effect immediately; where a setting can
  only change with a restart, the site restarts the robot for you, after saying so.
- Not logged in: a login button and nothing else. No pool data is public.

## Who uses it

| Who | Needs |
|---|---|
| Family at the pool, on a phone | Is it warm? When will it be? Make it warm by 3pm today. No swimming today. |
| The owner (Greg) | All of the above, plus every tuning knob without a laptop, and a record of who changed what. |

All users are invited by the owner in Cognito; there is no sign-up.

## Page 1: Pool (the home page)

Mobile-first, one column, big targets. Top to bottom:

1. **Status**, always visible:
   - Pool temperature, and how old the reading is. Everywhere on the site temperatures are
     **°F first**, with °C small beside them.
   - Swimming temperature (PTT) and whether the pool is there.
   - What the robot is doing, in words: *Idle*, *Heating for the 14:00 swim (pre-heat,
     ready ~13:40)*, *Heating*, *Sampling*, *Off — robot disabled*.
   - Pump (program, flow), heat pump (on/heating, compressor %).
   - A temperature chart from VictoriaMetrics (built: pool and heat pump outlet, last 24
     hours by default, ranges up to 7 days, refreshed every minute).
   - Robot health: last message age; a red banner if the robot, pump or heat pump is
     offline, or an alert is firing.
2. **Robot: On / Off.** The first control, deliberately. Off means hands-off (below).
3. **Swimming temperature.** A stepper (°F, 0.5° steps), within PTT's valid range and below
   the heat pump target.
4. **Swimming windows.**
   - *Today*: the windows in force today, editable (add / remove / drag times), plus
     **No swimming today** and **Back to normal**. This is `set_swim_today` /
     `clear_swim_today`.
   - *Every day*: the default windows (`swim_windows`).
   - Pre-heat line: *Pre-heats from 08:00 to be ~86 °F by 14:00* with **Skip pre-heat
     today** (`preheat_today`).
5. A link to **Settings**.

Every control shows the value in force, applies on change (no separate Save), and confirms
with what actually happened (*PTT now 87 °F*) or the robot's error text.

## Page 2: Settings

Everything else in `robot.json` that is safe to change, grouped and labelled in plain words
with the config key small beside it:

| Group | Settings |
|---|---|
| Thermostat | `restart_margin_f`, `min_filter_hours`, `no_swim_windows`, `heat_program`, `hptt_c` (heat pump target), `min_flow_time`, `max_reading_age`, `stop_cooldown`, `start_cooldown`, `max_sample_age` |
| Pre-heating | `preheat` on/off, `heat_rate_f_per_h` (and the learned rate, read-only, with a reset), `preheat_margin`, `preheat_max` |
| Hourly sample | `program`, `at_minute`, `max_wait`, `min_flow_time`, `heat_pump_refresh`, `sample_on_start`; a **Sample now** button |
| Equipment polling | pump and heat pump `poll_interval` |
| Time | `timezone` |

Each setting is marked **live** (applies at once) or **restart** (the robot restarts to
apply it). Changing a restart setting asks first: *This restarts the robot. It takes a
~5-minute startup sample; a heating run in progress resumes.*

Not on the page: credentials, NATS/VictoriaMetrics URLs, recorder sources, device codes —
anything that can break the robot's wiring rather than tune its behaviour.

A **History** section lists recent changes: when, who (Cognito email), what, from → to,
and whether it needed a restart, with **Restore** on each version (see *Versions and
rollback*).

## How a change reaches the robot

Two kinds of setting:

1. **Live**: the robot has a NATS command for it (`set_ptt`, `set_swim_today`,
   `clear_swim_today`, `preheat_today`, `set_hptt`, `sample_now`, and new ones as needed).
   The site sends the command and shows the reply.
2. **Restart**: everything else. The site writes a new `robot.json` with the value, checks
   it with `gorai-pool validate`, and restarts `gorai-pool` (`sudo -n systemctl restart`, the
   same permission `make deploy` uses). If validation fails nothing is restarted and the
   error is shown.

Either way the change is written to the host's `robot.json` (below), so it **survives a
restart and a deploy**. Today a live command lasts only until the robot restarts, and a
deploy (`make aws-install`, `make deploy`) overwrites `/opt/gorai-pool/robot.json`.

- **The host's `robot.json` is what the robot runs, and it holds people's choices.** A
  live change is sent as a command and written to `robot.json` (no restart: the robot is
  already running the new value). A restart change is written, validated, and the robot
  restarted.
- **The site keeps a record of what people changed**: `web-settings.json` (built: in
  `/opt/gorai-pool/conf/`, next to `robot.json`),
  each changed setting's path in `robot.json` → its value. The repo's `robot.json` holds the
  defaults; the host's `robot.json` is always *repo defaults + those changes*.
- **A deploy does not lose choices.** `make deploy` and `make aws-install` build the
  host's `robot.json` the same way: the new release's `robot.json` with
  `web-settings.json` applied on top, validated before the robot restarts. A setting the
  new release removed or renamed is reported, not silently dropped. `make` gets a target to
  show (and clear) the host's changes.

## Versions and rollback

**Every version of the host's `robot.json` is kept.** Before anything replaces it — a
change on the site, a rollback, or a deploy — the current file is renamed with its
timestamp, then the new file is written in its place:

```
/opt/gorai-pool/conf/robot.json                          ← in use (/opt/gorai-pool/robot.json links here)
/opt/gorai-pool/conf/versions/robot.20261202T151530Z.json  ← what it replaced
/opt/gorai-pool/conf/versions/robot.20261202T140012Z.json
...
```

- Names are UTC timestamps to the second (`robot.YYYYMMDDTHHMMSSZ.json`), so they sort in
  time order. If two writes land in the same second, the second one waits or gets a
  `-2` suffix — a version is never overwritten.
- Each version has a small sidecar (`robot.<timestamp>.meta.json`): who replaced it (the
  Cognito email, or `deploy <commit>`), why (the setting changed, rollback, deploy), and
  the release it ran under. That is what the History list shows.
- The rename and write are atomic (write the new file to a temp name in the same
  directory, hard-link the old one into `versions/`, rename the new one into place), so the
  robot never sees a half-written or missing file. If validation of the new file fails, nothing is
  renamed.
- Versions are kept indefinitely (a few KB each); pruning, if ever needed, is a later
  decision.

**Rollback**, on the Settings page under History:

- Lists versions, newest first: when, who, why, and a diff against the version in use
  (only the settings that differ, in the same plain words as the Settings page).
- **Restore** puts a chosen version back: it becomes a new version (the one in use is
  versioned first, so a rollback can itself be undone), `web-settings.json` is reset to
  match it (its differences from the repo defaults), it is validated, and the robot
  restarts.
- A version from an older release may not validate against the current code (a setting
  renamed or removed). Then the site shows the error and the settings that caused it, and
  offers to restore only the settings that still apply.
- Only settings the site manages are restored; wiring (credentials, URLs, recorder
  sources) always comes from the current release.

Today-only settings (`set_swim_today`, `preheat_today`) already persist in the
thermostat's NATS KV and expire with the day; the site leaves them there.

## Robot on/off

**Off** = *hands-off*, not *stopped*: the robot keeps reading and recording everything
(history, alerts, the status on page 1), but **commands no equipment**:

- the thermostat starts and stops nothing; if its own heating run is on, it stops it first
  (once filtration allows), so turning the robot off never leaves the pump running on the
  robot's behalf;
- the sampler takes no forced samples (a sample in progress finishes its cleanup, as it
  always does);
- the **heat pump is turned off** (its power, through the heat pump service's
  `set_power`), so nothing heats while the robot is off, whatever the Pentair schedules
  run. Its power state before that is saved (NATS KV), and the heat pump target is left
  as it is;
- while off, the robot turns the heat pump back off if someone switches it on in the app,
  and says so on page 1 (*Heat pump held off — robot disabled*).

The Pentair schedules then run the pump on their own, for filtration only. **On** puts
the heat pump's power back the way it was before the robot was turned off, and the
thermostat and sampler return to normal on the next tick.

This needs a robot change: an `enabled` setting/command in the thermostat and sampler
(persisted in `robot.json` like any other setting), published in their state; the
thermostat (or a small new service) owns turning the heat pump off and restoring it; the
`PumpRunningInNoSwimWindow` alert is skipped while disabled, and a new alert fires if the
heat pump is heating while the robot is off. The robot's rule changes from "never the heat
pump's power" to "the heat pump's power only to hold it off while disabled" (the sampler's
switching during samples stays as it is). Stopping the `gorai-pool`
service is the wrong "off": it would also stop the recording and the alerts.

## Security

- Cognito: invite-only. The existing Emerging Robotics user pool (`us-east-1`, Hosted UI
  `emergingrobotics.auth.us-east-1.amazoncognito.com`) with a **new app client** for this
  site (callback `https://pool.emergingrobotics.ai/callback`), and a Cognito **group**
  (`pool`) whose members may use the site; being in the user pool alone is not enough.
- Server-side session: the Go server does the code exchange (confidential client), keeps
  tokens server-side, and gives the browser an `HttpOnly`, `Secure`, `SameSite=Strict`
  session cookie. No tokens in `localStorage`. CSRF token on every change.
- Every change is checked by the server with the same rules the robot uses (and by the
  robot again); the browser is never trusted for limits.
- **Reached at `https://pool.emergingrobotics.ai`**: Caddy on er-pool terminates HTTPS
  with a Let's Encrypt certificate and proxies to the Go server on `127.0.0.1`. The EC2
  security group opens **TCP 80 and 443** to the internet (80 only for the certificate
  challenge and the redirect to HTTPS); DNS is an A record to er-pool's Elastic IP. This is
  the first internet-facing port on the host, so: Caddy is the only thing listening on
  80/443 in the security group (which admits only 80, 443 and 9993). NATS,
  VictoriaMetrics, Alertmanager, vmalert, node_exporter and the robot's dashboard are
  bound to `127.0.0.1`; tools reach NATS and vmui over an ssh tunnel (`make watch
  HOST=...`, `make tunnel`), so nothing on the ZeroTier network can command the pump
  without an ssh key. `make aws-ports` lists what listens and what the group admits. HSTS; `/login` and
  `/callback` are rate-limited by the site itself (Caddy has no built-in limiter);
  Ubuntu's unattended security upgrades stay on.
- The server talks to NATS and VictoriaMetrics on `localhost` only.
- Audit: every change goes to a NATS event (`gorai.pool.web.event`, recorded to
  VictoriaMetrics like the others) and the site's log, with the user's email.
- Only one robot may drive the pump: the site controls the robot on its own host and never
  equipment directly.
- While here: the robot's built-in dashboard listens on `:10101` with no auth; bind it to
  `127.0.0.1`.

## Built how

- Go, one binary, `html/template` with embedded CSS/JS, no front-end build step — the same
  shape as `../../../lightsweb` (which already does a mobile control page in one binary). A
  little JS for applying on change and refreshing status every few seconds.
- Its own Go module in `./web` (its own `go.mod`). It does not import the robot's
  services; a new `robot.json` is checked with `gorai-pool validate` before it is used, and
  the site's own range checks mirror the robot's for instant feedback in the form.
- Runs as its own user `gorai-web`, which owns `/opt/gorai-pool/conf/` (robot.json and its
  versions) and nothing else; the robot binary is not writable by it. It may restart only
  `gorai-pool.service`, through a polkit rule (no sudo).
- Installed and updated by the existing flow: `make aws-publish` ships it with the robot,
  `install-services.sh` adds the `gorai-pool-web` and `caddy` units, `make deploy` updates
  it.

## Not in scope (for now)

- Public, read-only status for guests.
- Editing Pentair schedules or heat pump installer settings.
- Running more than one pool / robot.
- Push notifications (alerts already go out through Alertmanager).
- Charts beyond the 24-hour sparkline (vmui exists for that).

## Decisions

Taken 2026-12-02:

| Question | Decision |
|---|---|
| How is the site reached? | Caddy + Let's Encrypt on er-pool, TCP 80/443 open to the internet (see *Security*). |
| Hostname | `pool.emergingrobotics.ai` |
| Cognito | Reuse the Emerging Robotics user pool: new app client, group `pool`. |
| Where the code lives | Its own Go module in `./web`; validation via `gorai-pool validate`. |
| Robot off | Hands-off, **and the heat pump is turned off** (restored to its previous power when the robot is turned back on). |
| Units | °F first everywhere, °C small. |
