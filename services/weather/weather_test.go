package weather

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/emergingrobotics/gorai-pool/internal/natstest"
)

// fakeProvider returns whatever the test sets.
type fakeProvider struct {
	mu  sync.Mutex
	obs Observation
	err error
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Fetch(context.Context) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.obs, f.err
}
func (f *fakeProvider) set(o Observation, err error) {
	f.mu.Lock()
	f.obs, f.err = o, err
	f.mu.Unlock()
}

var fake = &fakeProvider{}

func init() {
	RegisterProvider("fake", func(ProviderConfig) (Provider, error) { return fake, nil })
}

func f(v float64) *float64 { return &v }

type harness struct {
	w      *Weather
	data   *natstest.Collector
	events *natstest.Collector
}

func newHarness(t *testing.T, provider string) harness {
	t.Helper()
	nc := natstest.Start(t)
	svc, err := New(context.Background(), natstest.Deps{"nats": nc, "logger": slog.New(slog.NewTextHandler(io.Discard, nil))},
		map[string]any{"robot_id": "pool", "provider": provider, "max_age": "30m"})
	if err != nil {
		t.Fatal(err)
	}
	return harness{
		w:      svc.(*Weather),
		data:   natstest.Collect(t, nc, "gorai.pool.weather.data"),
		events: natstest.Collect(t, nc, "gorai.pool.weather.event"),
	}
}

var t0 = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func TestNoneProviderPublishesStaleTicksAndOneNoSourceEvent(t *testing.T) {
	h := newHarness(t, "none")
	h.w.Poll(context.Background())
	h.w.Tick(t0)
	h.w.Tick(t0.Add(time.Minute))

	data := h.data.Wait(t, 2)
	want := map[string]any{"ts": "2026-11-27T12:00:00Z", "provider": "none", "stale": true}
	if len(data[0]) != len(want) {
		t.Fatalf("tick = %v, want exactly %v", data[0], want)
	}
	for k, v := range want {
		if data[0][k] != v {
			t.Errorf("%s = %v, want %v", k, data[0][k], v)
		}
	}
	ev := h.events.Wait(t, 1)
	if ev[0]["kind"] != "source_down" || ev[0]["reason"] != "no_source" {
		t.Errorf("event = %v", ev[0])
	}
	time.Sleep(50 * time.Millisecond)
	if n := h.events.Len(); n != 1 {
		t.Errorf("%d events, want 1 (published once per transition)", n)
	}
}

func TestFreshThenErrorThenStale(t *testing.T) {
	h := newHarness(t, "fake")
	raining := false
	fake.set(Observation{
		ObservedAt: t0.Add(-15 * time.Minute), Station: "KSFO",
		AirTempC: f(14.2), WindSpeedMps: f(3.1), SolarIrradianceWm2: f(310), Raining: &raining,
		Condition: ConditionPartlyCloudy, ConditionText: "Partly cloudy",
	}, nil)

	// Fresh: measurements present, source_up.
	h.w.Poll(context.Background())
	h.w.Tick(t0)
	d := h.data.Wait(t, 1)[0]
	for k, v := range map[string]any{
		"stale": false, "age_s": float64(900), "station": "KSFO", "air_temp_c": 14.2,
		"solar_irradiance_w_m2": float64(310), "raining": false, "condition": "partly_cloudy",
	} {
		if d[k] != v {
			t.Errorf("fresh %s = %v, want %v", k, d[k], v)
		}
	}
	if _, ok := d["humidity_pct"]; ok {
		t.Error("unknown field humidity_pct was published")
	}
	if ev := h.events.Wait(t, 1)[0]; ev["kind"] != "source_up" {
		t.Errorf("event = %v, want source_up", ev)
	}

	// Fetch fails but the observation is still fresh: keep publishing it, no event.
	fake.set(Observation{}, errors.New("timeout"))
	h.w.Poll(context.Background())
	h.w.Tick(t0.Add(time.Minute))
	if d := h.data.Wait(t, 2)[1]; d["stale"] != false || d["air_temp_c"] != 14.2 {
		t.Errorf("fresh-despite-error tick = %v", d)
	}

	// Observation now older than max_age with fetches failing: stale, measurements
	// dropped, one provider_error event.
	h.w.Tick(t0.Add(20 * time.Minute))
	d = h.data.Wait(t, 3)[2]
	if d["stale"] != true || d["age_s"] != float64(35*60) {
		t.Errorf("stale tick = %v", d)
	}
	if _, ok := d["air_temp_c"]; ok {
		t.Error("measurements published while stale")
	}
	if ev := h.events.Wait(t, 2)[1]; ev["kind"] != "source_down" || ev["reason"] != "provider_error" || ev["error"] != "timeout" {
		t.Errorf("event = %v, want provider_error", ev)
	}

	// Fetches recover but the source keeps returning the same old reading: stale.
	fake.set(Observation{ObservedAt: t0.Add(-15 * time.Minute), AirTempC: f(14.2)}, nil)
	h.w.Poll(context.Background())
	h.w.Tick(t0.Add(21 * time.Minute))
	if ev := h.events.Wait(t, 3)[2]; ev["reason"] != "stale" {
		t.Errorf("event = %v, want stale", ev)
	}
}

func TestStartTicksAndCloses(t *testing.T) {
	nc := natstest.Start(t)
	svc, err := New(context.Background(), natstest.Deps{"nats": nc}, map[string]any{"robot_id": "pool", "tick_interval": "1s"})
	if err != nil {
		t.Fatal(err)
	}
	data := natstest.Collect(t, nc, "gorai.pool.weather.data")
	w := svc.(*Weather)
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	data.Wait(t, 1)
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestConfigErrors(t *testing.T) {
	nc := natstest.Start(t)
	for name, conf := range map[string]map[string]any{
		"unknown provider": {"provider": "crystal-ball"},
		"bad tick":         {"tick_interval": "7m"},
		"fast poll":        {"poll_interval": "10s"},
		"bad location":     {"location": map[string]any{"latitude": 123.0, "longitude": 0.0}},
		"bad max_age":      {"max_age": "-1m"},
	} {
		if _, err := New(context.Background(), natstest.Deps{"nats": nc}, conf); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
