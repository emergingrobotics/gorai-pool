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
// Time windows (daily, local time):
//
//   - swim_windows: when people may swim. If the pool is at or below PTT minus
//     restart_margin_f and the pump is off, start heat_program to heat it; the
//     PTT check above stops it. With the pump off the pool temperature comes
//     from the sampler's hourly reading (at most max_sample_age old). A run the
//     thermostat started is stopped when the swimming window ends; that it
//     started the run is saved in KV, so a restart mid-run does not forget it.
//   - no_swim_windows: nobody swims. Any program (other than the sampler's) is
//     stopped, whatever the temperature, once the day's filtration is met. The
//     thermostat never starts the pump here; the sampler still reads the
//     temperature.
//   - Outside both: only the PTT stop applies.
//   - filter_windows: the day's filtration is their total length (it replaces
//     min_filter_hours). In one, with the pump off and today's run time short,
//     heat_program is started to filter, heat pump off, and stopped once the
//     run time is met (filter_met). Heating comes first: when a heating start
//     is wanted during a filtration run, the run becomes a heating run. All
//     run time counts, heating's included.
//
// Pre-heating (preheat: true; docs/preheat.md): with the pump off and no
// swimming window on, heat_program is started early enough that the pool
// reaches PTT as the next swimming window opens: (PTT - pool) / heat rate x
// preheat_margin hours before it, but never more than preheat_max before. That
// run is not stopped by a no-swim window or for being outside a swimming
// window until its window has started; it becomes that window's run. The rate
// starts at heat_rate_f_per_h and is learned from the thermostat's own runs
// (3h or longer, 1 °C or more), saved in KV.
//
// Safeguards:
//
//   - Filtration: a program is not stopped until the pump has run
//     min_filter_hours today (local time); until then a "stop_deferred" event
//     is published instead. Run time is counted from the pump's own readings
//     and saved in NATS JetStream KV, so a restart does not reset it.
//   - The sampler's forced sample (its program, or between its sample_started
//     and sample_done/sample_incomplete events) is never interfered with.
//   - The heat pump is on only while the thermostat is heating the pool, off
//     at every other time (robot disabled, no swimming window, pool at PTT;
//     heatpower.go). Its target is left alone unless
//     hptt_c is set; then it is kept at hptt_c (set_temperature whenever a
//     reading shows another target, at most every 10 minutes). hptt_c must be
//     above PTT.
//
// State goes to gorai.<robot_id>.<name>.data on every clock tick; events to
// gorai.<robot_id>.<name>.event. Commands on gorai.<robot_id>.<name>.command
// (request/reply JSON): {"command":"get_state"} and
// {"command":"set_ptt","f":88} (lasts until restart; set ptt_f in the config
// to keep it), {"command":"set_swim_today","windows":["12:00-14:00"]} (replaces
// swim_windows for the rest of today's local date, [] for no swimming today;
// saved in KV so a restart keeps it, and tomorrow is back to swim_windows) and
// {"command":"clear_swim_today"}, and {"command":"preheat_today","set":false}
// (no pre-heating for the rest of today; "set":true undoes it), and
// {"command":"set_hptt","c":40} (the heat pump target until restart; 0 = leave
// it alone), {"command":"set_enabled","enabled":false} (hands-off, see
// enabled.go) and {"command":"set_swim_windows","windows":["14:00-18:00"]}
// (every day's swimming windows, until restart; swim_windows in the config
// keeps them).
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

// runKey holds the heating run the thermostat started (JSON: started, kind,
// ready_by for a pre-heat), and is deleted once that run is over. A restart in the middle of a run (a
// deploy, a crash, a reboot) restores it, so the run still ends with the
// swimming window instead of heating on until the no-swim window.
const runKey = "heat_run"

// device is what the thermostat needs from the pump component.
type device interface {
	DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error)
}

