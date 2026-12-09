package thermostat

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/emergingrobotics/gorai-pool/internal/natstest"
)

// fakePump records the commands it receives.
type fakePump struct {
	mu       sync.Mutex
	cmds     []string
	programs []any         // "program" of each start_program
	temps    []any         // "temp_c" of each set_temperature
	powers   []any         // "on" of each set_power
	gate     chan struct{} // non-nil: DoCommand waits for it to close
}

func (p *fakePump) DoCommand(_ context.Context, cmd map[string]any) (map[string]any, error) {
	p.mu.Lock()
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cmds = append(p.cmds, cmd["command"].(string))
	if cmd["command"] == "start_program" {
		p.programs = append(p.programs, cmd["program"])
	}
	if cmd["command"] == "set_temperature" {
		p.temps = append(p.temps, cmd["temp_c"])
	}
	if cmd["command"] == "set_power" {
		p.powers = append(p.powers, cmd["on"])
	}
	return map[string]any{"status": "ok", "confirmed": true}, nil
}

func (p *fakePump) commands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.cmds...)
}

type harness struct {
	t      *testing.T
	nc     *nats.Conn
	pump   *fakePump
	hp     *fakePump // the heat pump
	th     *Thermostat
	events *natstest.Collector
	data   *natstest.Collector
	start  time.Time // "now" when the test begins; readings are stamped relative to it
}

func newHarness(t *testing.T, conf map[string]any) *harness {
	t.Helper()
	nc := natstest.StartJS(t)
	c := map[string]any{"robot_id": "pool", "ptt_f": 88.0, "min_filter_hours": 0.0, "timezone": "America/Regina"}
	for k, v := range conf {
		if v == nil {
			delete(c, k) // drop a default
			continue
		}
		c[k] = v
	}
	p, hp := &fakePump{}, &fakePump{}
	v, err := New(context.Background(), natstest.Deps{"nats": nc, "pool-pump": p, "heat-pump": hp}, c)
	if err != nil {
		t.Fatal(err)
	}
	th := v.(*Thermostat)
	h := &harness{t: t, nc: nc, pump: p, hp: hp, th: th, start: time.Now().UTC().Truncate(time.Second)}
	h.events = natstest.Collect(t, nc, "gorai.pool.thermostat.event")
	h.data = natstest.Collect(t, nc, "gorai.pool.thermostat.data")
	if err := th.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = th.Close(context.Background()) })
	return h
}

func (h *harness) send(subject string, at time.Duration, v map[string]any) {
	h.t.Helper()
	v["ts"] = h.start.Add(at).Format(time.RFC3339)
	b, _ := json.Marshal(v)
	if err := h.nc.Publish(subject, b); err != nil {
		h.t.Fatal(err)
	}
	if err := h.nc.Flush(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) pumpReading(at time.Duration, running bool, program string) {
	m := map[string]any{"running": running, "flow_gpm": 0.0}
	if running {
		m["flow_gpm"] = 30.0
		m["active_program_name"] = program
	}
	h.send("gorai.pool.pool-pump.data", at, m)
}

func (h *harness) heatReading(at time.Duration, poolC float64) {
	h.send("gorai.pool.heat-pump.data", at, map[string]any{
		"water_flowing": true, "water_temp_status": "valid", "pool_temp_c": poolC,
	})
}

// settle waits for NATS handlers (and a stop goroutine) to run.
func (h *harness) settle() {
	h.t.Helper()
	if err := h.nc.Flush(); err != nil {
		h.t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	h.th.wg.Wait()
}

func kinds(msgs []map[string]any) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, m["kind"].(string))
	}
	return out
}

func waitKinds(t *testing.T, c *natstest.Collector, want ...string) {
	t.Helper()
	got := kinds(c.Wait(t, len(want)))
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

func TestStopsPumpAtTarget(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 31.5) // 88.7°F >= 88°F
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "stop" {
		t.Fatalf("pump commands = %v, want [stop]", got)
	}
	waitKinds(t, h.events, "ptt_reached", "pump_stopped")
	ev := h.events.Wait(t, 2)[1]
	if ev["program"] != "Afternoon20" || ev["pool_temp_c"] != 31.5 {
		t.Fatalf("pump_stopped = %v", ev)
	}
}

func TestBelowTargetDoesNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 31.0) // 87.8°F < 88°F
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none", got)
	}
}

func TestIgnoresWaterThatSatInThePipe(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-60*time.Second, true, "Afternoon20")
	h.heatReading(-50*time.Second, 33.0) // only 10s of flow: pipe water
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none (reading before min_flow_time)", got)
	}
	h.heatReading(-20*time.Second, 33.0) // 40s of flow
	h.settle()
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want [stop]", got)
	}
}

func TestIgnoresStaleAndNoFlowReadings(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-30*time.Minute, true, "Afternoon20")
	h.heatReading(-15*time.Minute, 33.0) // older than max_reading_age
	h.send("gorai.pool.heat-pump.data", -time.Minute, map[string]any{
		"water_flowing": false, "water_temp_status": "no_flow", "pool_temp_c": 33.0,
	})
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none", got)
	}
}

func TestPumpOffDoesNothing(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.pumpReading(-4*time.Minute, false, "")
	h.heatReading(-3*time.Minute, 33.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none", got)
	}
}

func TestDefersUntilFiltrationMet(t *testing.T) {
	h := newHarness(t, map[string]any{"min_filter_hours": 1.0})
	h.pumpReading(-40*time.Minute, true, "Afternoon20")
	// 30 minutes of run time, in 2-minute pump readings.
	for at := -38 * time.Minute; at <= -10*time.Minute; at += 2 * time.Minute {
		h.pumpReading(at, true, "Afternoon20")
	}
	h.heatReading(-9*time.Minute, 32.0)
	h.heatReading(-8*time.Minute, 32.0) // deferred once per run, not per reading
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none before filtration is met", got)
	}
	waitKinds(t, h.events, "stop_deferred")
	if ev := h.events.Wait(t, 1)[0]; ev["reason"] != "filtration" || ev["filter_s"] != 1800.0 {
		t.Fatalf("stop_deferred = %v", ev)
	}
}

func TestFiltrationCountsGapsAtMostMaxRunGap(t *testing.T) {
	h := newHarness(t, map[string]any{"min_filter_hours": 1.0})
	h.pumpReading(-3*time.Hour, true, "Afternoon20")
	h.pumpReading(-1*time.Hour, true, "Afternoon20") // a 2h gap counts as 3m
	h.settle()
	h.th.mu.Lock()
	got := h.th.filterTime
	h.th.mu.Unlock()
	if got != 3*time.Minute {
		t.Fatalf("filterTime = %v, want 3m", got)
	}
}

func TestLeavesSamplerAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.send("gorai.pool.sampler.event", 0, map[string]any{"kind": "sample_started"})
	h.pumpReading(-5*time.Minute, true, "Gorai")
	h.heatReading(-4*time.Minute, 33.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none during a sample", got)
	}
	// Even after the sample's events, its own program is never stopped.
	h.send("gorai.pool.sampler.event", 0, map[string]any{"kind": "sample_done"})
	h.heatReading(-3*time.Minute, 33.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none for the sampler's program", got)
	}
}

func TestCooldownBetweenStops(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 33.0)
	h.heatReading(-3*time.Minute, 33.0) // pump still reported running
	h.settle()
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want one stop", got)
	}
}

func TestSetPTTAndState(t *testing.T) {
	h := newHarness(t, nil)
	req := func(cmd string) map[string]any {
		msg, err := h.nc.Request("gorai.pool.thermostat.command", []byte(cmd), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		_ = json.Unmarshal(msg.Data, &v)
		return v
	}
	if r := req(`{"command":"set_ptt","f":200}`); r["status"] != "error" {
		t.Fatalf("set_ptt 200 = %v, want error", r)
	}
	if r := req(`{"command":"set_ptt","f":90}`); r["status"] != "ok" {
		t.Fatalf("set_ptt 90 = %v", r)
	}
	waitKinds(t, h.events, "ptt_changed")

	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 31.5) // 88.7°F: below the new 90°F target
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none below 90°F", got)
	}
	st := req(`{"command":"get_state"}`)["state"].(map[string]any)
	if st["ptt_f"] != 90.0 || st["pool_temp_c"] != 31.5 || st["at_target"] != false || st["pump_running"] != true {
		t.Fatalf("state = %v", st)
	}

	h.send("gorai.pool.clock.data", 0, map[string]any{"minute": 0.0})
	if d := h.data.Wait(t, 1)[0]; d["ptt_f"] != 90.0 {
		t.Fatalf("data = %v", d)
	}
}

