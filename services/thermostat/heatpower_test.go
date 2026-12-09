package thermostat

import (
	"testing"
	"time"
)

// powerEvent waits for the first heat_pump_on/heat_pump_off event of that kind.
func powerEvent(t *testing.T, h *harness, kind string, n int) map[string]any {
	t.Helper()
	for _, ev := range h.events.Wait(t, n) {
		if ev["kind"] == kind {
			return ev
		}
	}
	t.Fatalf("no %s in %v", kind, kinds(h.events.Wait(t, n)))
	return nil
}

// A schedule filtering outside any swimming window: the heat pump goes off.
func TestHeatPumpOffWhenNotHeating(t *testing.T) {
	h := newHarness(t, nil)
	h.at(0)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 30.0) // cold, but nobody is heating
	h.hpPowerReading(-time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want [false]", got)
	}
	if ev := powerEvent(t, h, "heat_pump_off", 1); ev["reason"] != "not_heating" {
		t.Fatalf("heat_pump_off = %v", ev)
	}
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want the schedule left alone", got)
	}
	if st := h.state(); st["heat_pump_wanted"] != false || st["heat_pump_why"] != "not_heating" {
		t.Fatalf("state = %v", st)
	}
}

// The thermostat's own run turns the heat pump on; reaching PTT turns it off.
func TestHeatPumpOnOnlyWhileHeating(t *testing.T) {
	h := newHarness(t, swimConf())
	h.at(0)
	h.hpPowerReading(-3*time.Minute, false)
	h.pumpReading(-2*time.Minute, false, "")
	h.settle()
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want none: off and not heating", got)
	}
	h.sample(-time.Minute, 30.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want start_program", got)
	}
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != true {
		t.Fatalf("set_power = %v, want [true] once the run started", got)
	}
	h.pumpReading(0, true, "Afternoon20")
	h.settle()
	h.at(6 * time.Minute)
	h.heatReading(time.Minute, 31.5) // at PTT
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	if got := h.hp.setPowers(); len(got) != 2 || got[1] != false {
		t.Fatalf("set_power = %v, want off at PTT", got)
	}
}

// "No swimming today" takes away the window: a schedule running in it no
// longer heats.
func TestNoSwimmingTodayTurnsHeatPumpOff(t *testing.T) {
	h := newHarness(t, swimConf())
	h.at(0)
	h.sample(-6*time.Minute, 30.0)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.hpPowerReading(-time.Minute, false)
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != true {
		t.Fatalf("set_power = %v, want on: a cold pool in a swimming window", got)
	}
	if ev := powerEvent(t, h, "heat_pump_on", 1); ev["reason"] != "swim_window" {
		t.Fatalf("heat_pump_on = %v", ev)
	}
	if r := h.req(`{"command":"set_swim_today","windows":[]}`); r["status"] != "ok" {
		t.Fatalf("set_swim_today = %v", r)
	}
	h.at(6 * time.Minute)
	h.hpPowerReading(6*time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 2 || got[1] != false {
		t.Fatalf("set_power = %v, want off with no swimming today", got)
	}
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want the schedule left alone (filtration)", got)
	}
}

