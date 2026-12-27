package sampler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/emergingrobotics/gorai-pool/internal/natstest"
)

// world fakes the pool: a pump and a heat pump that publish readings on NATS
// the way the real components do, and record every command.
type world struct {
	mu       sync.Mutex
	nc       *nats.Conn
	log      []string // commands, in order
	running  bool     // pump running
	heatOn   bool
	flows    bool // whether starting the pump produces readings at all
	startErr error
}

func (w *world) record(s string) { w.mu.Lock(); w.log = append(w.log, s); w.mu.Unlock() }

func (w *world) commands() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.log...)
}

func (w *world) publish(subject string, v map[string]any) {
	v["ts"] = time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(v)
	_ = w.nc.Publish(subject, b)
}

type fakePump struct{ w *world }

func (p fakePump) Readings(context.Context) (map[string]any, error) {
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	return map[string]any{"running": p.w.running, "flow_gpm": 0.0, "power_w": 0.0, "data_age_s": 10.0}, nil
}

func (p fakePump) DoCommand(_ context.Context, cmd map[string]any) (map[string]any, error) {
	name := cmd["command"].(string)
	p.w.record(fmt.Sprintf("pump %s %v", name, cmd["program"]))
	p.w.mu.Lock()
	defer p.w.mu.Unlock()
	switch name {
	case "start_program":
		if p.w.startErr != nil {
			return nil, p.w.startErr
		}
		p.w.running = true
		if p.w.flows {
			go func() {
				time.Sleep(20 * time.Millisecond)
				// Priming first (high power and flow), then steady state.
				p.w.publish("gorai.pool.pool-pump.data", map[string]any{"running": true, "flow_gpm": 69.2, "power_w": 1013.0, "speed_pct": 20.0})
				time.Sleep(10 * time.Millisecond)
				p.w.publish("gorai.pool.pool-pump.data", map[string]any{"running": true, "flow_gpm": 20.0, "power_w": 61.0, "speed_pct": 20.0})
				time.Sleep(20 * time.Millisecond)
				p.w.publish("gorai.pool.heat-pump.data", map[string]any{
					"water_flowing": true, "water_temp_status": "valid", "pool_temp_c": 26.5, "inlet_temp_c": 26.5, "outlet_temp_c": 26.7,
				})
			}()
		}
	case "stop_program":
		p.w.running = false
	}
	return map[string]any{"status": "ok", "confirmed": true}, nil
}

type fakeHeat struct{ w *world }

func (h fakeHeat) Readings(context.Context) (map[string]any, error) {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	return map[string]any{"power": h.w.heatOn, "water_flowing": false, "inlet_temp_c": 23.0, "data_age_s": 30.0}, nil
}

func (h fakeHeat) DoCommand(_ context.Context, cmd map[string]any) (map[string]any, error) {
	name := cmd["command"].(string)
	if name == "set_power" {
		h.w.record(fmt.Sprintf("heat set_power %v", cmd["on"]))
		h.w.mu.Lock()
		h.w.heatOn = cmd["on"].(bool)
		h.w.mu.Unlock()
	}
	return map[string]any{"status": "ok"}, nil
}

type deps map[string]any

func (d deps) Get(name string) (any, error) {
	v, ok := d[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return v, nil
}
func (d deps) GetByType(string) ([]any, error) { return nil, nil }

type harness struct {
	w       *world
	s       *Sampler
	nc      *nats.Conn
	results *natstest.Collector
	events  *natstest.Collector
}

func newHarness(t *testing.T, w *world, conf map[string]any) harness {
	t.Helper()
	nc := natstest.StartJS(t)
	w.nc = nc
	c := map[string]any{"robot_id": "pool", "program": "Gorai"}
	for k, v := range conf {
		c[k] = v
	}
	svc, err := New(context.Background(), deps{
		"nats": nc, "logger": slog.New(slog.NewTextHandler(io.Discard, nil)),
		"pool-pump": fakePump{w}, "heat-pump": fakeHeat{w},
	}, c)
	if err != nil {
		t.Fatal(err)
	}
	s := svc.(*Sampler)
	s.cfg.cleanupDelay = 5 * time.Millisecond
	s.cfg.minFlowTime = 0 // the fake publishes the heat pump reading right after flow
	if _, ok := conf["sample_on_start"]; !ok {
		s.cfg.sampleOnStart = false // most tests drive samples themselves
	}
	s.cfg.startupPoll = 5 * time.Millisecond
	return harness{
		w: w, s: s, nc: nc,
		results: natstest.Collect(t, nc, "gorai.pool.sampler.data"),
		events:  natstest.Collect(t, nc, "gorai.pool.sampler.event"),
	}
}

func (h harness) start(t *testing.T) {
	t.Helper()
	if err := h.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.s.Close(context.Background()) })
}