// Thermostat is the service instance.
type Thermostat struct {
	cfg      *config
	logger   *slog.Logger
	conn     *nats.Conn
	pump     device
	heatPump device // nil unless hptt_c is set
	now      func() time.Time

	dataSubject, eventSubject, commandSubject string

	mu             sync.Mutex
	pttF           float64
	pumpRunning    bool
	pumpProgram    string
	pumpAt         time.Time // ts of the last pump reading
	flowSince      time.Time // ts of the first running-with-flow reading of this run
	day            string    // local date filterTime counts for
	filterTime     time.Duration
	poolC          *float64 // last trusted pool temperature
	poolAt         time.Time
	reached        bool // last trusted reading was at or above PTT
	samplerSince   time.Time
	stopping       bool
	lastStop       time.Time
	deferredOnRun  bool // stop_deferred is published once per run, not per reading
	starting       bool
	lastStart      time.Time
	ownRun         bool      // the current run was started by the thermostat to heat (saved as runKey)
	runKind        string    // kindHeat or kindPreheat, while ownRun
	readyBy        time.Time // kindPreheat: the swimming window start it heats for
	runFirstC      float64   // first and last trusted pool readings of our run (rate learning)
	runFirstAt     time.Time
	runLastC       float64
	runLastAt      time.Time
	learnedRate    float64  // °F/h learned from our runs (0 = none yet)
	skipDay        string   // local date pre-heating is skipped (preheat_today false)
	swimDay        string   // local date swimToday applies to ("" = no override)
	swimToday      []window // that day's swimming windows, in place of swim
	swim           []window // every day's swimming windows (cfg.swim; set_swim_windows changes it)
	hpttC          float64  // heat pump target to keep (0 = leave it alone)
	hpTargetC      *float64 // heat pump target as last reported
	hpttSetting    bool
	hpttLastTry    time.Time
	enabled        bool      // robot control on (see enabled.go)
	hpPower        *bool     // heat pump power as last reported
	hpPowerAt      time.Time // ts of that reading
	samplerEndedAt time.Time // when the last sample ended (see powerLocked)
	hpOnline       bool
	hpPowerSetting bool
	hpPowerLastTry time.Time

	kv     jetstream.KeyValue // nil when JetStream is unavailable
	subs   []*nats.Subscription
	cancel context.CancelFunc
	runCtx context.Context
	wg     sync.WaitGroup

	runSaveMu sync.Mutex // serialises saveRun; held before mu, never inside it
	savedRun  string     // runKey's value as last read or written ("" = none)

	rateSaveMu sync.Mutex // serialises saveRate, like runSaveMu
	savedRate  string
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
	t := &Thermostat{cfg: cfg, logger: slog.Default(), now: time.Now, pttF: cfg.pttF, enabled: cfg.enabled, swim: cfg.swim}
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
	if cfg.hpttC > 0 {
		v, err := deps.Get(cfg.heatPumpName)
		hp, ok := v.(device)
		if err != nil || !ok {
			return nil, fmt.Errorf("thermostat: hptt_c needs heat pump component %q with DoCommand", cfg.heatPumpName)
		}
		t.heatPump, t.hpttC = hp, cfg.hpttC
	} else if v, err := deps.Get(cfg.heatPumpName); err == nil {
		t.heatPump, _ = v.(device) // for set_hptt
	}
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
	t.loadSwim(ctx)
	t.loadRun(ctx)
	t.loadPreheat(ctx)
	t.dropHold(ctx)

	handlers := []struct {
		subject string
		fn      nats.MsgHandler
	}{
		{t.cfg.pumpSubject, func(m *nats.Msg) { t.onPump(decode(m)) }},
		{t.cfg.heatPumpSubject, func(m *nats.Msg) { t.onHeat(decode(m)) }},
		{t.cfg.samplerEventSubj, func(m *nats.Msg) { t.onSampler(decode(m)) }},
		{t.cfg.samplerDataSubj, func(m *nats.Msg) { t.onSample(decode(m)) }},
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
	t.mu.Lock()
	today, every := fmt.Sprint(t.swimLocked(t.now())), fmt.Sprint(t.swim)
	t.mu.Unlock()
	t.logger.Info("thermostat started", "ptt_f", t.cfg.pttF, "min_filter_hours", t.cfg.minFilter.Hours(),
		"swim_windows", every, "swim_windows_today", today, "no_swim_windows", fmt.Sprint(t.cfg.noSwim),
		"heat_program", t.cfg.heatProgram, "restart_margin_f", t.cfg.restartMarginF,
		"preheat", t.cfg.preheat, "preheat_max", t.cfg.preheatMax.String(), "hptt_c", t.cfg.hpttC, "enabled", t.cfg.enabled)
	return nil
}

// onPump tracks whether the pump runs, since when water flows, and run time.
func (t *Thermostat) onPump(m map[string]any) {
	if m == nil {
		return
	}
	running := truthy(m["running"])
	flowing := running && num(m["flow_gpm"]) > 0

	t.mu.Lock()
	defer t.mu.Unlock()
	ts := tsOr(m, t.now())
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
	wasRunning := t.pumpRunning
	t.pumpRunning, t.pumpAt = running, ts
	if name, _ := m["active_program_name"].(string); name != "" || !running {
		t.pumpProgram = name
	}
	// Someone (a schedule, a person) replaced the heating program: not ours any more.
	if running && t.pumpProgram != "" && t.pumpProgram != t.cfg.heatProgram {
		t.endRunLocked()
	}
	switch {
	case !flowing:
		t.flowSince = time.Time{}
		t.deferredOnRun = false
	case t.flowSince.IsZero():
		t.flowSince = ts
	}
	// A heating run is over when the pump goes from running to off, or never
	// started at all.
	if !running && (wasRunning || ts.Sub(t.lastStart) > 5*time.Minute) {
		t.endRunLocked()
	}
	t.evaluateLocked()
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
	if !ts.IsZero() && now.Sub(ts) <= t.cfg.maxReadingAge {
		t.checkHPTTLocked(m, now)
		if p, ok := m["power"].(bool); ok {
			t.hpPower, t.hpPowerAt = &p, ts
			online, known := m["online"].(bool)
			t.hpOnline = !known || online
			t.powerLocked(now)
		}
	}
	switch {
	case !ok || ts.IsZero() || now.Sub(ts) > t.cfg.maxReadingAge:
		return
	case !truthy(m["water_flowing"]) || m["water_temp_status"] != "valid":
		return
	case t.flowSince.IsZero() || ts.Before(t.flowSince.Add(t.cfg.minFlowTime)):
		return // water in the pipe, not the pool
	}
	t.poolC, t.poolAt = &pool, ts
	t.reached = pool >= fToC(t.pttF)
	t.noteRunReadingLocked(pool, ts)
	t.evaluateLocked()
}

// onSample takes the pool temperature from a sampler result: with the pump
// off it is the only reading of the pool.
func (t *Thermostat) onSample(m map[string]any) {
	if m == nil || !truthy(m["ok"]) || !truthy(m["water_flowing"]) {
		return
	}
	pool, ok := m["pool_temp_c"].(float64)
	ts := tsOr(m, time.Time{})
	if !ok || ts.IsZero() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if ts.Before(t.poolAt) {
		return
	}
	t.poolC, t.poolAt = &pool, ts
	t.reached = pool >= fToC(t.pttF)
	t.evaluateLocked()
}

// windowLocked says which window now is in: "swim", "no_swim" or "".
func (t *Thermostat) windowLocked(now time.Time) string {
	lt := now.In(t.cfg.location)
	m := lt.Hour()*60 + lt.Minute()
	switch {
	case inAny(t.swimLocked(now), m):
		return "swim"
	case inAny(t.cfg.noSwim, m):
		return "no_swim"
	}
	return ""
}

// swimLocked returns the swimming windows for now's local date: today's
// override if one is set, otherwise swim_windows. Caller holds mu.
func (t *Thermostat) swimLocked(now time.Time) []window {
	if t.swimDay != "" && t.swimDay == t.dayOf(now) {
		return t.swimToday
	}
	return t.swim
}

// checkSwimToday validates a one-day override: windows within the day (none
// crossing midnight), clear of no_swim_windows, and a heat program to run.
func (t *Thermostat) checkSwimToday(ws []window) error {
	for _, w := range ws {
		if w.end < w.start {
			return fmt.Errorf("%s crosses midnight; a one-day window must end the same day", w)
		}
		for m := w.start; m < w.end; m++ {
			if inAny(t.cfg.noSwim, m) {
				return fmt.Errorf("%s overlaps no_swim_windows %v at %02d:%02d", w, t.cfg.noSwim, m/60, m%60)
			}
		}
	}
	if len(ws) > 0 && t.cfg.heatProgram == "" {
		return fmt.Errorf("heat_program is not configured, so there is nothing to heat with")
	}
	return nil
}

func windowStrings(ws []window) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.String())
	}
	return out
}

