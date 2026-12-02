package thermostat

import (
	"context"
	"math"
	"testing"
	"time"
)

var regina, _ = time.LoadLocation("America/Regina")

// winAt is a window from now+from to now+to, local "HH:MM-HH:MM".
func winAt(now time.Time, from, to time.Duration) string {
	return now.Add(from).In(regina).Format("15:04") + "-" + now.Add(to).In(regina).Format("15:04")
}

// windowStart is the time winAt(now, from, _) starts (minute precision).
func windowStart(now time.Time, from time.Duration) time.Time {
	return now.Add(from).In(regina).Truncate(time.Minute)
}

func preheatConf(swim string, extra map[string]any) map[string]any {
	c := map[string]any{"swim_windows": []any{swim}, "heat_program": "Afternoon20", "preheat": true, "preheat_max": "6h"}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

// at moves the thermostat's clock to h.start+d.
func (h *harness) at(d time.Duration) {
	h.th.mu.Lock()
	t := h.start.Add(d)
	h.th.now = func() time.Time { return t }
	h.th.mu.Unlock()
}

func (h *harness) tick(at time.Duration) {
	h.send("gorai.pool.clock.data", at, map[string]any{"minute": 0.0})
	h.settle()
}

// fToCRound rounds down, as a reading just under the threshold would be.
func fToCRound(f float64) float64 { return math.Floor(fToC(f)*1000) / 1000 }

func TestPreheatStartsAtComputedTime(t *testing.T) {
	// 87°F, 1°F below PTT: 1 / 0.45 x 1.2 = 2.67h before a window 4h away,
	// so at +1h20m (truncated to the minute).
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, 4*time.Hour, 5*time.Hour), nil))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, fToCRound(87))
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none 4h before the window", got)
	}
	st := h.req(`{"command":"get_state"}`)["state"].(map[string]any)
	ready := windowStart(h.start, 4*time.Hour)
	if st["preheat_ready_by_s"] != float64(ready.Unix()) || st["preheat_short"] != false {
		t.Fatalf("state = %v, want ready_by %v", st, ready)
	}
	startAt := time.Unix(int64(st["preheat_start_at_s"].(float64)), 0)
	if d := ready.Sub(startAt); d < 2*time.Hour+39*time.Minute || d > 2*time.Hour+41*time.Minute {
		t.Fatalf("preheat starts %v before the window, want ~2h40m", d)
	}

	// A minute before the start time: still nothing.
	before := startAt.Sub(h.start) - time.Minute
	h.at(before)
	h.pumpReading(before, false, "")
	h.sample(before, fToCRound(87))
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none before the start time", got)
	}
	// At the start time it starts heat_program for that window.
	h.at(before + time.Minute)
	h.tick(before + time.Minute)
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" || h.pump.programs[0] != "Afternoon20" {
		t.Fatalf("pump commands = %v %v, want start_program Afternoon20", got, h.pump.programs)
	}
	ev := h.events.Wait(t, 1)[0]
	if ev["kind"] != "preheat_started" || ev["ready_by"] != ready.UTC().Format(time.RFC3339) {
		t.Fatalf("event = %v", ev)
	}
}

func TestPreheatShortStartsAtCap(t *testing.T) {
	// 82°F needs 16h; preheat_max 2h: start 2h before, expect ~82.9°F.
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, 3*time.Hour, 4*time.Hour), map[string]any{"preheat_max": "2h"}))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, fToCRound(82))
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none yet", got)
	}
	h.at(time.Hour + time.Minute)
	h.pumpReading(time.Hour, false, "")
	h.sample(time.Hour, fToCRound(82))
	h.settle()
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want a start at the cap", got)
	}
	waitKinds(t, h.events, "preheat_started", "preheat_short")
	ev := h.events.Wait(t, 2)[1]
	if f := ev["expected_f_at_ready"].(float64); f < 82.8 || f > 83 {
		t.Fatalf("preheat_short = %v, want ~82.9°F expected", ev)
	}
}

