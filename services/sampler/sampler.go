// Package sampler implements the "sampler"/"pool" service: an hourly sample of
// the pool so the heat pump reports a real water temperature even on days the
// pump does not run.
//
// The heat pump only measures pool water while water flows past it, so on
// every tick of the clock at at_minute (the top of the hour by default):
//
//   - If the pool pump is already running, nothing is changed: the current pump
//     and heat pump readings are recorded as an "observed" sample.
//   - Otherwise a "forced" sample runs: note whether the heat pump is on, turn
//     it off (so the flow does not start its compressor for a few minutes and
//     short-cycle it), start the configured pump program, wait until a pump
//     reading with flow and a heat pump reading with valid water temperatures
//     arrive (at most max_wait), stop the program, and turn the heat pump back
//     on if it was on before.
//
// Cleanup (stopping the program, restoring the heat pump) always runs, even when
// a step fails or the robot is shutting down, and is retried. A marker in NATS
// JetStream KV records a sample in progress, so if the robot dies mid-sample it
// finishes the cleanup when it starts again.
//
// When the robot starts (sample_on_start, on by default) a sample is also taken
// as soon as both components report fresh readings, so the pool temperature is
// known right away instead of up to an hour later. It runs after any leftover
// cleanup and is dropped if a scheduled or manual sample got there first.
//
// In no_sample_windows (daily, in timezone) no forced sample runs, scheduled
// or startup: a sample_quiet event is sent instead. Observed samples and
// sample_now still run there.
//
// Results go to gorai.<robot_id>.<name>.data (one message per sample) and
// gorai.<robot_id>.<name>.event. Publishing {"command":"sample_now"} on
// gorai.<robot_id>.<name>.command runs a sample immediately;
// {"command":"set_enabled","enabled":false} stops forced samples (hands-off,
// until restart; enabled in the config keeps it) and true resumes them.
package sampler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/emergingrobotics/gorai/pkg/registry"

	"github.com/emergingrobotics/gorai-pool/internal/timewin"
)

func init() {
	registry.RegisterService("sampler", "pool", New)
}

const (
	kvBucket = "gorai_pool_sampler"
	kvKey    = "active"
)

// device is what the sampler needs from the pump and heat pump components.
type device interface {
	Readings(ctx context.Context) (map[string]any, error)
	DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error)
}

// marker is stored in KV while a forced sample has changed equipment state.
type marker struct {
	Program       string    `json:"program"`
	HeatPumpWasOn bool      `json:"heat_pump_was_on"`
	Started       time.Time `json:"started"`
}

// Sampler is the service instance.
type Sampler struct {
	cfg      *config
	logger   *slog.Logger
	conn     *nats.Conn
	pump     device
	heatPump device
	now      func() time.Time

	dataSubject, eventSubject, commandSubject string

	busy    sync.Mutex  // held for the whole of a sample
	sampled atomic.Bool // a sample result has been published since Start
	enabled atomic.Bool // forced samples allowed

	mu     sync.Mutex
	kv     jetstream.KeyValue // nil when JetStream is unavailable
	subs   []*nats.Subscription
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New builds the service. The pump and heat pump components must be in the
// same robot.
func New(ctx context.Context, deps registry.Dependencies, conf registry.Config) (any, error) {
	cfg, err := parseConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("sampler config: %w", err)
	}
	if deps == nil {
		return nil, fmt.Errorf("sampler: no dependencies")
	}
	s := &Sampler{cfg: cfg, logger: slog.Default(), now: time.Now}
	if v, err := deps.Get("logger"); err == nil {
		if l, ok := v.(*slog.Logger); ok {
			s.logger = l
		}
	}
	if v, err := deps.Get("nats"); err == nil {
		s.conn, _ = v.(*nats.Conn)
	}
	if s.conn == nil {
		return nil, fmt.Errorf("sampler: NATS connection unavailable")
	}
	for name, dst := range map[string]*device{cfg.pumpName: &s.pump, cfg.heatPumpName: &s.heatPump} {
		v, err := deps.Get(name)
		if err != nil || v == nil {
			return nil, fmt.Errorf("sampler: component %q not found", name)
		}
		d, ok := v.(device)
		if !ok {
			return nil, fmt.Errorf("sampler: component %q does not support Readings/DoCommand", name)
		}
		*dst = d
	}
	s.enabled.Store(cfg.enabled)
	s.logger = s.logger.With("service", "sampler")
	base := fmt.Sprintf("gorai.%s.%s", cfg.robotID, cfg.name)
	s.dataSubject, s.eventSubject, s.commandSubject = base+".data", base+".event", base+".command"
	return s, nil
}

