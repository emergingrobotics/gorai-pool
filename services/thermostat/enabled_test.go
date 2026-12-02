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

func TestDisableStopsOwnRunAndHoldsHeatPumpOff(t *testing.T) {
	h := newHarness(t, swimConf())
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.hpPowerReading(-20*time.Second, true)
	h.settle()
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want none while enabled", got)
	}

	if r := h.req(`{"command":"set_enabled","enabled":false}`); r["status"] != "ok" {
		t.Fatalf("set_enabled = %v", r)
	}
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	// The stop and the heat pump switch-off run in parallel: any order.
	got := map[string]bool{}
	for _, k := range kinds(h.events.Wait(t, 5)) {
		got[k] = true
	}
	for _, k := range []string{"heat_started", "enabled_changed", "heat_pump_held_off", "robot_disabled", "pump_stopped"} {
		if !got[k] {
			t.Fatalf("events = %v, missing %s", got, k)
		}
	}
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want [false]", got)
	}

	// Someone turns it on in the app: off again, but not more often than holdRetry.
	h.hpPowerReading(time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 1 {
		t.Fatalf("set_power = %v, want no retry within %v", got, holdRetry)
	}
	h.at(6 * time.Minute)
	h.hpPowerReading(6*time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 2 || got[1] != false {
		t.Fatalf("set_power = %v, want off again", got)
	}
	h.hpPowerReading(6*time.Minute+30*time.Second, false)
	if st := h.state(); st["heat_pump_held_off"] != true || st["enabled"] != false {
		t.Fatalf("state = %v", st)
	}

	// Enabled: the heat pump goes back on (it was on before), and stays alone after.
	h.req(`{"command":"set_enabled","enabled":true}`)
	h.settle()
	if got := h.hp.setPowers(); len(got) != 3 || got[2] != true {
		t.Fatalf("set_power = %v, want back on", got)
	}
	h.at(20 * time.Minute)
	h.hpPowerReading(20*time.Minute, false) // someone turns it off: the robot leaves it now
	if got := h.hp.setPowers(); len(got) != 3 {
		t.Fatalf("set_power = %v, want nothing more once restored", got)
	}
}

func TestHeatPumpThatWasOffStaysOff(t *testing.T) {
	h := newHarness(t, map[string]any{"enabled": false})
	h.at(0)
	h.hpPowerReading(-time.Minute, false)
	h.req(`{"command":"set_enabled","enabled":true}`)
	h.settle()
	h.hpPowerReading(-30*time.Second, false)
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want none: it was off before", got)
	}
}

func TestHoldSurvivesRestart(t *testing.T) {
	h := newHarness(t, map[string]any{"enabled": false})
	h.at(0)
	h.hpPowerReading(-time.Minute, true) // was on: switched off and remembered
	h.hpPowerReading(-50*time.Second, false)
	h.restart(map[string]any{"enabled": true})
	h.at(0)
	h.hpPowerReading(-30*time.Second, false)
	if got := h.hp.setPowers(); len(got) != 2 || got[0] != false || got[1] != true {
		t.Fatalf("set_power = %v, want off, then on after the restart", got)
	}
}

func TestRestoreWaitsForSample(t *testing.T) {
	h := newHarness(t, map[string]any{"enabled": false})
	h.at(0)
	h.hpPowerReading(-time.Minute, true)
	h.hpPowerReading(-50*time.Second, false)
	h.send("gorai.pool.sampler.event", -40*time.Second, map[string]any{"kind": "sample_started"})
	h.settle()
	h.req(`{"command":"set_enabled","enabled":true}`)
	h.settle()
	if got := h.hp.setPowers(); len(got) != 1 {
		t.Fatalf("set_power = %v, want no restore during a sample", got)
	}
	h.send("gorai.pool.sampler.event", -10*time.Second, map[string]any{"kind": "sample_done"})
	h.hpPowerReading(-5*time.Second, false)
	if got := h.hp.setPowers(); len(got) != 2 || got[1] != true {
		t.Fatalf("set_power = %v, want restore after the sample", got)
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
