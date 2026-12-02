package thermostat

// The heat pump's own target (HPTT). With hptt_c set, the thermostat keeps the
// heat pump's target there: whenever a heat pump reading shows another target
// (at start-up, or after someone changes it in the app), it sends the heat pump
// set_temperature, at most once per hpttRetry. The heat pump's power is never
// touched. A high HPTT keeps the compressor at full speed while the pump runs;
// PTT, not HPTT, decides when heating stops.

import (
	"context"
	"fmt"
	"math"
	"time"
)

const (
	hpttRetry = 10 * time.Minute // between set_temperature attempts while the target differs
	hpttTol   = 0.05             // °C: the heat pump reports 0.1 °C steps
	hpttMinC  = 10.0
	hpttMaxC  = 40.0 // the heat pump's own maximum heat target (R11)
)

// validHPTT checks a heat pump target against PTT: it must be above it, or
// the heat pump would stop heating before the pool reaches PTT.
func validHPTT(c, pttF float64) error {
	if math.IsNaN(c) || c < hpttMinC || c > hpttMaxC {
		return fmt.Errorf("hptt_c must be between %g and %g °C", hpttMinC, hpttMaxC)
	}
	if c <= fToC(pttF) {
		return fmt.Errorf("hptt_c %.1f °C must be above PTT (%.1f °F = %.1f °C)", c, pttF, fToC(pttF))
	}
	return nil
}

// checkHPTTLocked compares a heat pump reading's target with HPTT and sets it
// when they differ. Caller holds mu.
func (t *Thermostat) checkHPTTLocked(m map[string]any, now time.Time) {
	if t.heatPump == nil {
		return
	}
	got, ok := m["target_temp_c"].(float64)
	if !ok {
		return
	}
	t.hpTargetC = &got
	if online, ok := m["online"].(bool); t.hpttC <= 0 || !t.enabled || ok && !online {
		return
	}
	if math.Abs(got-t.hpttC) <= hpttTol || t.hpttSetting || now.Sub(t.hpttLastTry) < hpttRetry {
		return
	}
	t.hpttSetting, t.hpttLastTry = true, now
	t.wg.Add(1)
	go t.setHPTT(got, t.hpttC)
}

// setHPTT sends the heat pump its new target.
func (t *Thermostat) setHPTT(from, to float64) {
	defer t.wg.Done()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.runCtx), t.cfg.commandTimeout)
	defer cancel()
	reply, err := t.heatPump.DoCommand(ctx, map[string]any{"command": "set_temperature", "temp_c": to})
	if err == nil && reply["status"] == "error" {
		err = fmt.Errorf("%v", reply["error"])
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hpttSetting = false
	fields := map[string]any{"from_c": from, "to_c": to}
	if err != nil {
		fields["error"] = err.Error()
		t.event("hptt_set_failed", fields)
		t.logger.Warn("set heat pump target failed", "from_c", from, "to_c", to, "error", err)
		return
	}
	t.event("hptt_set", fields)
	t.logger.Info("heat pump target set", "from_c", from, "to_c", to)
}

// setHPTTCommand changes HPTT until restart (set hptt_c in the config to keep
// it); 0 stops managing the heat pump's target.
func (t *Thermostat) setHPTTCommand(c *float64) map[string]any {
	if t.heatPump == nil {
		return map[string]any{"status": "error", "error": fmt.Sprintf("heat pump component %q is not available", t.cfg.heatPumpName)}
	}
	if c == nil {
		return map[string]any{"status": "error", "error": `set_hptt needs "c" (°C; 0 = leave the heat pump's target alone)`}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if *c != 0 {
		if err := validHPTT(*c, t.pttF); err != nil {
			return map[string]any{"status": "error", "error": err.Error()}
		}
	}
	old := t.hpttC
	t.hpttC = *c
	t.hpttLastTry = time.Time{} // apply on the next heat pump reading
	t.event("hptt_changed", map[string]any{"from_c": old, "to_c": t.hpttC})
	t.logger.Info("HPTT changed", "from_c", old, "to_c", t.hpttC)
	return map[string]any{"status": "ok", "hptt_c": t.hpttC}
}

// hpttStateLocked adds HPTT to the published state.
func (t *Thermostat) hpttStateLocked(st map[string]any) {
	if t.hpttC > 0 {
		st["hptt_c"] = t.hpttC
	}
	if t.hpTargetC != nil {
		st["heat_pump_target_c"] = *t.hpTargetC
	}
}

// pttUnderHPTT rejects a PTT at or above the HPTT being kept.
func (t *Thermostat) pttUnderHPTT(f float64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hpttC > 0 && fToC(f) >= t.hpttC {
		return fmt.Errorf("ptt_f %.1f °F (%.1f °C) must be below hptt_c %.1f °C", f, fToC(f), t.hpttC)
	}
	return nil
}
