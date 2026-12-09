package thermostat

// Pre-heating (docs/preheat.md): with the pump off and no swimming window on,
// start heat_program early enough that the pool is at PTT when the next
// swimming window opens, but never more than preheat_max before it. The heating
// rate starts at heat_rate_f_per_h and is learned from the thermostat's own runs.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	rateKey     = "heat_rate"     // learned °F/h, a decimal string
	skipKeyPfx  = "preheat_skip." // + local date: pre-heating skipped that day
	learnMinRun = 3 * time.Hour   // shorter runs are noise at the heat pump's 0.5 °C steps
	learnMinC   = 1.0             // nor a rise under 1 °C
	learnWeight = 0.3             // weight of a new run in the running average
	rateMin     = 0.1
	rateMax     = 2.0
)

// Run kinds, saved with the run in KV.
const (
	kindHeat    = "heat"    // started in a swimming window
	kindPreheat = "preheat" // started before one, for readyBy
	kindFilter  = "filter"  // started in a filtration window to make up the day's filtration; no heating
)

// preheatPlan is when to start heating for the next swimming window.
type preheatPlan struct {
	readyBy   time.Time // the window start it heats for
	startAt   time.Time
	needH     float64 // hours the gap needs at the rate, with preheat_margin
	rate      float64 // °F/h used
	expectedF float64 // pool °F expected at readyBy
	short     bool    // needH is more than preheat_max: it will not get there
}

func cToF(c float64) float64 { return c*9/5 + 32 }

// rateLocked is the heating rate in use: learned, else configured.
func (t *Thermostat) rateLocked() float64 {
	if t.learnedRate > 0 {
		return t.learnedRate
	}
	return t.cfg.heatRateF
}

// nextWindowStartLocked is the start of the next swimming window after now:
// today's (override or swim_windows), else tomorrow's.
func (t *Thermostat) nextWindowStartLocked(now time.Time) (time.Time, bool) {
	lt := now.In(t.cfg.location)
	for d := 0; d < 2; d++ {
		day := lt.AddDate(0, 0, d)
		var best time.Time
		for _, w := range t.swimLocked(day) {
			s := time.Date(day.Year(), day.Month(), day.Day(), w.start/60, w.start%60, 0, 0, t.cfg.location)
			if s.After(now) && (best.IsZero() || s.Before(best)) {
				best = s
			}
		}
		if !best.IsZero() {
			return best, true
		}
	}
	return time.Time{}, false
}

// planLocked works out the pre-heat for the next swimming window from the
// latest pool reading. ok is false when pre-heating is off, skipped, there is
// no reading or window, or the pool is warm enough (above the swim-window
// restart point). Caller holds mu.
func (t *Thermostat) planLocked(now time.Time) (p preheatPlan, ok bool) {
	if !t.cfg.preheat || !t.enabled || t.poolC == nil {
		return p, false
	}
	readyBy, ok := t.nextWindowStartLocked(now)
	if !ok || t.skipDay == t.dayOf(readyBy) || *t.poolC > fToC(t.pttF-t.cfg.restartMarginF) {
		return p, false
	}
	poolF := cToF(*t.poolC)
	p.readyBy, p.rate = readyBy, t.rateLocked()
	p.needH = (t.pttF - poolF) / p.rate * t.cfg.preheatMargin
	lead := math.Min(p.needH, t.cfg.preheatMax.Hours())
	p.short = p.needH > t.cfg.preheatMax.Hours()
	p.startAt = readyBy.Add(-time.Duration(lead * float64(time.Hour))).Truncate(time.Minute)
	p.expectedF = math.Min(t.pttF, poolF+p.rate*lead)
	return p, true
}

// preheatingLocked: the current run is our pre-heat, before its window.
func (t *Thermostat) preheatingLocked(now time.Time) bool {
	return t.ownRun && t.runKind == kindPreheat && now.Before(t.readyBy)
}

// preheatWantedLocked: the pre-heat in progress is still for the next window
// (an override or preheat_today can take that away). Caller holds mu.
func (t *Thermostat) preheatWantedLocked(now time.Time) bool {
	if !t.cfg.preheat || t.skipDay == t.dayOf(t.readyBy) {
		return false
	}
	next, ok := t.nextWindowStartLocked(now)
	return ok && next.Equal(t.readyBy)
}

// noteRunReadingLocked keeps the first and last trusted pool readings of our
// run, for learning the rate. Caller holds mu.
func (t *Thermostat) noteRunReadingLocked(c float64, ts time.Time) {
	if !t.ownRun || t.runKind == kindFilter {
		return
	}
	if t.runFirstAt.IsZero() {
		t.runFirstC, t.runFirstAt = c, ts
	}
	t.runLastC, t.runLastAt = c, ts
}