func TestForcedSampleTurnsHeatPumpOffAndBackOn(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: true}, nil)
	h.start(t)
	h.s.SampleOnce(context.Background(), "manual")

	want := []string{"heat set_power false", "pump start_program Gorai", "pump stop_program Gorai", "heat set_power true"}
	if got := h.w.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands:\n got %q\nwant %q", got, want)
	}
	r := h.results.Wait(t, 1)[0]
	for k, v := range map[string]any{
		"mode": "forced", "ok": true, "timed_out": false, "pool_temp_c": 26.5, "flow_gpm": 20.0,
		"pump_stopped": true, "heat_pump_was_on": true, "heat_pump_restored": true, "water_flowing": true,
	} {
		if r[k] != v {
			t.Errorf("result %s = %v, want %v", k, r[k], v)
		}
	}
	if _, err := h.s.kv.Get(context.Background(), kvKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("marker left behind: %v", err)
	}
}

// A heat pump reading taken before water has flowed for min_flow_time is
// ignored; the next one that is late enough is used.
func TestHeatReadingMustFollowMinFlowTime(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: true}, nil)
	h.s.cfg.minFlowTime = 2 * time.Second
	h.start(t)
	go func() {
		// The fake's own reading arrives ~40ms after flow: too early. Send a
		// later one, stamped 3s after flow, once the sampler has seen flow.
		waitFor(t, func() bool { return len(h.w.commands()) >= 2 })
		time.Sleep(200 * time.Millisecond)
		b, _ := json.Marshal(map[string]any{
			"ts": time.Now().Add(3 * time.Second).UTC().Format(time.RFC3339), "water_flowing": true,
			"water_temp_status": "valid", "pool_temp_c": 27.5,
		})
		_ = h.nc.Publish("gorai.pool.heat-pump.data", b)
	}()
	h.s.SampleOnce(context.Background(), "manual")
	if r := h.results.Wait(t, 1)[0]; r["ok"] != true || r["pool_temp_c"] != 27.5 {
		t.Fatalf("result = %v, want the later reading (27.5)", r)
	}
}

func TestPumpAlreadyRunningChangesNothing(t *testing.T) {
	h := newHarness(t, &world{running: true, heatOn: true}, nil)
	h.start(t)
	h.s.SampleOnce(context.Background(), "schedule")
	if got := h.w.commands(); len(got) != 0 {
		t.Fatalf("commands sent while the pump was already running: %q", got)
	}
	if r := h.results.Wait(t, 1)[0]; r["mode"] != "observed" || r["inlet_temp_c"] != 23.0 {
		t.Errorf("result = %v", r)
	}
}

func TestHeatPumpThatWasOffStaysOff(t *testing.T) {
	h := newHarness(t, &world{heatOn: false, flows: true}, nil)
	h.start(t)
	h.s.SampleOnce(context.Background(), "manual")
	want := []string{"pump start_program Gorai", "pump stop_program Gorai"}
	if got := h.w.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestTimeoutStillCleansUp(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: false}, nil)
	h.s.cfg.maxWait = 100 * time.Millisecond
	h.start(t)
	h.s.SampleOnce(context.Background(), "manual")
	want := []string{"heat set_power false", "pump start_program Gorai", "pump stop_program Gorai", "heat set_power true"}
	if got := h.w.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	r := h.results.Wait(t, 1)[0]
	if r["ok"] != false || r["timed_out"] != true || r["heat_pump_restored"] != true {
		t.Errorf("result = %v", r)
	}
}

func TestFailedStartRestoresHeatPump(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, startErr: errors.New("cloud down")}, nil)
	h.start(t)
	h.s.SampleOnce(context.Background(), "manual")
	if got := h.w.commands(); got[len(got)-1] != "heat set_power true" {
		t.Fatalf("heat pump not restored: %q", got)
	}
	if r := h.results.Wait(t, 1)[0]; r["ok"] != false || r["error"] == nil {
		t.Errorf("result = %v", r)
	}
}

func TestShutdownMidSampleCleansUp(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: false}, nil)
	h.start(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.s.SampleOnce(ctx, "manual"); close(done) }()
	waitFor(t, func() bool { return len(h.w.commands()) >= 2 }) // pump started
	cancel()
	<-done
	got := h.w.commands()
	if got[len(got)-2] != "pump stop_program Gorai" || got[len(got)-1] != "heat set_power true" {
		t.Fatalf("cleanup after shutdown = %q", got)
	}
}