func TestFiltrationSurvivesRestart(t *testing.T) {
	h := newHarness(t, map[string]any{"min_filter_hours": 1.0})
	h.pumpReading(-10*time.Minute, true, "Afternoon20")
	h.pumpReading(-8*time.Minute, true, "Afternoon20")
	h.settle()
	_ = h.th.Close(context.Background()) // saves today's run time

	v, err := New(context.Background(), natstest.Deps{"nats": h.nc, "pool-pump": h.pump},
		map[string]any{"robot_id": "pool", "ptt_f": 88.0, "min_filter_hours": 1.0, "timezone": "America/Regina"})
	if err != nil {
		t.Fatal(err)
	}
	th := v.(*Thermostat)
	if err := th.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer th.Close(context.Background())
	th.mu.Lock()
	got := th.filterTime
	th.mu.Unlock()
	if got != 2*time.Minute {
		t.Fatalf("filterTime after restart = %v, want 2m", got)
	}
}

func TestConfig(t *testing.T) {
	for _, bad := range []map[string]any{
		{},
		{"ptt_f": 120.0},
		{"ptt_f": "hot"},
		{"ptt_f": 88.0, "min_filter_hours": 30.0},
		{"ptt_f": 88.0, "timezone": "Mars/Base"},
		{"ptt_f": 88.0, "stop_cooldown": "1s"},
	} {
		if _, err := parseConfig(bad); err == nil {
			t.Errorf("parseConfig(%v) = nil error", bad)
		}
	}
	c, err := parseConfig(map[string]any{"robot_id": "pool", "ptt_f": "88", "min_filter_hours": "6"})
	if err != nil {
		t.Fatal(err)
	}
	if c.pttF != 88 || c.minFilter != 6*time.Hour || c.pumpSubject != "gorai.pool.pool-pump.data" {
		t.Fatalf("config = %+v", c)
	}
}

// around is a window from 1h before to 1h after now, in the test's time zone.
func around(now time.Time) string {
	loc, _ := time.LoadLocation("America/Regina")
	return now.Add(-time.Hour).In(loc).Format("15:04") + "-" + now.Add(time.Hour).In(loc).Format("15:04")
}

// sample publishes a sampler result.
func (h *harness) sample(at time.Duration, poolC float64) {
	h.send("gorai.pool.sampler.data", at, map[string]any{"ok": true, "water_flowing": true, "pool_temp_c": poolC})
}

func swimConf() map[string]any {
	return map[string]any{"swim_windows": []any{around(time.Now())}, "heat_program": "Afternoon20"}
}

func TestSwimWindowStartsHeatingWhenCold(t *testing.T) {
	h := newHarness(t, swimConf())
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.5) // 86.9°F: at or below 88 - 1
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" || h.pump.programs[0] != "Afternoon20" {
		t.Fatalf("pump commands = %v %v, want start_program Afternoon20", got, h.pump.programs)
	}
	waitKinds(t, h.events, "heat_started")
	// A second reading inside start_cooldown does not start it again.
	h.pumpReading(-30*time.Second, false, "")
	h.settle()
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want one start", got)
	}
	// It heats, then stops at PTT.
	h.pumpReading(-25*time.Second, true, "Afternoon20")
	h.pumpReading(10*time.Second, true, "Afternoon20")
	h.heatReading(15*time.Second, 31.5)
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
}

func TestSwimWindowLeavesPoolWithinMargin(t *testing.T) {
	h := newHarness(t, swimConf())
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 31.0) // 87.8°F: below PTT but above 87°F
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none within restart_margin_f", got)
	}
}