// The pre-heat runs through a no-swim window and the gap before its window;
// once its window is over it ends like any swim-window run.
func TestPreheatRunsUntilItsWindowEnds(t *testing.T) {
	h := newHarness(t, nil)
	conf := preheatConf(winAt(h.start, time.Hour+5*time.Minute, 2*time.Hour),
		map[string]any{"no_swim_windows": winAt(h.start, -time.Hour, time.Hour)})
	h.restart(conf)
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0) // 86°F: 2.67h needed, window 1h away: start now
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want start_program", got)
	}
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.tick(0)
	h.at(30 * time.Minute) // no-swim window
	h.pumpReading(30*time.Minute, true, "Afternoon20")
	h.tick(30 * time.Minute)
	h.at(time.Hour + 2*time.Minute) // between the windows
	h.pumpReading(time.Hour+2*time.Minute, true, "Afternoon20")
	h.tick(time.Hour + 2*time.Minute)
	h.at(90 * time.Minute) // its swimming window
	h.pumpReading(90*time.Minute, true, "Afternoon20")
	h.tick(90 * time.Minute)
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want the pre-heat left running", got)
	}
	h.at(2*time.Hour + 5*time.Minute) // its window is over
	h.pumpReading(2*time.Hour+5*time.Minute, true, "Afternoon20")
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	waitKinds(t, h.events, "preheat_started", "swim_window_ended", "pump_stopped")
}

func TestPreheatDoesNotProtectOtherRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, 2*time.Hour, 3*time.Hour),
		map[string]any{"no_swim_windows": winAt(h.start, -time.Hour, time.Hour)}))
	h.at(0)
	h.pumpReading(-time.Minute, true, "Afternoon20") // a schedule's run, not ours
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "stop" {
		t.Fatalf("pump commands = %v, want [stop] in the no-swim window", got)
	}
}

func TestPreheatStopsAtPTT(t *testing.T) {
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, time.Hour, 2*time.Hour), nil))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.pumpReading(20*time.Second, true, "Afternoon20")
	h.heatReading(25*time.Second, 31.5) // 88.7°F, 55s of flow
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop at PTT", got)
	}
	waitKinds(t, h.events, "preheat_started", "ptt_reached", "pump_stopped")
	if h.ownRun() {
		t.Fatal("run still ours after the stop")
	}
}

func TestPreheatSurvivesRestart(t *testing.T) {
	h := newHarness(t, nil)
	conf := preheatConf(winAt(h.start, time.Hour, 2*time.Hour),
		map[string]any{"no_swim_windows": winAt(h.start, -time.Hour, 30*time.Minute)})
	h.restart(conf)
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.restart(conf)
	h.at(0)
	h.th.mu.Lock()
	kind, ready := h.th.runKind, h.th.readyBy
	h.th.mu.Unlock()
	if !h.ownRun() || kind != kindPreheat || !ready.Equal(windowStart(h.start, time.Hour)) {
		t.Fatalf("restored run: own %v kind %q ready_by %v", h.ownRun(), kind, ready)
	}
	h.pumpReading(0, true, "Afternoon20")
	h.tick(0)
	if got := h.pump.commands(); len(got) != 1 {
		t.Fatalf("pump commands = %v, want the restored pre-heat left running", got)
	}
}

func TestPreheatCancelledWhenTodaysWindowIsRemoved(t *testing.T) {
	h := newHarness(t, nil)
	if h.start.Add(time.Hour).In(regina).Day() != h.start.In(regina).Day() {
		t.Skip("window would be tomorrow; an override only changes today")
	}
	h.restart(preheatConf(winAt(h.start, time.Hour, time.Hour+30*time.Minute), nil))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	h.pumpReading(-30*time.Second, true, "Afternoon20")
	h.settle()
	if r := h.req(`{"command":"set_swim_today","windows":[]}`); r["status"] != "ok" {
		t.Fatalf("set_swim_today = %v", r)
	}
	h.settle()
	if got := h.pump.commands(); len(got) != 2 || got[1] != "stop" {
		t.Fatalf("pump commands = %v, want start then stop", got)
	}
	waitKinds(t, h.events, "preheat_started", "swim_windows_changed", "preheat_cancelled", "pump_stopped")
}