func TestRecoversUnfinishedSampleOnStart(t *testing.T) {
	h := newHarness(t, &world{heatOn: false, running: true}, nil)
	// A previous run died mid-sample: the marker is still there.
	js, _ := jetstream.New(h.nc)
	kv, err := js.CreateOrUpdateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: kvBucket})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(marker{Program: "Gorai", HeatPumpWasOn: true, Started: time.Now()})
	if _, err := kv.Put(context.Background(), kvKey, b); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	ev := h.events.Wait(t, 1)[0]
	if ev["kind"] != "sample_recovered" {
		t.Fatalf("event = %v", ev)
	}
	want := []string{"pump stop_program Gorai", "heat set_power true"}
	if got := h.w.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("recovery commands = %q, want %q", got, want)
	}
	if _, err := kv.Get(context.Background(), kvKey); !errors.Is(err, jetstream.ErrKeyNotFound) {
		t.Errorf("marker not deleted: %v", err)
	}
}

func TestClockTickTriggersOnlyAtConfiguredMinute(t *testing.T) {
	h := newHarness(t, &world{running: true}, nil)
	h.start(t)
	for _, minute := range []int{59, 1, 0} {
		b, _ := json.Marshal(map[string]any{"minute": minute})
		_ = h.nc.Publish("gorai.pool.clock.data", b)
	}
	_ = h.nc.Flush()
	h.results.Wait(t, 1)
	time.Sleep(100 * time.Millisecond)
	if n := h.results.Len(); n != 1 {
		t.Errorf("%d samples from ticks at minutes 59, 1, 0; want 1", n)
	}
}

func TestSampleNowCommand(t *testing.T) {
	h := newHarness(t, &world{running: true}, nil)
	h.start(t)
	msg, err := h.nc.Request("gorai.pool.sampler.command", []byte(`{"command":"sample_now"}`), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if string(msg.Data) != `{"status":"ok"}` {
		t.Errorf("reply = %s", msg.Data)
	}
	h.results.Wait(t, 1)
}

func TestSamplesOnStart(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: true}, map[string]any{"sample_on_start": true})
	h.start(t)
	r := h.results.Wait(t, 1)[0]
	if r["trigger"] != "startup" || r["mode"] != "forced" || r["ok"] != true || r["pool_temp_c"] != 26.5 {
		t.Fatalf("result = %v", r)
	}
}

// After a crash mid-sample, the leftover cleanup runs first, then the startup
// sample.
func TestStartupSampleFollowsRecovery(t *testing.T) {
	h := newHarness(t, &world{heatOn: false, flows: true}, map[string]any{"sample_on_start": true})
	js, _ := jetstream.New(h.nc)
	kv, err := js.CreateOrUpdateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: kvBucket})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(marker{Program: "Gorai", HeatPumpWasOn: true, Started: time.Now()})
	if _, err := kv.Put(context.Background(), kvKey, b); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	if r := h.results.Wait(t, 1)[0]; r["trigger"] != "startup" || r["ok"] != true {
		t.Fatalf("result = %v", r)
	}
	want := []string{
		"pump stop_program Gorai", "heat set_power true", // recovery
		"heat set_power false", "pump start_program Gorai", "pump stop_program Gorai", "heat set_power true",
	}
	if got := h.w.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands:\n got %q\nwant %q", got, want)
	}
}