func TestNoStartOutsideSwimWindowOrWithOldSample(t *testing.T) {
	h := newHarness(t, map[string]any{"no_swim_windows": around(time.Now())})
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 28.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none in a no-swim window", got)
	}

	h2 := newHarness(t, swimConf())
	h2.pumpReading(-2*time.Minute, false, "")
	h2.sample(-2*time.Hour, 28.0) // older than max_sample_age
	h2.settle()
	if got := h2.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none from a stale sample", got)
	}
}

func TestNoSwimWindowStopsAnyProgram(t *testing.T) {
	h := newHarness(t, map[string]any{"no_swim_windows": around(time.Now())})
	h.pumpReading(-2*time.Minute, true, "Afternoon20") // cold or not: no temperature at all
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "stop" {
		t.Fatalf("pump commands = %v, want [stop]", got)
	}
	waitKinds(t, h.events, "no_swim_window", "pump_stopped")
}

func TestNoSwimWindowWaitsForFiltration(t *testing.T) {
	h := newHarness(t, map[string]any{"no_swim_windows": around(time.Now()), "min_filter_hours": 1.0})
	h.pumpReading(-2*time.Minute, true, "Afternoon20")
	h.pumpReading(-time.Minute, true, "Afternoon20")
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none before filtration is met", got)
	}
	waitKinds(t, h.events, "stop_deferred")
	if ev := h.events.Wait(t, 1)[0]; ev["deferred"] != "no_swim_window" {
		t.Fatalf("stop_deferred = %v", ev)
	}
}

func TestNoSwimWindowLeavesSamplerAlone(t *testing.T) {
	h := newHarness(t, map[string]any{"no_swim_windows": around(time.Now())})
	h.pumpReading(-2*time.Minute, true, "Gorai")
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none for the sampler's program", got)
	}
}

func TestHeatingRunEndsWithSwimWindow(t *testing.T) {
	h := newHarness(t, swimConf())
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.settle()
	// Two hours later the swimming window is over and the pool is still cold.
	h.th.mu.Lock()
	later := time.Now().Add(2 * time.Hour)
	h.th.now = func() time.Time { return later }
	h.th.mu.Unlock()
	h.send("gorai.pool.clock.data", 0, map[string]any{"minute": 0.0})
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	waitKinds(t, h.events, "heat_started", "swim_window_ended", "pump_stopped")
}

func TestScheduleRunOutsideWindowsIsLeftAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.pumpReading(-2*time.Minute, true, "Afternoon20")
	h.heatReading(-time.Minute, 30.0) // cold, no windows: nothing to do
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none", got)
	}
}

func TestWindowConfig(t *testing.T) {
	for name, conf := range map[string]map[string]any{
		"overlap":         {"swim_windows": "12:00-19:00", "no_swim_windows": "18:00-09:00", "heat_program": "A"},
		"no heat program": {"swim_windows": "12:00-19:00"},
		"sampler program": {"swim_windows": "12:00-19:00", "heat_program": "Gorai"},
		"bad format":      {"swim_windows": "noon to seven", "heat_program": "A"},
		"empty window":    {"no_swim_windows": "09:00-09:00"},
		"bad margin":      {"restart_margin_f": 20.0},
	} {
		conf["ptt_f"] = 88.0
		if _, err := parseConfig(conf); err == nil {
			t.Errorf("%s: parseConfig(%v) = nil error", name, conf)
		}
	}
	c, err := parseConfig(map[string]any{"ptt_f": 88.0, "swim_windows": []any{"12:00-19:00"},
		"no_swim_windows": []any{"21:00-09:00"}, "heat_program": "Afternoon20"})
	if err != nil {
		t.Fatal(err)
	}
	for minute, want := range map[int][2]bool{
		12 * 60: {true, false}, 18*60 + 59: {true, false}, 19 * 60: {false, false},
		21 * 60: {false, true}, 0: {false, true}, 8*60 + 59: {false, true}, 9 * 60: {false, false},
	} {
		if got := [2]bool{inAny(c.swim, minute), inAny(c.noSwim, minute)}; got != want {
			t.Errorf("minute %d: swim/no_swim = %v, want %v", minute, got, want)
		}
	}
	if c.restartMarginF != 1 {
		t.Errorf("restart_margin_f default = %v, want 1", c.restartMarginF)
	}
}