func TestPreheatTodaySkip(t *testing.T) {
	h := newHarness(t, nil)
	if h.start.Add(time.Hour).In(regina).Day() != h.start.In(regina).Day() {
		t.Skip("window would be tomorrow; preheat_today only skips today")
	}
	h.restart(preheatConf(winAt(h.start, time.Hour, time.Hour+30*time.Minute), nil))
	h.at(0)
	if r := h.req(`{"command":"preheat_today"}`); r["status"] != "error" {
		t.Fatalf("preheat_today without set = %v", r)
	}
	if r := h.req(`{"command":"preheat_today","set":false}`); r["status"] != "ok" {
		t.Fatalf("preheat_today = %v", r)
	}
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none when skipped", got)
	}
	h.restart(preheatConf(winAt(h.start, time.Hour, time.Hour+30*time.Minute), nil)) // the skip is saved
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 30.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none after restart", got)
	}
	if r := h.req(`{"command":"preheat_today","set":true}`); r["status"] != "ok" {
		t.Fatalf("preheat_today = %v", r)
	}
	h.settle()
	if got := h.pump.commands(); len(got) != 1 || got[0] != "start_program" {
		t.Fatalf("pump commands = %v, want start after re-allowing", got)
	}
}

func TestPreheatOffLeavesThePumpAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, time.Hour, 2*time.Hour), map[string]any{"preheat": false}))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 27.0)
	h.settle()
	if got := h.pump.commands(); len(got) != 0 {
		t.Fatalf("pump commands = %v, want none with preheat off", got)
	}
}

func TestHeatRateLearning(t *testing.T) {
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, time.Hour, 2*time.Hour), nil))
	run := func(d time.Duration, riseC float64) {
		h.th.mu.Lock()
		h.th.ownRun, h.th.runKind = true, kindHeat
		h.th.runFirstC, h.th.runFirstAt = 29, h.start
		h.th.runLastC, h.th.runLastAt = 29+riseC, h.start.Add(d)
		h.th.endRunLocked()
		h.th.mu.Unlock()
	}
	rate := func() float64 {
		h.th.mu.Lock()
		defer h.th.mu.Unlock()
		return h.th.rateLocked()
	}
	run(2*time.Hour, 2)   // too short
	run(5*time.Hour, 0.5) // too small a rise
	if r := rate(); r != 0.45 {
		t.Fatalf("rate = %v, want the configured 0.45 after ignored runs", r)
	}
	run(4*time.Hour, 1.5) // 0.675 °F/h -> 0.7*0.45 + 0.3*0.675 = 0.5175
	if r := rate(); math.Abs(r-0.5175) > 1e-9 {
		t.Fatalf("rate = %v, want 0.5175", r)
	}
	if h.ownRun() {
		t.Fatal("run not ended")
	}
	h.th.saveRate()
	h.restart(preheatConf(winAt(h.start, time.Hour, 2*time.Hour), nil))
	if r := rate(); r != 0.52 {
		t.Fatalf("rate after restart = %v, want 0.52 (saved)", r)
	}
	for i := 0; i < 20; i++ {
		run(3*time.Hour, 20) // absurd: clamped
	}
	if r := rate(); r != rateMax {
		t.Fatalf("rate = %v, want clamped to %v", r, rateMax)
	}
}

func TestOldHeatRunFormatLoads(t *testing.T) {
	h := newHarness(t, swimConf())
	if _, err := h.th.kv.Put(context.Background(), runKey, []byte(time.Now().UTC().Format(time.RFC3339))); err != nil {
		t.Fatal(err)
	}
	h.restart(swimConf())
	h.th.mu.Lock()
	kind := h.th.runKind
	h.th.mu.Unlock()
	if !h.ownRun() || kind != kindHeat {
		t.Fatalf("old-format run: own %v kind %q, want a heat run", h.ownRun(), kind)
	}
}

