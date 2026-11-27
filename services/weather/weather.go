// Package weather implements the "weather"/"conditions" service: a weather
// conditions tick on the gorai bus. The payload, events and configuration are
// specified in docs/weather.md.
//
// Two loops run independently: one asks the provider for the newest
// observation every poll_interval, and one publishes the latest known
// observation on every tick_interval boundary. Sources update every few minutes
// at best; the tick gives consumers a current value at a fixed rate anyway,
// with observed_at/age_s saying how old it is and stale saying whether to trust
// it.
package weather

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/emergingrobotics/gorai/pkg/registry"

	"github.com/emergingrobotics/gorai-pool/internal/tick"
)

func init() {
	registry.RegisterService("weather", "conditions", New)
}

const (
	defaultName         = "weather"
	defaultProvider     = "none"
	defaultTickInterval = time.Minute
	defaultPollInterval = 10 * time.Minute
	minPollInterval     = time.Minute
	defaultMaxAge       = 90 * time.Minute
	fetchTimeout        = 30 * time.Second
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Weather is the service instance.
type Weather struct {
	logger       *slog.Logger
	conn         *nats.Conn
	provider     Provider
	dataSubject  string
	eventSubject string
	tickInterval time.Duration
	pollInterval time.Duration
	maxAge       time.Duration
	now          func() time.Time

	mu      sync.Mutex
	obs     *Observation
	lastErr error
	status  string // "" until known, "up", or the source_down reason
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// New builds the service from its RDL attributes.
func New(ctx context.Context, deps registry.Dependencies, conf registry.Config) (any, error) {
	w := &Weather{
		tickInterval: defaultTickInterval,
		pollInterval: defaultPollInterval,
		maxAge:       defaultMaxAge,
		now:          time.Now,
		logger:       slog.Default(),
	}

	name := defaultName
	if s, _ := conf["name"].(string); s != "" {
		name = s
	}
	robotID := "robot"
	for _, key := range []string{"robot_id", "namespace", "robot_name"} {
		if s, _ := conf[key].(string); s != "" {
			robotID = s
			break
		}
	}
	for field, v := range map[string]string{"name": name, "robot_id": robotID} {
		if !tokenPattern.MatchString(v) {
			return nil, fmt.Errorf("weather: %s %q must match %s", field, v, tokenPattern)
		}
	}
	w.dataSubject = fmt.Sprintf("gorai.%s.%s.data", robotID, name)
	w.eventSubject = fmt.Sprintf("gorai.%s.%s.event", robotID, name)

	for key, dst := range map[string]*time.Duration{"tick_interval": &w.tickInterval, "poll_interval": &w.pollInterval, "max_age": &w.maxAge} {
		if s, _ := conf[key].(string); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, fmt.Errorf("weather: %s %q: %w", key, s, err)
			}
			*dst = d
		}
	}
	if err := tick.Validate(w.tickInterval); err != nil {
		return nil, fmt.Errorf("weather: tick_interval: %w", err)
	}
	if w.pollInterval < minPollInterval {
		return nil, fmt.Errorf("weather: poll_interval must be at least %s", minPollInterval)
	}
	if w.maxAge <= 0 {
		return nil, fmt.Errorf("weather: max_age must be positive")
	}

	pcfg := ProviderConfig{}
	if loc, ok := conf["location"].(map[string]any); ok {
		lat, latOK := loc["latitude"].(float64)
		lon, lonOK := loc["longitude"].(float64)
		if !latOK || !lonOK || math.Abs(lat) > 90 || math.Abs(lon) > 180 {
			return nil, fmt.Errorf("weather: location needs numeric latitude (-90..90) and longitude (-180..180)")
		}
		pcfg.Latitude, pcfg.Longitude, pcfg.HasLocation = lat, lon, true
	}
	if pc, ok := conf["provider_config"].(map[string]any); ok {
		pcfg.Attributes = pc
	}
	providerName := defaultProvider
	if s, _ := conf["provider"].(string); s != "" {
		providerName = s
	}
	p, err := newProvider(providerName, pcfg)
	if err != nil {
		return nil, fmt.Errorf("weather: %w", err)
	}
	w.provider = p

	if deps != nil {
		if v, err := deps.Get("logger"); err == nil {
			if l, ok := v.(*slog.Logger); ok {
				w.logger = l
			}
		}
		if v, err := deps.Get("nats"); err == nil {
			w.conn, _ = v.(*nats.Conn)
		}
	}
	if w.conn == nil {
		return nil, fmt.Errorf("weather: NATS connection unavailable")
	}
	w.logger = w.logger.With("service", "weather", "provider", p.Name())
	return w, nil
}

