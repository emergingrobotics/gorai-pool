package thermostat

// Heat pump power. The heat pump heats whenever it is on and water flows, so
// left on it heats through every Pentair filtration run, at night and on a
// no-swimming day too. The thermostat therefore keeps it ON only while it is
// heating the pool and OFF at every other time:
//
//   - on: the robot is enabled, the pool is below PTT, and either the
//     thermostat's own heating run is on (a swimming window's, or a pre-heat
//     still wanted for its window), or some program (not the sampler's, and
//     possibly the thermostat's filtration run) runs the pump in a swimming
//     window;
//   - off: otherwise, which covers the robot switched off, no swimming today
//     (no swimming window, so nothing heats), the no-swim window, filtration
//     outside swimming windows (the thermostat's own filter_windows run
//     included), and a run the thermostat wants stopped but is still
//     filtering (stop_deferred).
//
// A sample switches the heat pump off for a few minutes and back on as it
// found it: while one runs, and until a heat pump reading taken after it
// ended, the thermostat sends nothing. Power commands are at least powerRetry
// apart, for the compressor's sake, however often the wish flips.

import (
	"context"
	"fmt"
	"time"
)

const powerRetry = 5 * time.Minute // at least this between two set_power commands

// heatWantedLocked says whether the heat pump should be on now, and why.
// Caller holds mu.
func (t *Thermostat) heatWantedLocked(now time.Time) (bool, string) {
	if !t.enabled {
		return false, reasonDisable
	}
	win := t.windowLocked(now)
	heating := t.ownRun && t.runKind != kindFilter
	inSwim := t.pumpRunning && t.pumpProgram != t.cfg.samplerProgramName && win == "swim"
	if !heating && !inSwim {
		return false, "not_heating"
	}
	if r := t.stopReasonLocked(now, win); r != "" {
		return false, r
	}
	if t.poolC != nil && t.reached {
		return false, "at_target"
	}
	switch {
	case t.preheatingLocked(now):
		return true, kindPreheat
	case heating:
		return true, "heating_run"
	}
	return true, "swim_window"
}

// powerLocked moves the heat pump's power toward heatWantedLocked. It runs on
// heat pump readings, on every evaluation and when a start or stop lands.
// Caller holds mu.
func (t *Thermostat) powerLocked(now time.Time) {
	if t.heatPump == nil || t.hpPower == nil || t.hpPowerSetting || !t.hpOnline {
		return
	}
	if t.samplerBusy(now) || t.hpPowerAt.Before(t.samplerEndedAt) {
		return
	}
	want, why := t.heatWantedLocked(now)
	if *t.hpPower == want || now.Sub(t.hpPowerLastTry) < powerRetry {
		return
	}
	t.hpPowerSetting, t.hpPowerLastTry = true, now
	t.wg.Add(1)
	go t.setPower(want, why)
}

// setPower sends the heat pump set_power.
func (t *Thermostat) setPower(on bool, why string) {
	defer t.wg.Done()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.runCtx), t.cfg.commandTimeout)
	defer cancel()
	reply, err := t.heatPump.DoCommand(ctx, map[string]any{"command": "set_power", "on": on})
	if err == nil && reply["status"] == "error" {
		err = fmt.Errorf("%v", reply["error"])
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hpPowerSetting = false
	if err != nil {
		t.event("heat_pump_power_failed", map[string]any{"on": on, "reason": why, "error": err.Error()})
		t.logger.Warn("set heat pump power failed", "on", on, "reason", why, "error", err)
		return
	}
	v := on
	t.hpPower, t.hpPowerAt = &v, t.now()
	kind := "heat_pump_off"
	if on {
		kind = "heat_pump_on"
	}
	t.event(kind, map[string]any{"reason": why})
	t.logger.Info("heat pump power", "on", on, "reason", why)
	// The wish may have changed while the command was on its way.
	t.powerLocked(t.now())
}

// powerStateLocked adds the heat pump's power to the published state.
func (t *Thermostat) powerStateLocked(now time.Time, st map[string]any) {
	if t.hpPower != nil {
		st["heat_pump_power"] = *t.hpPower
	}
	want, why := t.heatWantedLocked(now)
	st["heat_pump_wanted"] = want
	st["heat_pump_why"] = why
}