// A run held on for filtration past PTT does not heat on.
func TestHeatPumpOffWhileFiltrationHoldsTheRun(t *testing.T) {
	h := newHarness(t, map[string]any{"swim_windows": []any{around(time.Now())}, "heat_program": "Afternoon20", "min_filter_hours": 1.0})
	h.at(0)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.heatReading(-4*time.Minute, 31.5)
	h.hpPowerReading(-time.Minute, true)
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want the stop deferred", got)
	}
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want off at PTT", got)
	}
	if st := h.state(); st["heat_pump_why"] != "ptt_reached" {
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
		t.Fatalf("set_power = %v, want none: on while heating", got)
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
	for _, k := range []string{"heat_started", "enabled_changed", "heat_pump_off", "robot_disabled", "pump_stopped"} {
		if !got[k] {
			t.Fatalf("events = %v, missing %s", got, k)
		}
	}
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want [false]", got)
	}

	// Someone turns it on in the app: off again, but not more often than powerRetry.
	h.hpPowerReading(time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 1 {
		t.Fatalf("set_power = %v, want no retry within %v", got, powerRetry)
	}
	h.at(6 * time.Minute)
	h.hpPowerReading(6*time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 2 || got[1] != false {
		t.Fatalf("set_power = %v, want off again", got)
	}
	h.hpPowerReading(6*time.Minute+30*time.Second, false)
	if st := h.state(); st["heat_pump_held_off"] != true || st["enabled"] != false || st["heat_pump_why"] != reasonDisable {
		t.Fatalf("state = %v", st)
	}

	// Enabled: the pump still runs in the swimming window with the pool cold,
	// so the heat pump goes back on, once powerRetry has passed.
	h.req(`{"command":"set_enabled","enabled":true}`)
	h.settle()
	if got := h.hp.setPowers(); len(got) != 2 {
		t.Fatalf("set_power = %v, want no command within %v of the last", got, powerRetry)
	}
	h.at(12 * time.Minute)
	h.hpPowerReading(12*time.Minute, false)
	if got := h.hp.setPowers(); len(got) != 3 || got[2] != true {
		t.Fatalf("set_power = %v, want back on", got)
	}
}

func TestPowerWaitsForSample(t *testing.T) {
	h := newHarness(t, nil)
	h.at(0)
	h.send("gorai.pool.sampler.event", -40*time.Second, map[string]any{"kind": "sample_started"})
	h.settle()
	h.hpPowerReading(-30*time.Second, true)
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want nothing during a sample", got)
	}
	h.send("gorai.pool.sampler.event", -10*time.Second, map[string]any{"kind": "sample_done"})
	h.at(time.Minute)
	h.hpPowerReading(-20*time.Second, true) // taken before the sample ended: says nothing
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want nothing on a reading from before the sample ended", got)
	}
	h.hpPowerReading(30*time.Second, true)
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want off after the sample", got)
	}
}

// coldScheduleInWindow: a schedule runs in a swimming window with the pool
// cold, so the heat pump is wanted on while the robot is enabled.
func coldScheduleInWindow(t *testing.T) *harness {
	h := newHarness(t, swimConf())
	h.at(0)
	h.sample(-6*time.Minute, 30.0)
	h.pumpReading(-5*time.Minute, true, "Afternoon20")
	h.hpPowerReading(-time.Minute, true)
	if got := h.hp.setPowers(); len(got) != 0 {
		t.Fatalf("set_power = %v, want none: already on", got)
	}
	return h
}

// Flipping on/off quickly never sends power commands closer than powerRetry.
func TestToggleDoesNotCycleTheHeatPump(t *testing.T) {
	h := coldScheduleInWindow(t)
	for i := 0; i < 3; i++ {
		h.req(`{"command":"set_enabled","enabled":false}`)
		h.req(`{"command":"set_enabled","enabled":true}`)
	}
	h.req(`{"command":"set_enabled","enabled":false}`)
	h.settle()
	h.hpPowerReading(-30*time.Second, true)
	if got := h.hp.setPowers(); len(got) != 1 {
		t.Fatalf("set_power = %v, want one command in %v", got, powerRetry)
	}
}

// The power command lands after on/off flipped back: the power is corrected
// once allowed.
func TestPowerCommandFinishingAfterAFlip(t *testing.T) {
	h := coldScheduleInWindow(t)
	h.hp.gate = make(chan struct{})
	h.req(`{"command":"set_enabled","enabled":false}`) // set_power(false) now waits on the gate
	h.req(`{"command":"set_enabled","enabled":true}`)
	close(h.hp.gate)
	h.settle()
	h.at(6 * time.Minute)
	h.hpPowerReading(6*time.Minute, false)
	if got := h.hp.setPowers(); len(got) != 2 || got[0] != false || got[1] != true {
		t.Fatalf("set_power = %v, want off, then back on once allowed", got)
	}
}