func (h *harness) req(cmd string) map[string]any {
	h.t.Helper()
	msg, err := h.nc.Request("gorai.pool.thermostat.command", []byte(cmd), 2*time.Second)
	if err != nil {
		h.t.Fatal(err)
	}
	var v map[string]any
	_ = json.Unmarshal(msg.Data, &v)
	return v
}

// farFrom is a same-day window that does not contain now (local time).
func farFrom(now time.Time) string {
	loc, _ := time.LoadLocation("America/Regina")
	if now.In(loc).Hour() < 12 {
		return "22:00-23:00"
	}
	return "01:00-02:00"
}

func TestSwimTodayOverride(t *testing.T) {
	h := newHarness(t, swimConf())
	for _, bad := range []string{
		`{"command":"set_swim_today"}`,
		`{"command":"set_swim_today","windows":["noon"]}`,
		`{"command":"set_swim_today","windows":["23:00-01:00"]}`, // crosses midnight
	} {
		if r := h.req(bad); r["status"] != "error" {
			t.Errorf("%s = %v, want error", bad, r)
		}
	}
	// Move today's window away from now: a cold pool is no longer heated.
	if r := h.req(`{"command":"set_swim_today","windows":["` + farFrom(time.Now()) + `"]}`); r["status"] != "ok" || r["swim_override"] != true {
		t.Fatalf("set_swim_today = %v", r)
	}
	waitKinds(t, h.events, "swim_windows_changed")
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 28.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none outside today's window", got)
	}
	st := h.req(`{"command":"get_state"}`)["state"].(map[string]any)
	if st["swim_override"] != true || st["in_swim_window"] != false {
		t.Fatalf("state = %v", st)
	}

	// Tomorrow the configured windows apply again.
	h.th.mu.Lock()
	if got := h.th.swimLocked(time.Now().Add(24 * time.Hour)); len(got) != 1 || got[0] != h.th.cfg.swim[0] {
		t.Errorf("tomorrow's windows = %v, want %v", got, h.th.cfg.swim)
	}
	h.th.mu.Unlock()

	// clear_swim_today puts today back to swim_windows: now it heats.
	if r := h.req(`{"command":"clear_swim_today"}`); r["status"] != "ok" || r["swim_override"] != false {
		t.Fatalf("clear_swim_today = %v", r)
	}
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want start_program after clearing", got)
	}
}

func TestSwimTodayRejectsNoSwimOverlap(t *testing.T) {
	h := newHarness(t, map[string]any{"swim_windows": "12:00-17:00", "no_swim_windows": "21:00-09:00", "heat_program": "A"})
	if r := h.req(`{"command":"set_swim_today","windows":["08:00-10:00"]}`); r["status"] != "error" {
		t.Fatalf("overlapping override = %v, want error", r)
	}
	if r := h.req(`{"command":"set_swim_today","windows":[]}`); r["status"] != "ok" {
		t.Fatalf("no swimming today = %v", r)
	}
}

func TestSwimTodaySurvivesRestart(t *testing.T) {
	conf := swimConf()
	h := newHarness(t, conf)
	if r := h.req(`{"command":"set_swim_today","windows":["12:00-14:00"]}`); r["status"] != "ok" {
		t.Fatalf("set_swim_today = %v", r)
	}
	_ = h.th.Close(context.Background())

	c := map[string]any{"robot_id": "pool", "ptt_f": 88.0, "min_filter_hours": 0.0, "timezone": "America/Regina"}
	for k, v := range conf {
		if v == nil {
			delete(c, k) // drop a default
			continue
		}
		c[k] = v
	}
	v, err := New(context.Background(), natstest.Deps{"nats": h.nc, "pool-pump": h.pump, "heat-pump": h.hp}, c)
	if err != nil {
		t.Fatal(err)
	}
	th := v.(*Thermostat)
	if err := th.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer th.Close(context.Background())
	th.mu.Lock()
	got := windowStrings(th.swimLocked(time.Now()))
	th.mu.Unlock()
	if len(got) != 1 || got[0] != "12:00-14:00" {
		t.Fatalf("today's windows after restart = %v, want [12:00-14:00]", got)
	}
}