func TestPreheatConfig(t *testing.T) {
	for name, conf := range map[string]map[string]any{
		"no windows":   {"preheat": true, "heat_program": "A"},
		"bad bool":     {"preheat": "sometimes", "swim_windows": "14:00-18:00", "heat_program": "A"},
		"zero rate":    {"heat_rate_f_per_h": 0.0},
		"fast rate":    {"heat_rate_f_per_h": 5.0},
		"small margin": {"preheat_margin": 0.5},
		"long max":     {"preheat_max": "13h"},
	} {
		conf["ptt_f"] = 88.0
		if _, err := parseConfig(conf); err == nil {
			t.Errorf("%s: parseConfig(%v) = nil error", name, conf)
		}
	}
	c, err := parseConfig(map[string]any{"ptt_f": 88.0, "swim_windows": "14:00-18:00", "heat_program": "A", "preheat": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.preheat || c.heatRateF != 0.45 || c.preheatMargin != 1.2 || c.preheatMax != 6*time.Hour {
		t.Fatalf("preheat defaults = %v %v %v %v", c.preheat, c.heatRateF, c.preheatMargin, c.preheatMax)
	}
}

func TestNextWindowStart(t *testing.T) {
	c, err := parseConfig(map[string]any{"ptt_f": 88.0, "swim_windows": []any{"14:00-18:00", "09:00-10:00"},
		"heat_program": "A", "timezone": "America/Regina"})
	if err != nil {
		t.Fatal(err)
	}
	th := &Thermostat{cfg: c, swim: c.swim}
	for _, tc := range []struct{ now, want string }{
		{"2026-12-02T06:00:00-06:00", "2026-12-02T09:00:00-06:00"},
		{"2026-12-02T09:30:00-06:00", "2026-12-02T14:00:00-06:00"},
		{"2026-12-02T14:00:00-06:00", "2026-12-03T09:00:00-06:00"},
		{"2026-12-02T19:00:00-06:00", "2026-12-03T09:00:00-06:00"},
	} {
		now, _ := time.Parse(time.RFC3339, tc.now)
		want, _ := time.Parse(time.RFC3339, tc.want)
		if got, ok := th.nextWindowStartLocked(now); !ok || !got.Equal(want) {
			t.Errorf("next window after %s = %v, want %s", tc.now, got, tc.want)
		}
	}
}

// The rate is learned from the trusted pool readings of a real run.
func TestHeatRateLearnedFromARun(t *testing.T) {
	h := newHarness(t, nil)
	h.restart(preheatConf(winAt(h.start, -time.Hour, 6*time.Hour), nil))
	h.at(0)
	h.pumpReading(-2*time.Minute, false, "")
	h.sample(-time.Minute, 29.0)
	h.settle()
	h.pumpReading(10*time.Second, true, "Afternoon20")
	h.settle()
	h.at(2 * time.Minute)
	h.heatReading(2*time.Minute, 29.0)
	h.settle()
	h.at(2*time.Hour + 2*time.Minute)
	h.heatReading(2*time.Hour+2*time.Minute, 29.5)
	h.settle()
	h.at(4*time.Hour + 2*time.Minute)
	h.heatReading(4*time.Hour+2*time.Minute, 30.5) // 1.5 °C in 4h: 0.675 °F/h
	h.settle()
	h.pumpReading(4*time.Hour+3*time.Minute, false, "")
	h.settle()
	h.th.mu.Lock()
	r := h.th.learnedRate
	h.th.mu.Unlock()
	if math.Abs(r-0.5175) > 1e-9 {
		t.Fatalf("learned rate = %v, want 0.5175", r)
	}
	// Still cold in the window: it heats again.
	waitKinds(t, h.events, "heat_started", "heat_rate_learned", "heat_started")
}
