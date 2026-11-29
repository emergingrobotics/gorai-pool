// Package thermostat implements the "thermostat"/"pool" service: hold the pool
// at a target temperature (PTT) by deciding how long the pool pump runs, while
// the heat pump's own target (HPTT) stays set higher.
//
// The heat pump only heats while water flows, so pump run time is what spends
// the energy. With HPTT above PTT the heat pump heats hard whenever the pump
// runs, and this service stops the pump once the pool reaches PTT:
//
//   - A pool temperature counts only when the heat pump reports water flowing
//     and valid water temperatures, the reading is at most max_reading_age old,
//     and water has been flowing for min_flow_time (so it is pool water, not
//     water that sat in the pipe).
//   - When such a reading is at or above PTT while a pump program runs, the
//     service sends the pump "stop" (stops whatever program is running).
//   - Pentair schedules start the pump again later; each time water flows the
//     check repeats after the settle time.
//
// Safeguards:
//
//   - Filtration: a program is not stopped until the pump has run
//     min_filter_hours today (local time); until then a "stop_deferred" event
//     is published instead. Run time is counted from the pump's own readings
//     and saved in NATS JetStream KV, so a restart does not reset it.
//   - The sampler's forced sample (its program, or between its sample_started
//     and sample_done/sample_incomplete events) is never interfered with.
//   - The heat pump is never commanded: its power and target are left alone.
//   - dry_run publishes "stop_dry_run" instead of stopping anything.
//
// State goes to gorai.<robot_id>.<name>.data on every clock tick; events to
// gorai.<robot_id>.<name>.event. Commands on gorai.<robot_id>.<name>.command
// (request/reply JSON): {"command":"get_state"} and
// {"command":"set_ptt","f":88} (lasts until restart; set ptt_f in the config
// to keep it).
package thermostat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/emergingrobotics/gorai/pkg/registry"
)

func init() {
	registry.RegisterService("thermostat", "pool", New)
}

const kvBucket = "gorai_pool_thermostat"

// device is what the thermostat needs from the pump component.
type device interface {
	DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error)
}

// Thermostat is the service instance.
type Thermostat struct {
	cfg    *config
	logger *slog.Logger
	conn   *nats.Conn
	pump   device
	now    func() time.Time

	dataSubject, eventSubject, commandSubject string

	mu            sync.Mutex
	pttF          float64
	pumpRunning   bool
	pumpProgram   string
	pumpAt        time.Time // ts of the last pump reading
	flowSince     time.Time // ts of the first running-with-flow reading of this run
	day           string    // local date filterTime counts for
	filterTime    time.Duration
	poolC         *float64 // last trusted pool temperature
	poolAt        time.Time
	reached       bool // last trusted reading was at or above PTT
	samplerSince  time.Time
	stopping      bool
	lastStop      time.Time
	deferredOnRun bool // stop_deferred is published once per run, not per reading

	kv     jetstream.KeyValue // nil when JetStream is unavailable
	subs   []*nats.Subscription
	cancel context.CancelFunc
	runCtx context.Context
	wg     sync.WaitGroup
}

// New builds the service. The pump component must be in the same robot.
func New(ctx context.Context, deps registry.Dependencies, conf registry.Config) (any, error) {
	cfg, err := parseConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("thermostat config: %w", err)
	}
	if deps == nil {
		return nil, fmt.Errorf("thermostat: no dependencies")
	}
	t := &Thermostat{cfg: cfg, logger: slog.Default(), now: time.Now, pttF: cfg.pttF}
	if v, err := deps.Get("logger"); err == nil {
		if l, ok := v.(*slog.Logger); ok {
			t.logger = l
		}
	}
	if v, err := deps.Get("nats"); err == nil {
		t.conn, _ = v.(*nats.Conn)
	}
	if t.conn == nil {
		return nil, fmt.Errorf("thermostat: NATS connection unavailable")
	}
	v, err := deps.Get(cfg.pumpName)
	if err != nil || v == nil {
		return nil, fmt.Errorf("thermostat: component %q not found", cfg.pumpName)
	}
	d, ok := v.(device)
	if !ok {
		return nil, fmt.Errorf("thermostat: component %q does not support DoCommand", cfg.pumpName)
	}
	t.pump = d
	t.logger = t.logger.With("service", "thermostat")
	base := fmt.Sprintf("gorai.%s.%s", cfg.robotID, cfg.name)
	t.dataSubject, t.eventSubject, t.commandSubject = base+".data", base+".event", base+".command"
	return t, nil
}

