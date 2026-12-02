package thermostat

import (
	"testing"
	"time"
)

// hpReading is a heat pump reading with the pump off: only its target matters.
func (h *harness) hpReading(at time.Duration, targetC float64, extra map[string]any) {
	m := map[string]any{"water_flowing": false, "water_temp_status": "no_flow", "target_temp_c": targetC}
	for k, v := range extra {
		m[k] = v
	}
	h.send("gorai.pool.heat-pump.data", at, m)
	h.settle()
}

func (p *fakePump) setTemps() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.temps...)
}

func TestHPTTSetWhenTheTargetDiffers(t *testing.T) {
	h := newHarness(t, map[string]any{"hptt_c": 40.0})
	h.at(0)
	h.hpReading(-time.Minute, 34.4, nil)
	if got := h.hp.setTemps(); len(got) != 1 || got[0] != 40.0 {
		t.Fatalf("set_temperature = %v, want [40]", got)
	}
	waitKinds(t, h.events, "hptt_set")
	if ev := h.events.Wait(t, 1)[0]; ev["from_c"] != 34.4 || ev["to_c"] != 40.0 {
		t.Fatalf("hptt_set = %v", ev)
	}

	// The cloud still reports the old target for a while: no retry before hpttRetry.
	h.at(5 * time.Minute)
	h.hpReading(4*time.Minute, 34.4, nil)
	if got := h.hp.setTemps(); len(got) != 1 {
		t.Fatalf("set_temperature = %v, want no retry within %v", got, hpttRetry)
	}
	// Someone changed it back in the app: set again once hpttRetry has passed.
	h.at(11 * time.Minute)
	h.hpReading(10*time.Minute, 34.4, nil)
	if got := h.hp.setTemps(); len(got) != 2 {
		t.Fatalf("set_temperature = %v, want a retry after %v", got, hpttRetry)
	}
	// At the target: nothing to do.
	h.at(30 * time.Minute)
	h.hpReading(29*time.Minute, 40.0, nil)
	if got := h.hp.setTemps(); len(got) != 2 {
		t.Fatalf("set_temperature = %v, want nothing at the target", got)
	}
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none", got)
	}
	st := h.req(`{"command":"get_state"}`)["state"].(map[string]any)
	if st["hptt_c"] != 40.0 || st["heat_pump_target_c"] != 40.0 {
		t.Fatalf("state = %v", st)
	}
}

func TestHPTTLeftAloneByDefault(t *testing.T) {
	h := newHarness(t, nil)
	h.at(0)
	h.hpReading(-time.Minute, 34.4, nil)
	if got := h.hp.commands(); len(got) != 0 {
		t.Fatalf("heat pump commands = %v, want none without hptt_c", got)
	}
	if st := h.req(`{"command":"get_state"}`)["state"].(map[string]any); st["hptt_c"] != nil || st["heat_pump_target_c"] != 34.4 {
		t.Fatalf("state = %v", st)
	}
}

func TestHPTTNotSetWhenOfflineOrStale(t *testing.T) {
	h := newHarness(t, map[string]any{"hptt_c": 40.0})
	h.at(0)
	h.hpReading(-time.Minute, 34.4, map[string]any{"online": false})
	h.hpReading(-20*time.Minute, 34.4, nil) // older than max_reading_age
	h.hpReading(-time.Minute, 34.4, map[string]any{"target_temp_c": nil})
	if got := h.hp.commands(); len(got) != 0 {
		t.Fatalf("heat pump commands = %v, want none", got)
	}
}

func TestSetHPTTCommand(t *testing.T) {
	h := newHarness(t, nil)
	h.at(0)
	for _, bad := range []string{`{"command":"set_hptt"}`, `{"command":"set_hptt","c":30}`, `{"command":"set_hptt","c":45}`} {
		if r := h.req(bad); r["status"] != "error" {
			t.Errorf("%s = %v, want error", bad, r)
		}
	}
	if r := h.req(`{"command":"set_hptt","c":38}`); r["status"] != "ok" {
		t.Fatalf("set_hptt = %v", r)
	}
	h.hpReading(-time.Minute, 34.4, nil)
	if got := h.hp.setTemps(); len(got) != 1 || got[0] != 38.0 {
		t.Fatalf("set_temperature = %v, want [38]", got)
	}
	// PTT must stay below HPTT.
	if r := h.req(`{"command":"set_ptt","f":101}`); r["status"] != "error" {
		t.Fatalf("set_ptt above HPTT = %v, want error", r)
	}
	// 0 leaves the target alone again.
	if r := h.req(`{"command":"set_hptt","c":0}`); r["status"] != "ok" {
		t.Fatalf("set_hptt 0 = %v", r)
	}
	h.at(30 * time.Minute)
	h.hpReading(29*time.Minute, 34.4, nil)
	if got := h.hp.setTemps(); len(got) != 1 {
		t.Fatalf("set_temperature = %v, want none after set_hptt 0", got)
	}
}

func TestHPTTConfig(t *testing.T) {
	for _, bad := range []map[string]any{
		{"ptt_f": 88.0, "hptt_c": 31.0}, // below PTT (31.1 °C)
		{"ptt_f": 88.0, "hptt_c": 41.0},
		{"ptt_f": 88.0, "hptt_c": "hot"},
	} {
		if _, err := parseConfig(bad); err == nil {
			t.Errorf("parseConfig(%v) = nil error", bad)
		}
	}
	for conf, want := range map[float64]float64{40: 40, 0: 0} {
		c, err := parseConfig(map[string]any{"ptt_f": 88.0, "hptt_c": conf})
		if err != nil || c.hpttC != want {
			t.Errorf("hptt_c %v: %v, %v", conf, c, err)
		}
	}
}