// Start subscribes to the clock and the command subject, opens the KV marker
// store and finishes any sample a previous run left unfinished.
func (s *Sampler) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return fmt.Errorf("sampler already started")
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel

	if js, err := jetstream.New(s.conn); err == nil {
		kctx, kcancel := context.WithTimeout(ctx, 10*time.Second)
		kv, err := js.CreateOrUpdateKeyValue(kctx, jetstream.KeyValueConfig{Bucket: kvBucket, Description: "gorai-pool sampler: sample in progress"})
		kcancel()
		if err != nil {
			s.logger.Warn("JetStream KV unavailable; a crash mid-sample will not be recovered automatically", "error", err)
		} else {
			s.kv = kv
		}
	}

	// Read the marker before anything can start a new sample (which writes its
	// own marker), and hold the sample lock until the leftover is cleaned up.
	var leftover *marker
	if s.kv != nil {
		if mk, ok := s.readMarker(ctx); ok {
			s.busy.Lock()
			leftover = &mk
		}
	}
	if leftover != nil || s.cfg.sampleOnStart {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if leftover != nil {
				s.finishUnfinished(runCtx, *leftover)
				s.busy.Unlock()
			}
			if s.cfg.sampleOnStart {
				s.startupSample(runCtx)
			}
		}()
	}

	sub, err := s.conn.Subscribe(s.cfg.triggerSubject, func(m *nats.Msg) {
		var tick struct {
			Minute *int `json:"minute"`
		}
		if json.Unmarshal(m.Data, &tick) != nil || tick.Minute == nil || *tick.Minute != s.cfg.atMinute {
			return
		}
		s.goSample(runCtx, "schedule")
	})
	if err != nil {
		cancel()
		return fmt.Errorf("subscribe %s: %w", s.cfg.triggerSubject, err)
	}
	s.subs = append(s.subs, sub)

	sub, err = s.conn.Subscribe(s.commandSubject, func(m *nats.Msg) {
		var cmd struct {
			Command string `json:"command"`
			Enabled *bool  `json:"enabled"`
		}
		_ = json.Unmarshal(m.Data, &cmd)
		reply := map[string]any{"status": "ok"}
		switch {
		case cmd.Command == "sample_now" && !s.enabled.Load():
			reply = map[string]any{"status": "error", "error": "the robot is disabled: no forced samples"}
		case cmd.Command == "sample_now":
			s.goSample(runCtx, "manual")
		case cmd.Command == "set_enabled" && cmd.Enabled == nil:
			reply = map[string]any{"status": "error", "error": `set_enabled needs "enabled": true or false`}
		case cmd.Command == "set_enabled":
			if old := s.enabled.Swap(*cmd.Enabled); old != *cmd.Enabled {
				s.event("enabled_changed", map[string]any{"from": old, "to": *cmd.Enabled})
				s.logger.Info("forced samples", "enabled", *cmd.Enabled)
			}
			reply["enabled"] = *cmd.Enabled
		default:
			reply = map[string]any{"status": "error", "error": fmt.Sprintf("unknown command %q (have: sample_now, set_enabled)", cmd.Command)}
		}
		if m.Reply != "" {
			b, _ := json.Marshal(reply)
			_ = m.Respond(b)
		}
	})
	if err != nil {
		cancel()
		return fmt.Errorf("subscribe %s: %w", s.commandSubject, err)
	}
	s.subs = append(s.subs, sub)

	s.logger.Info("sampler started", "program", s.cfg.program, "at_minute", s.cfg.atMinute, "sample_on_start", s.cfg.sampleOnStart, "enabled", s.cfg.enabled,
		"no_sample_windows", fmt.Sprint(s.cfg.noSample))
	return nil
}