// reachedThisRunLocked: the latest pool reading is pool water from the
// current run (not the pipe, not an earlier run), recent, and at or above PTT.
func (t *Thermostat) reachedThisRunLocked(now time.Time) bool {
	return t.reached && !t.flowSince.IsZero() && !t.poolAt.Before(t.flowSince.Add(t.cfg.minFlowTime)) &&
		now.Sub(t.poolAt) <= t.cfg.maxReadingAge
}

// stopReasonLocked says why the program running now should be stopped, or ""
// to let it run. Caller holds mu.
func (t *Thermostat) stopReasonLocked(now time.Time, win string) string {
	if !t.enabled {
		// Hands-off: only our own run is stopped, so the robot never leaves the
		// pump running on its behalf.
		if t.ownRun {
			return reasonDisable
		}
		return ""
	}
	// Our filtration run goes on until the day's filtration is met.
	if t.ownRun && t.runKind == kindFilter {
		if t.filterTime >= t.cfg.minFilter {
			return "filter_met"
		}
		return ""
	}
	// Our pre-heat, still wanted, carries on through a no-swim window and
	// outside swimming windows until its window starts.
	preheating := t.preheatingLocked(now)
	keep := preheating && t.preheatWantedLocked(now)
	switch {
	case t.reachedThisRunLocked(now):
		return "ptt_reached"
	case preheating && !keep:
		return "preheat_cancelled"
	case win == "no_swim" && !keep:
		return "no_swim_window"
	case t.ownRun && win != "swim" && !keep:
		return "swim_window_ended"
	}
	return ""
}