// restart closes the harness's thermostat and starts a new one on the same bus
// and KV, as a deploy or crash would.
func (h *harness) restart(conf map[string]any) {
	h.t.Helper()
	h.settle()
	_ = h.th.Close(context.Background())
	c := map[string]any{"robot_id": "pool", "ptt_f": 88.0, "min_filter_hours": 0.0, "timezone": "America/Regina"}
	for k, v := range conf {
		if v == nil {
			delete(c, k) // drop a default
			continue
		}
		c[k] = v
	}
	v, err := New(context.Background(), natstest.Deps{"nats": h.nc, "pool-pump": h.pump, "heat-pump": h.hp}, c)
	if err != nil {
		h.t.Fatal(err)
	}
	h.th = v.(*Thermostat)
	if err := h.th.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	th := h.th
	h.t.Cleanup(func() { _ = th.Close(context.Background()) })
}

func (h *harness) ownRun() bool {
	h.th.mu.Lock()
	defer h.th.mu.Unlock()
	return h.th.ownRun
}

// A restart in the middle of a heating run must not leave the pump heating
// after the swimming window (it did: the run was only remembered in memory).
func TestHeatingRunSurvivesRestart(t *testing.T) {
	h := newHarness(t, swimConf())
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.restart(swimConf())
	if !h.ownRun() {
		t.Fatal("heating run not restored after restart")
	}
	h.pumpReading(0, true, "Afternoon20")
	h.settle()
	h.th.mu.Lock()
	later := time.Now().Add(2 * time.Hour)
	h.th.now = func() time.Time { return later }
	h.th.mu.Unlock()
	h.send("gorai.pool.clock.data", 0, map[string]any{"minute": 0.0})
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	waitKinds(t, h.events, "heat_started", "swim_window_ended", "pump_stopped")
	// The run is over: a further restart has nothing to resume.
	h.restart(swimConf())
	if h.ownRun() {
		t.Fatal("ended heating run restored after restart")
	}
}

func TestHeatingRunEndsWhenAnotherProgramTakesOver(t *testing.T) {
	h := newHarness(t, swimConf())
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.settle()
	if !h.ownRun() {
		t.Fatal("no heating run after start")
	}
	h.pumpReading(-10*time.Second, true, "Quick Clean")
	h.settle()
	if h.ownRun() {
		t.Fatal("another program's run still counted as the thermostat's")
	}
	h.send("gorai.pool.clock.data", 0, map[string]any{"minute": 0.0}) // saves the end
	h.settle()
	h.restart(swimConf())
	if h.ownRun() {
		t.Fatal("replaced heating run restored after restart")
	}
}

func TestYesterdaysHeatingRunIsNotRestored(t *testing.T) {
	h := newHarness(t, swimConf())
	if _, err := h.th.kv.Put(context.Background(), runKey,
		[]byte(time.Now().Add(-26*time.Hour).UTC().Format(time.RFC3339))); err != nil {
		t.Fatal(err)
	}
	h.restart(swimConf())
	if h.ownRun() {
		t.Fatal("yesterday's heating run restored")
	}
}

func TestSetSwimWindowsCommand(t *testing.T) {
	// The no-swim window is half a day from now, so the window around now below
	// never overlaps it, whatever the time of day the test runs.
	far := time.Now().Add(12 * time.Hour)
	noSwim := far.Format("15:04") + "-" + far.Add(2*time.Hour).Format("15:04")
	h := newHarness(t, map[string]any{"heat_program": "Afternoon20", "no_swim_windows": noSwim})
	for _, bad := range []string{`{"command":"set_swim_windows"}`, `{"command":"set_swim_windows","windows":["` + noSwim + `"]}`, `{"command":"set_swim_windows","windows":["x"]}`} {
		if r := h.req(bad); r["status"] != "error" {
			t.Errorf("%s = %v, want error", bad, r)
		}
	}
	// A window around now: the cold pool starts heating at once.
	if r := h.req(`{"command":"set_swim_windows","windows":["` + around(time.Now()) + `"]}`); r["status"] != "ok" {
		t.Fatalf("set_swim_windows = %v", r)
	}
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want start_program", got)
	}
	if st := h.state(); len(st["swim_windows"].([]any)) != 1 {
		t.Fatalf("state swim_windows = %v", st["swim_windows"])
	}
}