// startupSample waits (at most startup_wait) for both components to report
// fresh readings, then takes a sample, unless one has already been taken.
func (s *Sampler) startupSample(ctx context.Context) {
	deadline := s.now().Add(s.cfg.startupWait)
	var err error
	for {
		if s.sampled.Load() {
			return
		}
		if _, err = s.fresh(ctx, s.pump); err == nil {
			if _, err = s.fresh(ctx, s.heatPump); err == nil {
				s.SampleOnce(ctx, "startup")
				return
			}
		}
		if !s.now().Before(deadline) {
			s.skip("startup", "components_unavailable", err)
			return
		}
		if !sleep(ctx, s.cfg.startupPoll) {
			return
		}
	}
}

func (s *Sampler) goSample(ctx context.Context, trigger string) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.SampleOnce(ctx, trigger)
	}()
}

// SampleOnce runs one sample unless one is already in progress.
func (s *Sampler) SampleOnce(ctx context.Context, trigger string) {
	if !s.busy.TryLock() {
		s.event("sample_skipped", map[string]any{"reason": "busy", "trigger": trigger})
		return
	}
	defer s.busy.Unlock()
	s.sample(ctx, trigger)
}

func (s *Sampler) sample(ctx context.Context, trigger string) {
	started := s.now()
	pr, err := s.fresh(ctx, s.pump)
	if err != nil {
		s.skip(trigger, "pump_unavailable", err)
		return
	}
	if running, _ := pr["running"].(bool); running {
		hr, _ := s.fresh(ctx, s.heatPump)
		s.publishResult(result{trigger: trigger, mode: "observed", started: started, pump: pr, heat: hr, ok: true})
		return
	}
	if !s.enabled.Load() {
		s.skip(trigger, "disabled", nil)
		return
	}
	if trigger != "manual" && s.quiet() {
		// Its own kind, not a sample_skipped reason: the recorder counts
		// events by kind, and the SamplesFailing alert needs to see it.
		s.event("sample_quiet", map[string]any{"trigger": trigger})
		s.logger.Info("sample skipped: no_sample_windows", "trigger", trigger)
		return
	}

	hr, err := s.fresh(ctx, s.heatPump)
	if err != nil {
		// We would have to turn the heat pump off without knowing whether to
		// turn it back on, so don't sample.
		s.skip(trigger, "heat_pump_unavailable", err)
		return
	}
	wasOn, _ := hr["power"].(bool)

	s.saveMarker(ctx, marker{Program: s.cfg.program, HeatPumpWasOn: wasOn, Started: started})
	res := result{trigger: trigger, mode: "forced", started: started, heatPumpWasOn: wasOn}
	defer func() {
		// Cleanup must finish even if the robot is shutting down.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		res.pumpStopped = s.retry(cctx, "stop pump program", func() error { return s.command(cctx, s.pump, "stop_program", "program", s.cfg.program) })
		if wasOn {
			ok := s.retry(cctx, "turn heat pump back on", func() error { return s.command(cctx, s.heatPump, "set_power", "on", true) })
			res.heatPumpRestored = &ok
			if !ok {
				s.event("heat_pump_restore_failed", map[string]any{"program": s.cfg.program})
			}
		}
		if res.pumpStopped && (!wasOn || *res.heatPumpRestored) {
			s.deleteMarker(cctx)
		}
		res.runSeconds = s.now().Sub(started).Seconds()
		s.publishResult(res)
	}()

	if wasOn {
		if err := s.command(ctx, s.heatPump, "set_power", "on", false); err != nil {
			res.err = fmt.Sprintf("turn heat pump off: %v", err)
			return
		}
	}

	// Watch for fresh readings before starting the pump so none are missed.
	pumpCh, heatCh, unsub, err := s.watch()
	if err != nil {
		res.err = err.Error()
		return
	}
	defer unsub()

	pumpStart := s.now().Truncate(time.Second)
	s.event("sample_started", map[string]any{"trigger": trigger, "program": s.cfg.program, "heat_pump_was_on": wasOn})
	if err := s.command(ctx, s.pump, "start_program", "program", s.cfg.program); err != nil {
		res.err = fmt.Sprintf("start pump program: %v", err)
		return
	}

	deadline := time.NewTimer(s.cfg.maxWait)
	defer deadline.Stop()
	var refresh <-chan time.Time
	var flowSince time.Time // ts of the first pump reading with flow
	for res.pump == nil || res.heat == nil {
		select {
		case <-ctx.Done():
			res.err = "interrupted: robot shutting down"
			return
		case <-deadline.C:
			res.timedOut = true
			return
		case m := <-pumpCh:
			if !after(m, pumpStart) || !truthy(m["running"]) || num(m["flow_gpm"]) <= 0 {
				continue
			}
			if res.pump == nil {
				res.pumpAfter = s.now().Sub(pumpStart).Seconds()
				flowSince = tsOf(m)
				// Water is moving: ask the heat pump for fresh polls rather
				// than waiting for its own (2m) interval. The first one lands
				// when min_flow_time has passed.
				t := time.NewTicker(s.cfg.heatRefresh)
				defer t.Stop()
				refresh = t.C
			}
			// Keep the newest reading: the first ones with flow are still
			// priming (high power and flow), so the one recorded should be
			// from when the water temperature is taken.
			res.pump = m
		case m := <-heatCh:
			// Only trust the water temperature once water has been moving for
			// min_flow_time, so it is pool water and not water that sat in the
			// pipe while the pump was off.
			if res.heat == nil && !flowSince.IsZero() && !tsOf(m).Before(flowSince.Add(s.cfg.minFlowTime)) &&
				truthy(m["water_flowing"]) && m["water_temp_status"] == "valid" {
				res.heat = m
				res.heatAfter = s.now().Sub(pumpStart).Seconds()
			}
		case <-refresh:
			_, _ = s.heatPump.DoCommand(ctx, map[string]any{"command": "refresh"})
		}
	}
	res.ok = true
}

