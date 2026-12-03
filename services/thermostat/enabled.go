package thermostat

// Robot on/off (web/VISION.md, "Robot on/off"). Disabled = hands-off: the
// thermostat keeps reading and publishing but starts and stops nothing (its own
// heating run is stopped first, once filtration allows) and leaves the heat
// pump's target alone. It also holds the heat pump OFF: its power before the
// robot was disabled is saved in KV, the heat pump is switched off (and off
// again if someone turns it on), and enabling restores that power.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	holdKey       = "hold_hp_was_on" // "1"/"0": heat pump power before the robot was disabled
	holdRetry     = 5 * time.Minute  // at least this between two set_power commands (the compressor's sake)
	holdResave    = 12 * time.Hour   // the bucket's TTL is 72h: re-put while disabled
	reasonDisable = "robot_disabled"
)

// holdLocked moves the heat pump's power toward what on/off wants: off while
// disabled (remembering what it was), back to what it was once enabled. It
// runs on heat pump readings and when on/off changes. Caller holds mu.
//
// A sample switches the heat pump off for a few minutes and back on: while one
// runs, and until a heat pump reading taken after it ended, the reported power
// says nothing about what the heat pump "was", so nothing is recorded or sent.
// Power commands are at least holdRetry apart, however often on/off flips.
func (t *Thermostat) holdLocked(now time.Time) {
	if t.heatPump == nil || t.hpPower == nil || t.hpPowerSetting || !t.hpOnline {
		return
	}
	if t.samplerBusy(now) || t.hpPowerAt.Before(t.samplerEndedAt) {
		return
	}
	on := *t.hpPower
	if t.enabled {
		if t.hpWasOn == nil {
			return
		}
		if on == *t.hpWasOn || !*t.hpWasOn {
			// Back as it was (or it was off: nothing to restore).
			t.hpWasOn = nil
			t.holdSave = true
			if on {
				t.event("heat_pump_restored", map[string]any{"power": on})
			}
			return
		}
		if now.Sub(t.hpPowerLastTry) < holdRetry {
			return
		}
		t.setPowerLocked(now, true)
		return
	}
	if t.hpWasOn == nil {
		v := on
		t.hpWasOn = &v
		t.holdSave = true
	}
	if on && now.Sub(t.hpPowerLastTry) >= holdRetry {
		t.setPowerLocked(now, false)
	}
}

func (t *Thermostat) setPowerLocked(now time.Time, on bool) {
	t.hpPowerSetting, t.hpPowerLastTry = true, now
	t.wg.Add(1)
	go t.setPower(on)
}

// setPower sends the heat pump set_power.
func (t *Thermostat) setPower(on bool) {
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
		t.event("heat_pump_power_failed", map[string]any{"on": on, "error": err.Error()})
		t.logger.Warn("set heat pump power failed", "on", on, "error", err)
		return
	}
	v := on
	t.hpPower, t.hpPowerAt = &v, t.now()
	// On/off may have flipped while the command was on its way: only what
	// still matches is recorded, and holdLocked takes it from here.
	switch {
	case on && t.enabled:
		t.hpWasOn = nil
		t.holdSave = true
		t.event("heat_pump_restored", map[string]any{"power": true})
		t.logger.Info("heat pump turned back on: robot enabled")
	case !on && !t.enabled:
		t.event("heat_pump_held_off", map[string]any{"was_on": t.hpWasOn != nil && *t.hpWasOn})
		t.logger.Info("heat pump turned off: robot disabled")
	}
	t.holdLocked(t.now())
}

// setEnabled turns the robot's control on or off (until restart; set enabled in
// the config to keep it).
func (t *Thermostat) setEnabled(set *bool) map[string]any {
	if set == nil {
		return map[string]any{"status": "error", "error": `set_enabled needs "enabled": true or false`}
	}
	t.mu.Lock()
	old := t.enabled
	t.enabled = *set
	now := t.now()
	if old != t.enabled {
		t.event("enabled_changed", map[string]any{"from": old, "to": t.enabled})
		t.logger.Info("robot control", "enabled", t.enabled)
	}
	t.holdLocked(now)
	t.evaluateLocked()
	t.mu.Unlock()
	t.saveHold()
	return map[string]any{"status": "ok", "enabled": *set}
}

// loadHold restores the heat pump power saved when the robot was disabled.
func (t *Thermostat) loadHold(ctx context.Context) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	e, err := t.kv.Get(ctx, holdKey)
	if err != nil {
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			t.logger.Warn("read heat pump hold", "error", err)
		}
		return
	}
	v := string(e.Value()) == "1"
	t.mu.Lock()
	t.hpWasOn, t.holdSavedAt = &v, t.now()
	t.mu.Unlock()
}

// saveHold writes (or deletes) holdKey when it changed, and re-puts it while
// disabled so the bucket's TTL never drops it.
func (t *Thermostat) saveHold() {
	if t.kv == nil {
		return
	}
	t.holdSaveMu.Lock()
	defer t.holdSaveMu.Unlock()
	t.mu.Lock()
	now := t.now()
	due := t.holdSave || (t.hpWasOn != nil && now.Sub(t.holdSavedAt) >= holdResave)
	val := ""
	if t.hpWasOn != nil {
		val = "0"
		if *t.hpWasOn {
			val = "1"
		}
	}
	t.holdSave = false
	t.mu.Unlock()
	if !due {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	if val == "" {
		err = t.kv.Delete(ctx, holdKey)
	} else {
		_, err = t.kv.Put(ctx, holdKey, []byte(val))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.holdSave = true
		t.logger.Warn("save heat pump hold", "error", err)
		return
	}
	t.holdSavedAt = now
}

// enabledStateLocked adds on/off to the published state.
func (t *Thermostat) enabledStateLocked(st map[string]any) {
	st["enabled"] = t.enabled
	if t.hpPower != nil {
		st["heat_pump_power"] = *t.hpPower
	}
	st["heat_pump_held_off"] = !t.enabled && t.hpPower != nil && !*t.hpPower
}
