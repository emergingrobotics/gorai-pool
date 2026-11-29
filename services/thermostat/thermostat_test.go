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
	mu   sync.Mutex
	cmds []string
}

func (p *fakePump) DoCommand(_ context.Context, cmd map[string]any) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cmds = append(p.cmds, cmd["command"].(string))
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
		c[k] = v
	}
	p := &fakePump{}
	v, err := New(context.Background(), natstest.Deps{"nats": nc, "pool-pump": p}, c)
	if err != nil {
		t.Fatal(err)
	}
	th := v.(*Thermostat)
	h := &harness{t: t, nc: nc, pump: p, th: th, start: time.Now().UTC().Truncate(time.Second)}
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

func TestDryRun(t *testing.T) {
	h := newHarness(t, map[string]any{"dry_run": "true"})
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 33.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none in dry run", got)
	}
	waitKinds(t, h.events, "stop_dry_run")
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