func TestConfigErrors(t *testing.T) {
	for name, conf := range map[string]map[string]any{
		"no program":   {},
		"bad minute":   {"program": "Gorai", "at_minute": 61.0},
		"short wait":   {"program": "Gorai", "max_wait": "5s"},
		"fast refresh": {"program": "Gorai", "heat_pump_refresh": "5s"},
		"long settle":  {"program": "Gorai", "min_flow_time": "10m"},
		"start flag":   {"program": "Gorai", "sample_on_start": "yes"},
		"start wait":   {"program": "Gorai", "startup_wait": "5s"},
		"no sample":    {"program": "Gorai", "no_sample_windows": []any{"20:00"}},
		"timezone":     {"program": "Gorai", "timezone": "Mars/Olympus"},
	} {
		if _, err := parseConfig(conf); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDisabledTakesNoForcedSample(t *testing.T) {
	h := newHarness(t, &world{heatOn: true, flows: true}, map[string]any{"enabled": false})
	h.start(t)
	h.s.SampleOnce(context.Background(), "schedule")
	if got := h.w.commands(); len(got) != 0 {
		t.Fatalf("commands = %q, want none while disabled", got)
	}
	if ev := h.events.Wait(t, 1)[0]; ev["kind"] != "sample_skipped" || ev["reason"] != "disabled" {
		t.Fatalf("event = %v", ev)
	}
	msg, err := h.nc.Request("gorai.pool.sampler.command", []byte(`{"command":"sample_now"}`), 2*time.Second)
	if err != nil || !strings.Contains(string(msg.Data), `"error"`) {
		t.Fatalf("sample_now while disabled = %s, %v", msg.Data, err)
	}

	msg, err = h.nc.Request("gorai.pool.sampler.command", []byte(`{"command":"set_enabled","enabled":true}`), 2*time.Second)
	if err != nil || string(msg.Data) != `{"enabled":true,"status":"ok"}` {
		t.Fatalf("set_enabled = %s, %v", msg.Data, err)
	}
	h.s.SampleOnce(context.Background(), "schedule")
	if got := h.w.commands(); len(got) != 4 {
		t.Fatalf("commands = %q, want a forced sample once enabled", got)
	}
}

func TestDisabledStillRecordsObservedSample(t *testing.T) {
	h := newHarness(t, &world{running: true, heatOn: true}, map[string]any{"enabled": "false"})
	h.start(t)
	h.s.SampleOnce(context.Background(), "schedule")
	if r := h.results.Wait(t, 1)[0]; r["mode"] != "observed" {
		t.Fatalf("result = %v", r)
	}
}

// around is a no_sample_windows value from now+from to now+to, in UTC.
func around(from, to time.Duration) map[string]any {
	now := time.Now().UTC()
	f := func(d time.Duration) string { return now.Add(d).Format("15:04") }
	return map[string]any{"timezone": "UTC", "no_sample_windows": []any{f(from) + "-" + f(to)}}
}

func TestNoSampleWindowSkipsScheduledAndStartup(t *testing.T) {
	conf := around(-time.Hour, time.Hour)
	conf["sample_on_start"] = true
	h := newHarness(t, &world{heatOn: true, flows: true}, conf)
	h.start(t)
	if ev := h.events.Wait(t, 1)[0]; ev["kind"] != "sample_quiet" || ev["trigger"] != "startup" {
		t.Fatalf("event = %v", ev)
	}
	h.s.SampleOnce(context.Background(), "schedule")
	if ev := h.events.Wait(t, 2)[1]; ev["kind"] != "sample_quiet" || ev["trigger"] != "schedule" {
		t.Fatalf("event = %v", ev)
	}
	if got := h.w.commands(); len(got) != 0 {
		t.Fatalf("commands = %q, want none in no_sample_windows", got)
	}
	if n := h.results.Len(); n != 0 {
		t.Errorf("%d results, want none", n)
	}
}

func TestNoSampleWindowAllowsManual(t *testing.T) {
	h := newHarness(t, &world{heatOn: false, flows: true}, around(-time.Hour, time.Hour))
	h.start(t)
	h.s.SampleOnce(context.Background(), "manual")
	if r := h.results.Wait(t, 1)[0]; r["mode"] != "forced" || r["ok"] != true {
		t.Fatalf("result = %v", r)
	}
}

func TestNoSampleWindowStillRecordsObserved(t *testing.T) {
	h := newHarness(t, &world{running: true}, around(-time.Hour, time.Hour))
	h.start(t)
	h.s.SampleOnce(context.Background(), "schedule")
	if r := h.results.Wait(t, 1)[0]; r["mode"] != "observed" {
		t.Fatalf("result = %v", r)
	}
}

func TestOutsideNoSampleWindowSamples(t *testing.T) {
	h := newHarness(t, &world{heatOn: false, flows: true}, around(time.Hour, 2*time.Hour))
	h.start(t)
	h.s.SampleOnce(context.Background(), "schedule")
	if r := h.results.Wait(t, 1)[0]; r["mode"] != "forced" || r["ok"] != true {
		t.Fatalf("result = %v", r)
	}
}

// The window is in the configured time zone, not the host's.
func TestNoSampleWindowTimezone(t *testing.T) {
	c, err := parseConfig(map[string]any{"program": "Gorai", "timezone": "America/Regina", "no_sample_windows": []any{"20:00-08:00"}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Sampler{cfg: c}
	for utc, want := range map[string]bool{
		"2026-12-28T01:59:00Z": false, // 19:59 in Regina
		"2026-12-28T02:00:00Z": true,  // 20:00
		"2026-12-28T13:59:00Z": true,  // 07:59
		"2026-12-28T14:00:00Z": false, // 08:00
	} {
		at, _ := time.Parse(time.RFC3339, utc)
		s.now = func() time.Time { return at }
		if got := s.quiet(); got != want {
			t.Errorf("quiet at %s = %v, want %v", utc, got, want)
		}
	}
}