// Start opens the KV store, restores today's filtration time and subscribes.
func (t *Thermostat) Start(ctx context.Context) error {
	t.mu.Lock()
	if t.cancel != nil {
		t.mu.Unlock()
		return fmt.Errorf("thermostat already started")
	}
	t.runCtx, t.cancel = context.WithCancel(ctx)
	t.mu.Unlock()

	if js, err := jetstream.New(t.conn); err == nil {
		kctx, kcancel := context.WithTimeout(ctx, 10*time.Second)
		kv, err := js.CreateOrUpdateKeyValue(kctx, jetstream.KeyValueConfig{
			Bucket: kvBucket, Description: "gorai-pool thermostat: pump run time per day", TTL: 72 * time.Hour,
		})
		kcancel()
		if err != nil {
			t.logger.Warn("JetStream KV unavailable; filtration time restarts from 0 after a restart", "error", err)
		} else {
			t.kv = kv
		}
	}
	t.mu.Lock()
	t.day = t.dayOf(t.now())
	t.mu.Unlock()
	t.loadFilter(ctx)

	handlers := []struct {
		subject string
		fn      nats.MsgHandler
	}{
		{t.cfg.pumpSubject, func(m *nats.Msg) { t.onPump(decode(m)) }},
		{t.cfg.heatPumpSubject, func(m *nats.Msg) { t.onHeat(decode(m)) }},
		{t.cfg.samplerEventSubj, func(m *nats.Msg) { t.onSampler(decode(m)) }},
		{t.cfg.tickSubject, func(*nats.Msg) { t.onTick() }},
		{t.commandSubject, t.onCommand},
	}
	for _, h := range handlers {
		sub, err := t.conn.Subscribe(h.subject, h.fn)
		if err != nil {
			_ = t.Close(context.Background())
			return fmt.Errorf("subscribe %s: %w", h.subject, err)
		}
		t.mu.Lock()
		t.subs = append(t.subs, sub)
		t.mu.Unlock()
	}
	t.logger.Info("thermostat started", "ptt_f", t.cfg.pttF, "min_filter_hours", t.cfg.minFilter.Hours(), "dry_run", t.cfg.dryRun)
	return nil
}

// onPump tracks whether the pump runs, since when water flows, and run time.
func (t *Thermostat) onPump(m map[string]any) {
	if m == nil {
		return
	}
	ts := tsOr(m, t.now())
	running := truthy(m["running"])
	flowing := running && num(m["flow_gpm"]) > 0

	t.mu.Lock()
	defer t.mu.Unlock()
	if ts.Before(t.pumpAt) {
		return // out of order
	}
	t.rollDay(ts)
	if t.pumpRunning && !t.pumpAt.IsZero() {
		gap := ts.Sub(t.pumpAt)
		if gap > t.cfg.maxRunGap {
			gap = t.cfg.maxRunGap
		}
		t.filterTime += gap
	}
	t.pumpRunning, t.pumpAt = running, ts
	if name, _ := m["active_program_name"].(string); name != "" || !running {
		t.pumpProgram = name
	}
	switch {
	case !flowing:
		t.flowSince = time.Time{}
		t.deferredOnRun = false
	case t.flowSince.IsZero():
		t.flowSince = ts
	}
}