// Poll asks the provider for the newest observation once.
func (w *Weather) Poll(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	obs, err := w.provider.Fetch(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.lastErr = err
		if !errors.Is(err, ErrNoSource) {
			w.logger.Warn("weather fetch failed", "error", err)
		}
		return
	}
	w.lastErr = nil
	if obs.ObservedAt.IsZero() {
		obs.ObservedAt = w.now()
	}
	w.obs = &obs
}

// Tick publishes the conditions tick for time at, plus a source_up/source_down
// event if the source's status changed.
func (w *Weather) Tick(at time.Time) {
	w.mu.Lock()
	payload, status, event := w.evaluateLocked(at)
	w.mu.Unlock()

	w.publish(w.dataSubject, payload)
	if event != nil {
		w.publish(w.eventSubject, event)
		w.logger.Info("weather source status changed", "status", status)
	}
}

func (w *Weather) evaluateLocked(at time.Time) (map[string]any, string, map[string]any) {
	ts := at.UTC().Format(time.RFC3339)
	payload := map[string]any{"ts": ts, "provider": w.provider.Name()}

	var age time.Duration
	fresh := false
	if w.obs != nil {
		age = at.Sub(w.obs.ObservedAt)
		if age < 0 {
			age = 0 // source clock ahead of ours
		}
		fresh = age <= w.maxAge
		payload["observed_at"] = w.obs.ObservedAt.UTC().Format(time.RFC3339)
		payload["age_s"] = math.Round(age.Seconds())
		if w.obs.Station != "" {
			payload["station"] = w.obs.Station
		}
		if fresh {
			addMeasurements(payload, w.obs)
		}
	}
	payload["stale"] = !fresh

	status := w.status
	switch {
	case fresh:
		status = "up"
	case errors.Is(w.lastErr, ErrNoSource):
		status = "no_source"
	case w.lastErr != nil:
		status = "provider_error"
	case w.obs != nil:
		status = "stale"
	}
	if status == w.status {
		return payload, status, nil
	}
	w.status = status

	event := map[string]any{"ts": ts}
	switch status {
	case "up":
		event["kind"] = "source_up"
		event["observed_at"] = payload["observed_at"]
	default:
		event["kind"] = "source_down"
		event["reason"] = status
		if status == "provider_error" {
			event["error"] = w.lastErr.Error()
		}
		if status == "stale" {
			event["age_s"] = payload["age_s"]
		}
	}
	return payload, status, event
}

func addMeasurements(p map[string]any, o *Observation) {
	num := func(key string, v *float64) {
		if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			p[key] = *v
		}
	}
	num("air_temp_c", o.AirTempC)
	num("feels_like_c", o.FeelsLikeC)
	num("dew_point_c", o.DewPointC)
	num("humidity_pct", o.HumidityPct)
	num("pressure_hpa", o.PressureHPa)
	num("wind_speed_mps", o.WindSpeedMps)
	num("wind_gust_mps", o.WindGustMps)
	num("wind_dir_deg", o.WindDirDeg)
	num("cloud_cover_pct", o.CloudCoverPct)
	num("solar_irradiance_w_m2", o.SolarIrradianceWm2)
	num("uv_index", o.UVIndex)
	num("precip_rate_mm_h", o.PrecipRateMmH)
	num("precip_last_hour_mm", o.PrecipLastHourMm)
	num("precip_today_mm", o.PrecipTodayMm)
	if o.Raining != nil {
		p["raining"] = *o.Raining
	}
	if o.Condition != "" {
		p["condition"] = string(o.Condition)
	}
	if o.ConditionText != "" {
		p["condition_text"] = o.ConditionText
	}
}

func (w *Weather) publish(subject string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.logger.Error("marshal", "subject", subject, "error", err)
		return
	}
	if err := w.conn.Publish(subject, data); err != nil {
		w.logger.Warn("publish", "subject", subject, "error", err)
	}
}

// Start polls the provider immediately and then every poll_interval, and
// publishes a tick on every tick_interval boundary.
func (w *Weather) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return fmt.Errorf("weather already started")
	}
	loopCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel

	w.wg.Add(2)
	go func() {
		defer w.wg.Done()
		w.Poll(loopCtx)
		t := time.NewTicker(w.pollInterval)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				w.Poll(loopCtx)
			}
		}
	}()
	go func() {
		defer w.wg.Done()
		tick.Run(loopCtx, w.tickInterval, w.now, w.Tick)
	}()
	w.logger.Info("weather started", "subject", w.dataSubject, "tick_interval", w.tickInterval.String(), "poll_interval", w.pollInterval.String())
	return nil
}

// Close stops both loops.
func (w *Weather) Close(ctx context.Context) error {
	w.mu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	w.wg.Wait()
	return nil
}