// watch subscribes to both components' data subjects.
func (s *Sampler) watch() (pump, heat <-chan map[string]any, unsub func(), err error) {
	pc, hc := make(chan map[string]any, 32), make(chan map[string]any, 32)
	handler := func(ch chan map[string]any) nats.MsgHandler {
		return func(m *nats.Msg) {
			var v map[string]any
			if json.Unmarshal(m.Data, &v) == nil {
				select {
				case ch <- v:
				default:
				}
			}
		}
	}
	ps, err := s.conn.Subscribe(s.cfg.pumpSubject, handler(pc))
	if err != nil {
		return nil, nil, nil, err
	}
	hs, err := s.conn.Subscribe(s.cfg.heatPumpSubject, handler(hc))
	if err != nil {
		_ = ps.Unsubscribe()
		return nil, nil, nil, err
	}
	return pc, hc, func() { _ = ps.Unsubscribe(); _ = hs.Unsubscribe() }, nil
}

// fresh returns a component's readings if they are recent enough to trust.
func (s *Sampler) fresh(ctx context.Context, d device) (map[string]any, error) {
	r, err := d.Readings(ctx)
	if err != nil {
		return nil, err
	}
	if age := num(r["data_age_s"]); age > s.cfg.maxReadingAge.Seconds() {
		return nil, fmt.Errorf("readings are %.0fs old", age)
	}
	return r, nil
}