// evaluateLocked decides whether to stop or start the pump, and sets the heat
// pump's power to match (heatpower.go). It runs on every pump, heat pump and
// sampler reading and on every clock tick. Caller holds mu.
func (t *Thermostat) evaluateLocked() {
	now := t.now()
	t.powerLocked(now)
	if t.stopping || t.starting || t.samplerBusy(now) {
		return
	}
	win := t.windowLocked(now)
	if t.pumpRunning {
		if t.pumpProgram != "" && t.pumpProgram == t.cfg.samplerProgramName {
			return // the sampler stops its own program
		}
		reason := t.stopReasonLocked(now, win)
		if reason == "" {
			// Heating comes first: our filtration run becomes a heating run
			// (the same program; the heat pump comes on), and its time still
			// counts as filtration.
			if t.ownRun && t.runKind == kindFilter {
				if kind, readyBy, fields, ok := t.heatStartLocked(now, win); ok {
					fields["from_filter"] = true
					t.beginRunLocked(kind, readyBy, fields) // saved on the next tick
				}
			}
			return
		}
		if now.Sub(t.lastStop) < t.cfg.stopCooldown {
			return
		}
		fields := map[string]any{"reason": reason, "ptt_f": t.pttF, "program": t.pumpProgram}
		if t.poolC != nil {
			fields["pool_temp_c"] = *t.poolC
		}
		if t.filterTime < t.cfg.minFilter {
			if !t.deferredOnRun {
				t.deferredOnRun = true
				fields["deferred"] = reason
				fields["reason"] = "filtration"
				fields["filter_s"] = math.Round(t.filterTime.Seconds())
				fields["min_filter_s"] = t.cfg.minFilter.Seconds()
				t.event("stop_deferred", fields)
			}
			return
		}
		t.stopping, t.lastStop = true, now
		t.event(reason, fields)
		t.wg.Add(1)
		go t.stop(fields)
		return
	}

	// Pump off: heat in a swimming window, or pre-heat for the next one, from a
	// recent pool reading; failing that, filter in a filtration window. Only
	// when the pump's own state is known.
	if !t.enabled || t.pumpAt.IsZero() || now.Sub(t.pumpAt) > t.cfg.maxReadingAge {
		return
	}
	if now.Sub(t.lastStart) < t.cfg.startCooldown || now.Sub(t.lastStop) < t.cfg.stopCooldown {
		return
	}
	kind, readyBy, fields, ok := t.heatStartLocked(now, win)
	if !ok {
		if !t.filterDueLocked(now) {
			return
		}
		kind, readyBy = kindFilter, time.Time{}
		fields = map[string]any{"program": t.cfg.heatProgram, "filter_s": math.Round(t.filterTime.Seconds()),
			"min_filter_s": t.cfg.minFilter.Seconds()}
	}
	t.starting, t.lastStart = true, now
	t.wg.Add(1)
	go t.start(kind, readyBy, fields)
}