// onHeat acts on a heat pump reading.
func (t *Thermostat) onHeat(m map[string]any) {
	if m == nil {
		return
	}
	ts := tsOr(m, time.Time{})
	pool, ok := m["pool_temp_c"].(float64)

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	switch {
	case !ok || ts.IsZero() || now.Sub(ts) > t.cfg.maxReadingAge:
		return
	case !truthy(m["water_flowing"]) || m["water_temp_status"] != "valid":
		return
	case t.flowSince.IsZero() || ts.Before(t.flowSince.Add(t.cfg.minFlowTime)):
		return // water in the pipe, not the pool
	}
	t.poolC, t.poolAt = &pool, ts
	pttC := fToC(t.pttF)
	t.reached = pool >= pttC
	if !t.reached || !t.pumpRunning {
		return
	}

	fields := map[string]any{"pool_temp_c": pool, "ptt_f": t.pttF, "program": t.pumpProgram}
	switch {
	case t.stopping || now.Sub(t.lastStop) < t.cfg.stopCooldown:
		return
	case t.samplerBusy(now) || (t.pumpProgram != "" && t.pumpProgram == t.cfg.samplerProgramName):
		return // the sampler stops its own program
	case t.filterTime < t.cfg.minFilter:
		if !t.deferredOnRun {
			t.deferredOnRun = true
			fields["reason"] = "filtration"
			fields["filter_s"] = math.Round(t.filterTime.Seconds())
			fields["min_filter_s"] = t.cfg.minFilter.Seconds()
			t.event("stop_deferred", fields)
		}
		return
	case t.cfg.dryRun:
		t.lastStop = now
		t.event("stop_dry_run", fields)
		return
	}
	t.stopping, t.lastStop = true, now
	t.event("ptt_reached", fields)
	t.wg.Add(1)
	go t.stop(fields)
}

// stop sends the pump "stop" (whatever program is running).
func (t *Thermostat) stop(fields map[string]any) {
	defer t.wg.Done()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.runCtx), t.cfg.commandTimeout)
	defer cancel()
	reply, err := t.pump.DoCommand(ctx, map[string]any{"command": "stop"})
	if err == nil && reply["status"] == "error" {
		err = fmt.Errorf("%v", reply["error"])
	}
	t.mu.Lock()
	t.stopping = false
	t.lastStop = t.now()
	if err != nil {
		fields["error"] = err.Error()
		t.event("stop_failed", fields)
		t.logger.Warn("stop pump failed", "error", err)
	} else {
		fields["confirmed"] = reply["status"] == "ok"
		t.event("pump_stopped", fields)
		t.logger.Info("pool at target: pump stopped", "pool_temp_c", fields["pool_temp_c"], "ptt_f", fields["ptt_f"], "program", fields["program"])
	}
	t.mu.Unlock()
}

// onSampler notes a forced sample in progress.
func (t *Thermostat) onSampler(m map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch m["kind"] {
	case "sample_started":
		t.samplerSince = t.now()
	case "sample_done", "sample_incomplete", "sample_recovered":
		t.samplerSince = time.Time{}
	}
}

func (t *Thermostat) samplerBusy(now time.Time) bool {
	return !t.samplerSince.IsZero() && now.Sub(t.samplerSince) < t.cfg.samplerBusyMax
}

// onTick publishes state and saves today's run time.
func (t *Thermostat) onTick() {
	t.mu.Lock()
	t.rollDay(t.now())
	st := t.stateLocked()
	day, ft := t.day, t.filterTime
	t.mu.Unlock()
	t.publish(t.dataSubject, st)
	t.saveFilter(day, ft)
}

func (t *Thermostat) stateLocked() map[string]any {
	now := t.now()
	st := map[string]any{
		"ts":           now.UTC().Format(time.RFC3339),
		"ptt_f":        t.pttF,
		"ptt_c":        round2(fToC(t.pttF)),
		"pump_running": t.pumpRunning,
		"filter_s":     math.Round(t.filterTime.Seconds()),
		"min_filter_s": t.cfg.minFilter.Seconds(),
		"filter_met":   t.filterTime >= t.cfg.minFilter,
		"dry_run":      t.cfg.dryRun,
	}
	if t.poolC != nil {
		st["pool_temp_c"] = *t.poolC
		st["pool_temp_age_s"] = math.Round(now.Sub(t.poolAt).Seconds())
		st["at_target"] = t.reached
	}
	return st
}

// rollDay resets the run time when the local date changes. Caller holds mu.
func (t *Thermostat) rollDay(ts time.Time) {
	if d := t.dayOf(ts); d > t.day {
		t.day, t.filterTime = d, 0
	}
}

