package thermostat

import (
	"testing"
	"time"
)

func (p *fakePump) setPowers() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.powers...)
}

// hpPowerReading is a heat pump reading with the pump off: only its power matters.
func (h *harness) hpPowerReading(at time.Duration, on bool) {
	h.send("gorai.pool.heat-pump.data", at, map[string]any{"water_flowing": false, "water_temp_status": "no_flow", "power": on})
	h.settle()
}

func (h *harness) state() map[string]any {
	h.t.Helper()
	return h.req(`{"command":"get_state"}`)["state"].(map[string]any)
}

func TestDisabledCommandsNoPump(t *testing.T) {
	// A cold pool in a swimming window: no heating.
	h := newHarness(t, map[string]any{"swim_windows": []any{around(time.Now())}, "heat_program": "Afternoon20", "enabled": false})
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 28.0)
	h.settle()
	// Someone else's program in a no-swim window, over PTT: left alone.
	h2 := newHarness(t, map[string]any{"no_swim_windows": around(time.Now()), "enabled": "false"})
	h2.pumpReading(-5*time.Minute, true, "Afternoon20")
	h2.heatReading(-4*time.Minute, 32.0)
	h2.settle()
	for _, hh := range []*harness{h, h2} {
		if got := hh.pump.commands(); len(got) != 0 {
			t.Fatalf("pump commands = %v, want none while disabled", got)
		}
	}
	if st := h.state(); st["enabled"] != false || st["preheat_start_at_s"] != nil {
		t.Fatalf("state = %v", st)
	}
}

func TestEnabledConfig(t *testing.T) {
	for v, want := range map[any]bool{nil: true, true: true, false: false, "false": false, "true": true} {
		conf := map[string]any{"ptt_f": 88.0}
		if v != nil {
			conf["enabled"] = v
		}
		c, err := parseConfig(conf)
		if err != nil || c.enabled != want {
			t.Errorf("enabled %v: %v, %v", v, c, err)
		}
	}
	if _, err := parseConfig(map[string]any{"ptt_f": 88.0, "enabled": "maybe"}); err == nil {
		t.Error("enabled maybe: want error")
	}
}

func TestCommandPublishesStateAtOnce(t *testing.T) {
	h := newHarness(t, map[string]any{})
	n := h.data.Len()
	if r := h.req(`{"command":"get_state"}`); r["status"] != "ok" {
		t.Fatalf("get_state = %v", r)
	}
	if r := h.req(`{"command":"set_enabled","enabled":false}`); r["status"] != "ok" {
		t.Fatalf("set_enabled = %v", r)
	}
	// Published before the reply: already here, and only for the change.
	msgs := h.data.Wait(t, n+1)
	if len(msgs) != n+1 || msgs[n]["enabled"] != false {
		t.Fatalf("data after set_enabled = %v, want one state with enabled false", msgs[n:])
	}
	if r := h.req(`{"command":"set_enabled"}`); r["status"] != "error" {
		t.Fatalf("bad set_enabled = %v", r)
	}
	if got := h.data.Len(); got != n+1 {
		t.Fatalf("a failed command published state (%d messages, want %d)", got, n+1)
	}
}
