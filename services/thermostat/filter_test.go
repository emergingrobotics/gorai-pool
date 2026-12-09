package thermostat

import (
	"testing"
	"time"
)

// filterConf: a filtration window around now (2h: the day's filtration).
// Near midnight that window would cross it, which filter_windows refuses.
func filterConf(t *testing.T, extra map[string]any) map[string]any {
	t.Helper()
	if h := time.Now().In(regina).Hour(); h == 23 || h == 0 {
		t.Skip("a window around now would cross midnight")
	}
	c := map[string]any{"min_filter_hours": nil, "filter_windows": []any{around(time.Now())}, "heat_program": "Afternoon20"}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func TestFilterWindowStartsFiltration(t *testing.T) {
	h := newHarness(t, filterConf(t, nil))
	h.at(0)
	h.pumpReading(-time.Minute, false, "")
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" || h.pump.programs[0] != "Afternoon20" {
		t.Fatalf("pump commands = %v %v, want start_program Afternoon20", got, h.pump.programs)
	}
	waitKinds(t, h.events, "filter_started")
	h.hpPowerReading(-30*time.Second, true)
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != false {
		t.Fatalf("set_power = %v, want the heat pump off while filtering", got)
	}
	st := h.state()
	if st["filtering"] != true || st["heating_run"] != false || st["min_filter_s"] != 7200.0 {
		t.Fatalf("state = %v", st)
	}
}

// The run stops once the day's filtration (the window's length) is met.
func TestFilterRunStopsWhenMet(t *testing.T) {
	lt := time.Now().In(regina)
	if lt.Hour() == 23 && lt.Minute() >= 57 {
		t.Skip("the window would cross midnight")
	}
	w := lt.Format("15:04") + "-" + lt.Add(2*time.Minute).Format("15:04") // 2 minutes of filtration
	h := newHarness(t, filterConf(t, map[string]any{"filter_windows": []any{w}}))
	h.at(0)
	h.pumpReading(-time.Minute, false, "")
	h.settle()
	h.pumpReading(0, true, "Afternoon20")
	h.settle()
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want only the start before 2m have run", got)
	}
	h.at(3 * time.Minute)
	h.pumpReading(3*time.Minute, true, "Afternoon20")
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	waitKinds(t, h.events, "filter_started", "filter_met", "pump_stopped")
}

// Run time from earlier in the day (heating, a schedule) counts: no filter run.
func TestFilterSkippedWhenAlreadyMet(t *testing.T) {
	h := newHarness(t, filterConf(t, nil))
	h.th.mu.Lock()
	h.th.filterTime = 2 * time.Hour
	h.th.mu.Unlock()
	h.at(0)
	h.pumpReading(-time.Minute, false, "")
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none: filtration already met", got)
	}
}

func TestNoFilterRunOutsideTheWindowOrDisabled(t *testing.T) {
	h := newHarness(t, filterConf(t, map[string]any{"filter_windows": []any{farFrom(time.Now())}}))
	h.pumpReading(-time.Minute, false, "")
	h.settle()
	h2 := newHarness(t, filterConf(t, map[string]any{"enabled": false}))
	h2.pumpReading(-time.Minute, false, "")
	h2.settle()
	for _, hh := range []*harness{h, h2} {
		if got := hh.pump.commands(); len(got) != 0 {
			t.Fatalf("pump commands = %v, want none", got)
		}
	}
}

// Heating comes first: a filter run becomes a heating run (no new pump
// command), and the heat pump comes on.
func TestHeatingTakesOverAFilterRun(t *testing.T) {
	h := newHarness(t, filterConf(t, map[string]any{"swim_windows": []any{around(time.Now())}}))
	h.at(0)
	h.hpPowerReading(-3*time.Minute, false)
	h.pumpReading(-2*time.Minute, false, "")
	h.settle() // no pool reading yet: filtering
	h.pumpReading(0, true, "Afternoon20")
	h.sample(10*time.Second, 30.0) // cold, in a swimming window
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want the one start", got)
	}
	if got := h.hp.setPowers(); len(got) != 1 || got[0] != true {
		t.Fatalf("set_power = %v, want on once heating", got)
	}
	got := map[string]bool{}
	for _, k := range kinds(h.events.Wait(t, 3)) {
		got[k] = true
	}
	if !got["filter_started"] || !got["heat_started"] {
		t.Fatalf("events = %v", got)
	}
	if st := h.state(); st["heating_run"] != true || st["filtering"] != false {
		t.Fatalf("state = %v", st)
	}
}

func TestFilterConfig(t *testing.T) {
	c, err := parseConfig(map[string]any{"ptt_f": 88.0, "heat_program": "P", "filter_windows": []any{"09:00-11:00", "15:00-15:30"}})
	if err != nil || c.minFilter != 150*time.Minute {
		t.Fatalf("config = %v, %v; want min filter 2h30m", c, err)
	}
	for _, bad := range []map[string]any{
		{"ptt_f": 88.0, "heat_program": "P", "filter_windows": "09:00-11:00", "min_filter_hours": 1.0},
		{"ptt_f": 88.0, "filter_windows": "09:00-11:00"},
		{"ptt_f": 88.0, "heat_program": "P", "filter_windows": "23:00-01:00"},
		{"ptt_f": 88.0, "heat_program": "P", "filter_windows": "9-11"},
	} {
		if _, err := parseConfig(bad); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}