// command runs a DoCommand and turns an error status in the reply into an error.
func (s *Sampler) command(ctx context.Context, d device, name, argKey string, arg any) error {
	cmd := map[string]any{"command": name, argKey: arg}
	reply, err := d.DoCommand(ctx, cmd)
	if err != nil {
		return err
	}
	switch reply["status"] {
	case "error":
		return fmt.Errorf("%v", reply["error"])
	case "not_confirmed":
		// The write went out but the device did not confirm it in time.
		s.logger.Warn("command not confirmed by the device", "command", name, "error", reply["error"])
	}
	return nil
}

// retry runs fn up to cleanupAttempts times, cleanupDelay apart.
func (s *Sampler) retry(ctx context.Context, what string, fn func() error) bool {
	var err error
	for i := 0; i < s.cfg.cleanupAttempts; i++ {
		if err = fn(); err == nil {
			return true
		}
		s.logger.Warn("sampler cleanup step failed", "step", what, "attempt", i+1, "error", err)
		if i < s.cfg.cleanupAttempts-1 && !sleep(ctx, s.cfg.cleanupDelay) {
			break
		}
	}
	s.logger.Error("sampler cleanup step gave up", "step", what, "error", err)
	return false
}

// readMarker returns the marker of a sample a previous run left unfinished.
func (s *Sampler) readMarker(ctx context.Context) (marker, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entry, err := s.kv.Get(ctx, kvKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return marker{}, false
	}
	if err != nil {
		s.logger.Warn("read sampler marker", "error", err)
		return marker{}, false
	}
	var mk marker
	if json.Unmarshal(entry.Value(), &mk) != nil || mk.Program == "" {
		_ = s.kv.Delete(ctx, kvKey)
		return marker{}, false
	}
	return mk, true
}

// finishUnfinished runs the cleanup of a sample a previous run left behind.
// The caller holds busy. The components connect in the background, so it
// retries until they answer.
func (s *Sampler) finishUnfinished(ctx context.Context, mk marker) {
	s.logger.Warn("finishing a sample the previous run left unfinished", "program", mk.Program, "started", mk.Started, "heat_pump_was_on", mk.HeatPumpWasOn)
	for attempt := 0; attempt < 40; attempt++ { // ~20 minutes
		stopped := s.command(ctx, s.pump, "stop_program", "program", mk.Program) == nil
		restored := !mk.HeatPumpWasOn || s.command(ctx, s.heatPump, "set_power", "on", true) == nil
		if stopped && restored {
			s.deleteMarker(ctx)
			s.event("sample_recovered", map[string]any{"program": mk.Program, "heat_pump_restored": mk.HeatPumpWasOn})
			return
		}
		if !sleep(ctx, 30*time.Second) {
			return
		}
	}
	s.event("heat_pump_restore_failed", map[string]any{"program": mk.Program, "during": "recovery"})
}

func (s *Sampler) saveMarker(ctx context.Context, mk marker) {
	if s.kv == nil {
		return
	}
	b, _ := json.Marshal(mk)
	if _, err := s.kv.Put(ctx, kvKey, b); err != nil {
		s.logger.Warn("save sampler marker", "error", err)
	}
}

func (s *Sampler) deleteMarker(ctx context.Context) {
	if s.kv == nil {
		return
	}
	if err := s.kv.Delete(ctx, kvKey); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		s.logger.Warn("delete sampler marker", "error", err)
	}
}

type result struct {
	trigger, mode    string
	started          time.Time
	pump, heat       map[string]any
	ok, timedOut     bool
	err              string
	heatPumpWasOn    bool
	heatPumpRestored *bool
	pumpStopped      bool
	pumpAfter        float64
	heatAfter        float64
	runSeconds       float64
}

