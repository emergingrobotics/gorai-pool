package thermostat

// Robot on/off (web/VISION.md, "Robot on/off"). Disabled = hands-off: the
// thermostat keeps reading and publishing but starts and stops nothing (its own
// heating run is stopped first, once filtration allows) and leaves the heat
// pump's target alone. The heat pump is kept off while disabled, as at any
// other time the thermostat is not heating (heatpower.go).

import (
	"context"
	"errors"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	// oldHoldKey held the heat pump's power from before the robot was disabled,
	// to restore it on enable. The power now follows heating alone.
	oldHoldKey    = "hold_hp_was_on"
	reasonDisable = "robot_disabled"
)

// setEnabled turns the robot's control on or off (until restart; set enabled in
// the config to keep it).
func (t *Thermostat) setEnabled(set *bool) map[string]any {
	if set == nil {
		return map[string]any{"status": "error", "error": `set_enabled needs "enabled": true or false`}
	}
	t.mu.Lock()
	old := t.enabled
	t.enabled = *set
	if old != t.enabled {
		t.event("enabled_changed", map[string]any{"from": old, "to": t.enabled})
		t.logger.Info("robot control", "enabled", t.enabled)
	}
	t.evaluateLocked()
	t.mu.Unlock()
	return map[string]any{"status": "ok", "enabled": *set}
}

// dropHold deletes the key an earlier version saved while disabled.
func (t *Thermostat) dropHold(ctx context.Context) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := t.kv.Delete(ctx, oldHoldKey); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.logger.Debug("delete old heat pump hold", "error", err)
	}
}

// enabledStateLocked adds on/off to the published state.
func (t *Thermostat) enabledStateLocked(st map[string]any) {
	st["enabled"] = t.enabled
	st["heat_pump_held_off"] = !t.enabled && t.hpPower != nil && !*t.hpPower
}