// heatStartLocked says whether to heat now: in a swimming window with the pool
// at or below PTT - restart_margin_f, or to pre-heat for the next window; from
// a pool reading at most max_sample_age old. Caller holds mu.
func (t *Thermostat) heatStartLocked(now time.Time, win string) (kind string, readyBy time.Time, fields map[string]any, ok bool) {
	if !t.enabled || t.poolC == nil || now.Sub(t.poolAt) > t.cfg.maxSampleAge {
		return "", time.Time{}, nil, false
	}
	fields = map[string]any{"pool_temp_c": *t.poolC, "ptt_f": t.pttF, "program": t.cfg.heatProgram,
		"start_at_or_below_f": t.pttF - t.cfg.restartMarginF}
	if win == "swim" {
		if *t.poolC > fToC(t.pttF-t.cfg.restartMarginF) {
			return "", time.Time{}, nil, false
		}
		return kindHeat, time.Time{}, fields, true
	}
	p, ok := t.planLocked(now)
	if !ok || now.Before(p.startAt) {
		return "", time.Time{}, nil, false
	}
	fields["ready_by"] = p.readyBy.UTC().Format(time.RFC3339)
	fields["need_h"] = round2(p.needH)
	fields["rate_f_per_h"] = round2(p.rate)
	fields["expected_f_at_ready"] = round2(p.expectedF)
	fields["short"] = p.short
	return kindPreheat, p.readyBy, fields, true
}

// filterDueLocked: now is in a filtration window and today's filtration is not
// met yet. Caller holds mu.
func (t *Thermostat) filterDueLocked(now time.Time) bool {
	if len(t.cfg.filter) == 0 || t.cfg.heatProgram == "" || t.filterTime >= t.cfg.minFilter {
		return false
	}
	lt := now.In(t.cfg.location)
	return inAny(t.cfg.filter, lt.Hour()*60+lt.Minute())
}

// start starts the heating program, for a swimming window (kindHeat) or ahead
// of one (kindPreheat, for readyBy).
func (t *Thermostat) start(kind string, readyBy time.Time, fields map[string]any) {
	defer t.wg.Done()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.runCtx), t.cfg.commandTimeout)
	defer cancel()
	reply, err := t.pump.DoCommand(ctx, map[string]any{"command": "start_program", "program": t.cfg.heatProgram})
	if err == nil && reply["status"] == "error" {
		err = fmt.Errorf("%v", reply["error"])
	}
	t.mu.Lock()
	t.starting = false
	t.lastStart = t.now()
	if err != nil {
		fields["error"] = err.Error()
		t.event("start_failed", fields)
		t.logger.Warn("start heating failed", "program", t.cfg.heatProgram, "error", err)
		t.mu.Unlock()
		return
	}
	t.beginRunLocked(kind, readyBy, fields)
	t.mu.Unlock()
	t.saveRun()
}