func (t *Thermostat) dayOf(ts time.Time) string { return ts.In(t.cfg.location).Format("2006-01-02") }

func (t *Thermostat) onCommand(m *nats.Msg) {
	var cmd struct {
		Command string   `json:"command"`
		F       *float64 `json:"f"`
	}
	reply := map[string]any{"status": "ok"}
	if err := json.Unmarshal(m.Data, &cmd); err != nil {
		reply = map[string]any{"status": "error", "error": "invalid JSON"}
	} else {
		switch cmd.Command {
		case "get_state":
			t.mu.Lock()
			reply["state"] = t.stateLocked()
			t.mu.Unlock()
		case "set_ptt":
			if cmd.F == nil {
				reply = map[string]any{"status": "error", "error": `set_ptt needs "f" (°F)`}
			} else if err := validPTT(*cmd.F); err != nil {
				reply = map[string]any{"status": "error", "error": err.Error()}
			} else {
				t.mu.Lock()
				old := t.pttF
				t.pttF = *cmd.F
				t.reached = t.poolC != nil && *t.poolC >= fToC(t.pttF)
				t.event("ptt_changed", map[string]any{"from_f": old, "to_f": t.pttF})
				t.mu.Unlock()
				t.logger.Info("PTT changed", "from_f", old, "to_f", *cmd.F)
				reply["ptt_f"] = *cmd.F
			}
		default:
			reply = map[string]any{"status": "error", "error": fmt.Sprintf("unknown command %q (have: get_state, set_ptt)", cmd.Command)}
		}
	}
	if m.Reply != "" {
		b, _ := json.Marshal(reply)
		_ = m.Respond(b)
	}
}

func (t *Thermostat) loadFilter(ctx context.Context) {
	if t.kv == nil {
		return
	}
	t.mu.Lock()
	day := t.day
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entry, err := t.kv.Get(ctx, "filter."+day)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	if err != nil {
		t.logger.Warn("read filtration time", "error", err)
		return
	}
	s, err := strconv.ParseFloat(string(entry.Value()), 64)
	if err != nil {
		return
	}
	t.mu.Lock()
	if t.day == day {
		t.filterTime = time.Duration(s * float64(time.Second))
	}
	t.mu.Unlock()
}

func (t *Thermostat) saveFilter(day string, d time.Duration) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := t.kv.Put(ctx, "filter."+day, []byte(strconv.FormatFloat(math.Round(d.Seconds()), 'f', 0, 64))); err != nil {
		t.logger.Debug("save filtration time", "error", err)
	}
}

// event publishes on the event subject. Callers may hold mu.
func (t *Thermostat) event(kind string, fields map[string]any) {
	ev := map[string]any{"ts": t.now().UTC().Format(time.RFC3339), "kind": kind}
	for k, v := range fields {
		ev[k] = v
	}
	t.publish(t.eventSubject, ev)
}

func (t *Thermostat) publish(subject string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	if err := t.conn.Publish(subject, b); err != nil {
		t.logger.Warn("publish", "subject", subject, "error", err)
	}
}

// Close unsubscribes, saves today's run time and waits for a stop in flight.
func (t *Thermostat) Close(ctx context.Context) error {
	t.mu.Lock()
	cancel := t.cancel
	t.cancel = nil
	for _, sub := range t.subs {
		_ = sub.Unsubscribe()
	}
	t.subs = nil
	day, ft := t.day, t.filterTime
	t.mu.Unlock()
	if cancel == nil {
		return nil
	}
	t.saveFilter(day, ft)
	cancel()
	done := make(chan struct{})
	go func() { t.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return nil
}

func decode(m *nats.Msg) map[string]any {
	var v map[string]any
	if json.Unmarshal(m.Data, &v) != nil {
		return nil
	}
	return v
}

// tsOr returns a reading's ts, or def if it has none.
func tsOr(m map[string]any, def time.Time) time.Time {
	s, _ := m["ts"].(string)
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return def
	}
	return ts
}

func truthy(v any) bool { b, _ := v.(bool); return b }

func num(v any) float64 { f, _ := v.(float64); return f }

func round2(f float64) float64 { return math.Round(f*100) / 100 }
