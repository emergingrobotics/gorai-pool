# pool-web: the pool control web site

`https://pool.emergingrobotics.ai`. What and why: [VISION.md](VISION.md). One Go binary
(its own module), served on er-pool behind Caddy, logging in with the Emerging Robotics
Cognito user pool.

## Pages

- **Pool** (`/`): the pool's temperature, what the robot is doing, a **temperature chart**
  (pool and heat pump outlet over the last 24 hours by default; 6 h – 7 d; air and the
  swimming temperature can be switched on; crosshair tooltip, table view, refreshed every
  minute; the outlet is drawn only while water flows, since otherwise it is water standing
  in the heat pump; `GET /api/history?range=24h`, cached a minute),
  problems (robot silent, pump or heat pump offline, firing alerts), and the controls people
  use: **robot on/off**, **swimming temperature**, **today's swimming** (no swimming today,
  different times today, back to normal, skip pre-heat today), **every day's swimming
  windows**, **sample now**.
- **Settings** (`/settings`): every other managed setting, each marked *live* or *restart*,
  and **History**: every earlier `robot.json`, what differs from now, **Restore**.
- **Admin** (`/admin`): the robot's service state (running since, pid, automatic restarts;
  `GET /api/service`), **Restart robot** (asks first; recorded with who asked;
  `POST /api/restart`), and the **robot log**: the last 100–2000 lines of
  `journalctl -u gorai-pool`, then following every 5 s, filtered by level and text
  (`GET /api/logs?lines=300`, `?after=<cursor>`). Components' lines are labelled by name
  (`pool-pump`, `heat-pump`); fields named like secrets are blanked (the robot logs none).

Not logged in, `/` is a login button and nothing else.

## How a change is applied

`settings.go` lists each setting: where it lives in `robot.json`, its limits, and the NATS
command that applies it live (`set_ptt`, `set_swim_windows`, `set_hptt`, `set_enabled` on
the thermostat and the sampler). For a change, the site:

1. checks the value (the form's limits), writes the new `robot.json` next to the old one and
   checks it with the robot's own binary (`gorai-pool validate` and `check-config`);
2. live setting: sends the command; if the robot refuses, nothing is written, and a part
   that already went through is put back (robot off reaches the thermostat and the
   sampler: both or neither); restart setting: asks first, then starts a restart of
   `gorai-pool` without waiting for it (`systemctl --no-block`; stopping can take minutes
   while a sample cleans up); a polkit rule lets the site's user restart that one unit and
   nothing else;
3. keeps the replaced `robot.json` in `versions/` and records the change in
   `web-settings.json` (what people changed, relative to the release). The new
   `robot.json` is always built as the release's file plus `web-settings.json`, never by
   editing the one in use, so nothing outside the managed settings is carried forward.
   The version, `web-settings.json` and `robot.json` change together or not at all, under
   a lock (`conf/.lock`, flock) that a deploy's `pool-web render` also takes;
4. publishes `gorai.pool.web.event` (`setting_changed`, `swim_today`, `preheat_today`,
   `sample_now`, `settings_restored`) with the user's email.

Restoring a version puts back its managed settings except **robot on/off**, which stays as
it is (History does not list it either).

Today-only changes (`set_swim_today`, `preheat_today`) go straight to the thermostat, which
keeps them in KV until midnight; they are not versions of `robot.json`.

## Files on the host

```
/opt/gorai-pool/gorai-pool          the robot (owned by the deploy user; the site cannot write it)
/opt/gorai-pool/robot.json  ->      conf/robot.json
/opt/gorai-pool/conf/               owned by gorai-web, group-writable (setgid) for the deploy user
    robot.json                      in use: the release's defaults + web-settings.json
    robot.release.json              the release's robot.json, as last deployed
    web-settings.json               what people changed: "<component/service>.<attribute>": value
    versions/robot.<UTC>.json       every robot.json that was replaced (never overwritten)
    versions/robot.<UTC>.meta.json  who replaced it, why, what changed, the release
    VERSION                         the release (git describe)
/etc/gorai-pool/web.env             POOL_WEB_* settings incl. the Cognito client secret (root:gorai-web 0640)
/etc/polkit-1/rules.d/50-gorai-pool-web.rules
/etc/caddy/Caddyfile                pool.emergingrobotics.ai -> 127.0.0.1:8090
/var/lib/caddy/                     certificates (Caddy)
```

A deploy (`make aws-install`, `make deploy`) runs `pool-web render <release robot.json>`:
the release's file with `web-settings.json` on top, checked, and the old one versioned. A
setting whose component or service the release no longer has is reported and dropped.

```bash
pool-web versions        # on the host: the kept versions and what each changed
```

## Settings (environment)

| Variable | |
|---|---|
| `POOL_WEB_BASE_URL` | `https://pool.emergingrobotics.ai`; Caddy serves its host name |
| `POOL_WEB_COGNITO_ISSUER` | `https://cognito-idp.us-east-1.amazonaws.com/<user pool id>` |
| `POOL_WEB_COGNITO_CLIENT_ID`, `_SECRET` | the `gorai-pool-web` app client |
| `POOL_WEB_COGNITO_GROUP` | `pool`: only its members may log in |
| `POOL_WEB_LISTEN` | `127.0.0.1:8090` |
| `POOL_WEB_ROBOT_DIR`, `POOL_WEB_ROBOT_BIN` | `/opt/gorai-pool/conf`, `/opt/gorai-pool/gorai-pool` |
| `NATS_URL`, `VM_URL`, `VMALERT_URL` | the local bus, VictoriaMetrics, vmalert |
| `POOL_WEB_LOG_CMD` | `journalctl -u gorai-pool.service -o json --no-pager` (`none`: no log) |
| `POOL_WEB_SERVICE_CMD` | `systemctl show gorai-pool.service --timestamp=unix -p …` (`none`: not shown) |
| `POOL_WEB_DEV_USER`, `POOL_WEB_READONLY` | local preview only (below) |

`make aws-web-cognito` creates the Cognito group and app client and writes the `POOL_WEB_*`
lines into the robot's SSM parameter (`make aws-env` keeps them); `make aws-install` puts
them in `/etc/gorai-pool/web.env` and installs Caddy, the unit and the polkit rule.
`POOL_WEB_USERS="a@b.c"` adds existing users to the `pool` group; invite new people in the
Cognito user pool first.

## Security

- Cognito Hosted UI, authorization code + PKCE, confidential client: the code exchange and
  the ID token check (signature, audience, nonce, `cognito:groups` contains the group) happen
  on the server. Sessions are in memory (a restart logs everyone out); the browser gets an
  `HttpOnly`, `Secure`, `SameSite=Lax` cookie only.
- Every change needs the session's CSRF token (and a matching `Origin`), logging out
  included (a POST); `/login` and `/callback` are rate-limited per client. Strict CSP: no
  inline script or style.
- The site runs as `gorai-web` (`NoNewPrivileges`, `ProtectSystem=strict`, writes only
  `conf/`), may restart only `gorai-pool.service` (polkit), reads the journal for the Admin
  page (`SupplementaryGroups=systemd-journal`: that is every unit's log, though the page asks
  only for `gorai-pool`'s, and only a journald cursor from the request reaches `journalctl`), and talks to NATS,
  VictoriaMetrics and vmalert on localhost. Caddy is the only thing the internet reaches
  (security group: TCP 80/443; UDP 9993 for ZeroTier).
- What remains: whoever takes over the pool-web process can write `robot.json`, and the
  robot fills that file's `${VAR}`s with its Pentair and Aqua Temp logins, so a crafted
  config could send them elsewhere. The site itself only ever writes the managed setting
  paths; keep it that way, and keep pool-web's dependencies current.

## Local preview

```bash
make web-run HOST=172.23.23.249           # http://localhost:8099, er-pool's live data (ssh tunnel), read-only
make web-run HOST=... WEB_LIVE=1    # sends changes to that robot: careful
make web-test                       # gofmt, vet, tests (part of make check)
```

The preview logs in as a dev user without Cognito (refused unless the base URL is
`http://localhost` and it listens on 127.0.0.1), edits a temporary copy of `robot.json`,
and restarts nothing. With `HOST`, the Admin page reads that host's log and service state
over ssh.