// beginRunLocked makes the running program our run of that kind, and says so.
// Caller holds mu.
func (t *Thermostat) beginRunLocked(kind string, readyBy time.Time, fields map[string]any) {
	t.ownRun, t.runKind, t.readyBy = true, kind, readyBy
	t.runFirstAt, t.runLastAt = time.Time{}, time.Time{}
	switch kind {
	case kindFilter:
		t.event("filter_started", fields)
		t.logger.Info("filtering: the day's filtration is not met", "filter_s", fields["filter_s"], "min_filter_s", fields["min_filter_s"])
	case kindPreheat:
		t.event("preheat_started", fields)
		if fields["short"] == true {
			t.event("preheat_short", map[string]any{"ready_by": fields["ready_by"], "need_h": fields["need_h"],
				"expected_f_at_ready": fields["expected_f_at_ready"], "ptt_f": t.pttF})
		}
		t.logger.Info("pre-heating for the next swimming window", "pool_temp_c", fields["pool_temp_c"],
			"ready_by", fields["ready_by"], "need_h", fields["need_h"], "expected_f_at_ready", fields["expected_f_at_ready"])
	default:
		t.event("heat_started", fields)
		t.logger.Info("pool below target in a swimming window: heating", "pool_temp_c", fields["pool_temp_c"], "program", t.cfg.heatProgram)
	}
	t.powerLocked(t.now())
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
		t.endRunLocked()
		t.logger.Info("pump stopped", "reason", fields["reason"], "pool_temp_c", fields["pool_temp_c"], "ptt_f", fields["ptt_f"], "program", fields["program"])
	}
	t.powerLocked(t.now())
	t.mu.Unlock()
	t.saveRun()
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
		t.samplerEndedAt = tsOr(m, t.now())
	}
}

func (t *Thermostat) samplerBusy(now time.Time) bool {
	return !t.samplerSince.IsZero() && now.Sub(t.samplerSince) < t.cfg.samplerBusyMax
}

// onTick publishes state and saves today's run time.
func (t *Thermostat) onTick() {
	t.mu.Lock()
	t.rollDay(t.now())
	t.evaluateLocked()
	st := t.stateLocked()
	day, ft := t.day, t.filterTime
	t.mu.Unlock()
	t.publish(t.dataSubject, st)
	t.saveFilter(day, ft)
	t.saveRun() // a run that ended on a pump reading
	t.saveRate()
}