// endRunLocked ends our run (if there is one), learning the rate from it.
// Caller holds mu.
func (t *Thermostat) endRunLocked() {
	if t.ownRun && !t.runFirstAt.IsZero() {
		d := t.runLastAt.Sub(t.runFirstAt)
		rise := t.runLastC - t.runFirstC
		if d >= learnMinRun && rise >= learnMinC {
			runRate := rise * 9 / 5 / d.Hours()
			from := t.rateLocked()
			to := math.Max(rateMin, math.Min(rateMax, (1-learnWeight)*from+learnWeight*runRate))
			t.learnedRate = to
			t.event("heat_rate_learned", map[string]any{"run_f_per_h": round2(runRate), "run_h": round2(d.Hours()),
				"rise_f": round2(rise * 9 / 5), "from_f_per_h": round2(from), "to_f_per_h": round2(to)})
			t.logger.Info("heating rate learned", "run_f_per_h", round2(runRate), "rate_f_per_h", round2(to))
		}
	}
	t.ownRun, t.runKind, t.readyBy = false, "", time.Time{}
	t.runFirstAt, t.runLastAt = time.Time{}, time.Time{}
}

// preheatStateLocked adds the pre-heat fields to the published state.
func (t *Thermostat) preheatStateLocked(now time.Time, st map[string]any) {
	st["preheat"] = t.cfg.preheat
	st["preheating"] = t.preheatingLocked(now)
	st["heat_rate_f_per_h"] = round2(t.rateLocked())
	st["preheat_skipped_today"] = t.skipDay == t.dayOf(now)
	if t.preheatingLocked(now) {
		st["preheat_ready_by_s"] = float64(t.readyBy.Unix())
		return
	}
	if p, ok := t.planLocked(now); ok {
		st["preheat_start_at_s"] = float64(p.startAt.Unix())
		st["preheat_ready_by_s"] = float64(p.readyBy.Unix())
		st["preheat_need_h"] = round2(p.needH)
		st["expected_f_at_ready"] = round2(p.expectedF)
		st["preheat_short"] = p.short
	}
}

// setPreheatToday skips (set false) or re-allows (set true) pre-heating for
// the rest of today's local date.
func (t *Thermostat) setPreheatToday(set *bool) map[string]any {
	if set == nil {
		return map[string]any{"status": "error", "error": `preheat_today needs "set": false (skip today) or true`}
	}
	t.mu.Lock()
	day := t.dayOf(t.now())
	if *set {
		if t.skipDay == day {
			t.skipDay = ""
		}
	} else {
		t.skipDay = day
	}
	t.event("preheat_today", map[string]any{"date": day, "set": *set})
	t.evaluateLocked()
	t.mu.Unlock()
	if t.kv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if *set {
			err = t.kv.Delete(ctx, skipKeyPfx+day)
		} else {
			_, err = t.kv.Put(ctx, skipKeyPfx+day, []byte("1"))
		}
		if err != nil {
			t.logger.Warn("save preheat_today", "error", err)
		}
	}
	t.logger.Info("pre-heating today", "date", day, "set", *set)
	return map[string]any{"status": "ok", "date": day, "preheat_today": *set}
}

// loadPreheat restores the learned rate and today's skip.
func (t *Thermostat) loadPreheat(ctx context.Context) {
	if t.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t.mu.Lock()
	day := t.dayOf(t.now())
	t.mu.Unlock()
	if e, err := t.kv.Get(ctx, rateKey); err == nil {
		raw := string(e.Value())
		if r, err := strconv.ParseFloat(raw, 64); err == nil && r >= rateMin && r <= rateMax {
			t.mu.Lock()
			t.learnedRate = r
			t.mu.Unlock()
			t.rateSaveMu.Lock()
			t.savedRate = raw
			t.rateSaveMu.Unlock()
		}
	} else if !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.logger.Warn("read heating rate", "error", err)
	}
	if _, err := t.kv.Get(ctx, skipKeyPfx+day); err == nil {
		t.mu.Lock()
		t.skipDay = day
		t.mu.Unlock()
	}
}

// saveRate writes a newly learned rate.
func (t *Thermostat) saveRate() {
	if t.kv == nil {
		return
	}
	t.rateSaveMu.Lock()
	defer t.rateSaveMu.Unlock()
	t.mu.Lock()
	r := t.learnedRate
	t.mu.Unlock()
	if r <= 0 {
		return
	}
	val := strconv.FormatFloat(round2(r), 'f', -1, 64)
	if val == t.savedRate {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := t.kv.Put(ctx, rateKey, []byte(val)); err != nil {
		t.logger.Warn("save heating rate", "error", err)
		return
	}
	t.savedRate = val
}

// savedRunValue is runKey's JSON. Older versions stored only the RFC 3339
// start time; that still loads as a "heat" run.
type savedRunValue struct {
	Started string `json:"started"`
	Kind    string `json:"kind"`
	ReadyBy string `json:"ready_by,omitempty"`
}

func parseSavedRun(raw string) (started time.Time, kind string, readyBy time.Time, err error) {
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, kindHeat, time.Time{}, nil
	}
	var v savedRunValue
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return started, "", readyBy, err
	}
	if started, err = time.Parse(time.RFC3339, v.Started); err != nil {
		return started, "", readyBy, err
	}
	kind = v.Kind
	if kind != kindPreheat && kind != kindFilter {
		kind = kindHeat
	}
	if v.ReadyBy != "" {
		if readyBy, err = time.Parse(time.RFC3339, v.ReadyBy); err != nil {
			return started, "", readyBy, err
		}
	}
	if kind == kindPreheat && readyBy.IsZero() {
		return started, "", readyBy, errors.New("preheat run without ready_by")
	}
	return started, kind, readyBy, nil
}
