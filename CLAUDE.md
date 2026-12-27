# gorai-pool

Gorai robot binary for the pool. Currently a data-collection bot: `main.go` blank-imports
`gorai-pentair/pump` (`sensor/pentair-pump`), `gorai-aquatemp/heatpump` (`sensor/aquatemp`)
and the local `services/recorder` (`recorder/victoriametrics`); `robot.json` wires them up.
Same robot shape as `../olliebot` and `../gorai-lights` in the gorai-all workspace.

## Layout

- `main.go` — the manifest (blank imports) + `gorai.Run()`.
- `robot.json` — RDL. Components publish on `gorai.pool.<name>.data|event` (`robot_id: pool`);
  the recorder's `sources` must match those subjects.
- `services/clock/` — `clock/tick`: time tick on `gorai.<robot_id>.clock.data`.
- `services/weather/` — `weather/conditions`: weather tick. `docs/weather.md` is the spec; keep
  code and spec in step. Data sources are `Provider`s (`provider.go`); only `none` exists so far.
- `docs/heating.md` — pool volume, heat-output PromQL, time-to-target method. Update the observed
  figures there when new heating data changes them.
- `scripts/install-services.sh` — the pool host's stack as systemd units (`nats-server`,
  `victoriametrics`, `gorai-pool`, plus `node_exporter`, `vmalert`, `alertmanager`; all
  `Restart=always`); `make install-services` runs it over ssh+sudo, `make deploy`
  updates `/opt/gorai-pool` and restarts the robot without a password. No Docker on the
  pool host: `compose.yaml`, `Dockerfile` and the `stack-*`/`nats-up`/`vm-up` targets are for local
  testing only. Only one robot may drive the pump at a time.
- `alerts.yml` — vmalert rules (shipped by `make aws-publish`). Alert on metric names the
  recorder/scrapes really produce; `make alerts-check`. Delivery comes from `ALERT_*` in `.envrc`.
- `metrics.go` — the robot's own `/metrics` (Go runtime/process) on `METRICS_LISTEN`.
- `internal/tick/` — wall-clock-aligned ticking shared by clock and weather.
- `internal/natstest/` — in-process NATS server and collectors for tests.
- `internal/cfgval/` — shared RDL value parsing (`Bool`); use it rather than a service's own copy.
- `internal/timewin/` — shared daily `HH:MM-HH:MM` windows (thermostat, sampler).
- `scripts/via-tunnel.sh` — the pool host's NATS and VictoriaMetrics listen on its localhost only;
  `make watch|sample-now|swim-today|web-run|tunnel HOST=...` reach them through an ssh tunnel.
- `services/sampler/` — `sampler/pool`: hourly sample, none forced in `no_sample_windows`
  (`check-config` keeps them clear of swimming windows and pre-heat). Controls real equipment (pump program, heat
  pump power); cleanup must always run. See the README section before changing it.
- `services/thermostat/` — `thermostat/pool`: runs the day's filtration (`filter_windows`; their
  length is the daily minimum, heating time counts, heating takes priority); stops the pump at the
  pool target (PTT) once that filtration has run; in swimming windows starts `heat_program` when the pool is
  cold; pre-heats before a swimming window (`docs/preheat.md` is the spec; keep code and spec
  in step); in no-swim windows stops any program but its own pre-heat. Commands real equipment (pump `start_program` and
  `stop`; heat pump `set_temperature` to keep it at `hptt_c`; its power: on only while the thermostat is
  heating, off otherwise, including robot off and no swimming today, see `heatpower.go`). See the README section before changing it.
- `checkconfig.go` — `gorai-pool check-config robot.json`: the services' own settings checks
  (`CheckConfig` in thermostat and sampler); `gorai validate` only checks the file's shape.
- `web/` — the pool control web site (`web/VISION.md`), its own Go module.
- `services/recorder/` — NATS -> VictoriaMetrics bridge.
  - `config.go` parses attributes (the runtime merges RDL attributes into the top level of conf).
  - `convert.go` maps one JSON payload to Prometheus text lines with ms timestamps.
  - `recorder.go` subscriptions, in-memory buffer, flush loop, self metrics, Close() final flush.

## Rules

- No `replace` directives; depend on tagged releases. go.work handles local development.
- NATS is a separate external bus: robot.json sets `"external": true` and `url` from `NATS_URL`.
  Never switch back to embedded NATS. (There is no `embedded` key in the RDL; `external` is the switch.)
- Recorder output must stay valid for `/api/v1/import/prometheus`; keep label cardinality low.
- `make check` (gofmt, vet, `go test -race`) before committing.
- AWS and GitHub credentials come from the YubiKey: `aws-*` goals re-run under `withaws`
  (no `--profile` while `AWS_ACCESS_KEY_ID` is set), `release` under `withgh`. Keep new
  aws calls on `$(AWS_POOL)` / the scripts' `aws_` helpers; never add plaintext credentials.