func (t *Thermostat) stateLocked() map[string]any {
	now := t.now()
	st := map[string]any{
		"ts":                  now.UTC().Format(time.RFC3339),
		"ptt_f":               t.pttF,
		"ptt_c":               round2(fToC(t.pttF)),
		"pump_running":        t.pumpRunning,
		"filter_s":            math.Round(t.filterTime.Seconds()),
		"min_filter_s":        t.cfg.minFilter.Seconds(),
		"filter_met":          t.filterTime >= t.cfg.minFilter,
		"in_swim_window":      false,
		"in_no_swim_window":   false,
		"heating_run":         t.ownRun && t.runKind != kindFilter,
		"filtering":           t.ownRun && t.runKind == kindFilter,
		"start_at_or_below_f": t.pttF - t.cfg.restartMarginF,
		"swim_windows":        windowStrings(t.swimLocked(now)),
		"swim_override":       t.swimDay != "" && t.swimDay == t.dayOf(now),
	}
	switch t.windowLocked(now) {
	case "swim":
		st["in_swim_window"] = true
	case "no_swim":
		st["in_no_swim_window"] = true
	}
	if len(t.cfg.filter) > 0 {
		st["filter_windows"] = windowStrings(t.cfg.filter)
	}
	if t.poolC != nil {
		st["pool_temp_c"] = *t.poolC
		st["pool_temp_age_s"] = math.Round(now.Sub(t.poolAt).Seconds())
		st["at_target"] = t.reached
	}
	t.preheatStateLocked(now, st)
	t.hpttStateLocked(st)
	t.enabledStateLocked(st)
	t.powerStateLocked(now, st)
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
		Windows any      `json:"windows"`
		Set     *bool    `json:"set"`
		C       *float64 `json:"c"`
		Enabled *bool    `json:"enabled"`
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
			} else if err := t.pttUnderHPTT(*cmd.F); err != nil {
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
		case "set_swim_windows":
			reply = t.setSwimWindows(cmd.Windows)
		case "set_swim_today", "clear_swim_today":
			reply = t.setSwimToday(cmd.Command == "set_swim_today", cmd.Windows)
		case "preheat_today":
			reply = t.setPreheatToday(cmd.Set)
		case "set_hptt":
			reply = t.setHPTTCommand(cmd.C)
		case "set_enabled":
			reply = t.setEnabled(cmd.Enabled)
		default:
			reply = map[string]any{"status": "error", "error": fmt.Sprintf(
				"unknown command %q (have: get_state, set_ptt, set_swim_today, clear_swim_today, preheat_today, set_hptt, set_enabled, set_swim_windows)", cmd.Command)}
		}
	}
	// A change is published at once (not on the next minute's tick), before the
	// reply, so whoever sent it sees the new state as soon as it is answered.
	if cmd.Command != "get_state" && reply["status"] == "ok" {
		t.mu.Lock()
		st := t.stateLocked()
		t.mu.Unlock()
		t.publish(t.dataSubject, st)
	}
	if m.Reply != "" {
		b, _ := json.Marshal(reply)
		_ = m.Respond(b)
	}
}

// setSwimWindows replaces every day's swimming windows (until restart).
func (t *Thermostat) setSwimWindows(raw any) map[string]any {
	if raw == nil {
		return map[string]any{"status": "error", "error": `set_swim_windows needs "windows": ["HH:MM-HH:MM", ...]`}
	}
	ws, err := parseWindows(raw)
	if err != nil {
		return map[string]any{"status": "error", "error": "windows: " + err.Error()}
	}
	for m := 0; m < 24*60; m++ {
		if inAny(ws, m) && inAny(t.cfg.noSwim, m) {
			return map[string]any{"status": "error", "error": fmt.Sprintf("windows overlap no_swim_windows at %02d:%02d", m/60, m%60)}
		}
	}
	if len(ws) > 0 && t.cfg.heatProgram == "" {
		return map[string]any{"status": "error", "error": "heat_program is not configured, so there is nothing to heat with"}
	}
	if len(ws) == 0 && t.cfg.preheat {
		return map[string]any{"status": "error", "error": "preheat is on: it needs at least one swimming window"}
	}
	t.mu.Lock()
	from := windowStrings(t.swim)
	t.swim = ws
	to := windowStrings(ws)
	t.event("swim_windows_changed", map[string]any{"from": from, "to": to, "override": false, "every_day": true})
	t.evaluateLocked()
	t.mu.Unlock()
	t.logger.Info("swimming windows for every day", "from", from, "to", to)
	return map[string]any{"status": "ok", "swim_windows": to}
}

// setSwimToday sets (or, with set false, clears) today's swimming windows.
func (t *Thermostat) setSwimToday(set bool, raw any) map[string]any {
	var ws []window
	if set {
		if raw == nil {
			return map[string]any{"status": "error", "error": `set_swim_today needs "windows": ["HH:MM-HH:MM", ...] ([] for no swimming today)`}
		}
		var err error
		if ws, err = parseWindows(raw); err != nil {
			return map[string]any{"status": "error", "error": "windows: " + err.Error()}
		}
		if err := t.checkSwimToday(ws); err != nil {
			return map[string]any{"status": "error", "error": err.Error()}
		}
	}
	t.mu.Lock()
	now := t.now()
	day := t.dayOf(now)
	from := windowStrings(t.swimLocked(now))
	if set {
		t.swimDay, t.swimToday = day, ws
	} else {
		t.swimDay, t.swimToday = "", nil
	}
	to := windowStrings(t.swimLocked(now))
	t.event("swim_windows_changed", map[string]any{"date": day, "from": from, "to": to, "override": set})
	t.evaluateLocked()
	t.mu.Unlock()
	t.saveSwim(day, set, ws)
	t.logger.Info("swimming windows for today", "date", day, "from", from, "to", to, "override", set)
	return map[string]any{"status": "ok", "date": day, "swim_windows": to, "swim_override": set}
}