// publishResult writes one .data message per sample: the readings that matter
// for the pool, plus how the sample went.
func (s *Sampler) publishResult(r result) {
	out := map[string]any{
		"ts":      r.started.UTC().Format(time.RFC3339),
		"trigger": r.trigger,
		"mode":    r.mode,
		"ok":      r.ok,
	}
	copyNum := func(src map[string]any, keys ...string) {
		for _, k := range keys {
			if v, ok := src[k].(float64); ok && !math.IsNaN(v) {
				out[k] = v
			}
		}
	}
	copyNum(r.pump, "flow_gpm", "power_w", "speed_pct")
	copyNum(r.heat, "pool_temp_c", "inlet_temp_c", "outlet_temp_c", "ambient_temp_c")
	if r.heat != nil {
		out["water_flowing"] = truthy(r.heat["water_flowing"])
	}
	if r.mode == "forced" {
		out["timed_out"] = r.timedOut
		out["pump_stopped"] = r.pumpStopped
		out["heat_pump_was_on"] = r.heatPumpWasOn
		if r.heatPumpRestored != nil {
			out["heat_pump_restored"] = *r.heatPumpRestored
		}
		if r.pump != nil {
			out["pump_reading_after_s"] = math.Round(r.pumpAfter)
		}
		if r.heat != nil {
			out["heat_pump_reading_after_s"] = math.Round(r.heatAfter)
		}
		out["run_s"] = math.Round(r.runSeconds)
	}
	if r.err != "" {
		out["error"] = r.err
	}
	s.publish(s.dataSubject, out)
	s.sampled.Store(true)
	kind := "sample_done"
	if r.err != "" || r.timedOut {
		kind = "sample_incomplete"
	}
	s.event(kind, map[string]any{"mode": r.mode, "trigger": r.trigger})
	s.logger.Info("sample finished", "mode", r.mode, "ok", r.ok, "timed_out", r.timedOut, "error", r.err,
		"pool_temp_c", out["pool_temp_c"], "run_s", out["run_s"])
}

// quiet reports whether now is in no_sample_windows.
func (s *Sampler) quiet() bool {
	lt := s.now().In(s.cfg.location)
	return timewin.InAny(s.cfg.noSample, lt.Hour()*60+lt.Minute())
}

func (s *Sampler) skip(trigger, reason string, err error) {
	if reason == "disabled" {
		s.logger.Info("sample skipped: robot disabled", "trigger", trigger)
	} else {
		s.logger.Warn("sample skipped", "reason", reason, "error", err)
	}
	s.event("sample_skipped", map[string]any{"reason": reason, "trigger": trigger})
}

func (s *Sampler) event(kind string, fields map[string]any) {
	ev := map[string]any{"ts": s.now().UTC().Format(time.RFC3339), "kind": kind}
	for k, v := range fields {
		ev[k] = v
	}
	s.publish(s.eventSubject, ev)
}

func (s *Sampler) publish(subject string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	if err := s.conn.Publish(subject, b); err != nil {
		s.logger.Warn("publish", "subject", subject, "error", err)
	}
}

// Close stops new samples and waits for a running one to finish its cleanup.
func (s *Sampler) Close(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	for _, sub := range s.subs {
		_ = sub.Unsubscribe()
	}
	s.subs = nil
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		s.logger.Error("shutdown before sample cleanup finished; it will be finished on the next start")
	}
	return nil
}

// tsOf returns a reading's ts, or the zero time if it has none.
func tsOf(m map[string]any) time.Time {
	s, _ := m["ts"].(string)
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return ts
}

// after reports whether a reading's ts is at or after t.
func after(m map[string]any, t time.Time) bool {
	ts := tsOf(m)
	return !ts.IsZero() && !ts.Before(t)
}

func truthy(v any) bool { b, _ := v.(bool); return b }

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