func (t *Thermostat) loadSwim(ctx context.Context) {
	if t.kv == nil {
		return
	}
	t.mu.Lock()
	day := t.dayOf(t.now())
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entry, err := t.kv.Get(ctx, "swim."+day)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	if err != nil {
		t.logger.Warn("read today's swimming windows", "error", err)
		return
	}
	var raw []any
	if err := json.Unmarshal(entry.Value(), &raw); err != nil {
		return
	}
	ws, err := parseWindows(raw)
	if err == nil {
		err = t.checkSwimToday(ws)
	}
	if err != nil {
		t.logger.Warn("ignoring saved swimming windows for today", "date", day, "error", err)
		return
	}
	t.mu.Lock()
	t.swimDay, t.swimToday = day, ws
	t.mu.Unlock()
}

// saveSwim stores (or deletes) a day's override so a restart keeps it.
func (t *Thermostat) saveSwim(day string, set bool, ws []window) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	if set {
		b, _ := json.Marshal(windowStrings(ws))
		_, err = t.kv.Put(ctx, "swim."+day, b)
	} else {
		err = t.kv.Delete(ctx, "swim."+day)
	}
	if err != nil {
		t.logger.Warn("save today's swimming windows", "error", err)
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

// loadRun restores a heating run the thermostat started before a restart. Only
// today's: an older one was ended by the no-swim window (or is someone else's
// problem now). The first pump reading says whether it is still going.
func (t *Thermostat) loadRun(ctx context.Context) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entry, err := t.kv.Get(ctx, runKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return
	}
	if err != nil {
		t.logger.Warn("read heating run", "error", err)
		return
	}
	raw := string(entry.Value())
	t.runSaveMu.Lock()
	t.savedRun = raw
	t.runSaveMu.Unlock()
	started, kind, readyBy, err := parseSavedRun(raw)
	if err != nil {
		t.logger.Warn("ignoring saved heating run", "value", raw, "error", err)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	today := t.dayOf(t.now())
	if t.dayOf(started) != today && !(kind == kindPreheat && t.dayOf(readyBy) == today) {
		return
	}
	t.ownRun, t.lastStart, t.runKind, t.readyBy = true, started, kind, readyBy
	t.logger.Info("resuming the heating run started before the restart", "started", started.Format(time.RFC3339),
		"kind", kind, "program", t.cfg.heatProgram)
}

// saveRun writes runKey when ownRun changed: the start time, or a delete. The
// snapshot is taken under runSaveMu so a later state never loses to an earlier one.
func (t *Thermostat) saveRun() {
	if t.kv == nil {
		return
	}
	t.runSaveMu.Lock()
	defer t.runSaveMu.Unlock()
	t.mu.Lock()
	val := ""
	if t.ownRun {
		v := savedRunValue{Started: t.lastStart.UTC().Format(time.RFC3339), Kind: t.runKind}
		if v.Kind == "" {
			v.Kind = kindHeat
		}
		if !t.readyBy.IsZero() {
			v.ReadyBy = t.readyBy.UTC().Format(time.RFC3339)
		}
		b, _ := json.Marshal(v)
		val = string(b)
	}
	t.mu.Unlock()
	if val == t.savedRun {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	if val == "" {
		err = t.kv.Delete(ctx, runKey)
	} else {
		_, err = t.kv.Put(ctx, runKey, []byte(val))
	}
	if err != nil {
		t.logger.Warn("save heating run", "error", err)
		return
	}
	t.savedRun = val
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
	t.saveRun()
	t.saveRate()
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
