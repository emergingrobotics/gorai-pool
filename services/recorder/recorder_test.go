package recorder

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func startNATS(t *testing.T) *nats.Conn {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// fakeVM records request bodies and fails the first `failures` writes.
type fakeVM struct {
	mu       sync.Mutex
	bodies   []string
	failures int
}

func (f *fakeVM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != importPath {
		http.Error(w, "wrong path "+r.URL.Path, http.StatusNotFound)
		return
	}
	if f.failures > 0 {
		f.failures--
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	f.bodies = append(f.bodies, string(b))
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeVM) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.bodies, "")
}

type deps map[string]any

func (d deps) Get(name string) (any, error) { return d[name], nil }
func (d deps) GetByType(string) ([]any, error) {
	return nil, nil
}

func newTestRecorder(t *testing.T, nc *nats.Conn, vmURL string) *Recorder {
	t.Helper()
	conf := map[string]any{
		"robot_name":           "pool",
		"victoria_metrics_url": vmURL,
		"flush_interval":       "1h", // tests flush by hand
		"sources": []any{
			map[string]any{
				"name":          "pool_pump",
				"subject":       "gorai.pool.pool-pump.data",
				"event_subject": "gorai.pool.pool-pump.event",
				"label_fields":  []any{"device_ref"},
			},
		},
	}
	svc, err := New(context.Background(), deps{"nats": nc, "logger": slog.New(slog.NewTextHandler(io.Discard, nil))}, conf)
	if err != nil {
		t.Fatal(err)
	}
	r := svc.(*Recorder)
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

// waitFor polls until cond is true or the test times out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *Recorder) pendingLen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

func TestRecorderEndToEnd(t *testing.T) {
	nc := startNATS(t)
	vm := &fakeVM{}
	srv := httptest.NewServer(vm)
	defer srv.Close()
	r := newTestRecorder(t, nc, srv.URL)

	if err := nc.Publish("gorai.pool.pool-pump.data", []byte(`{"ts":"2026-11-27T10:00:00Z","device_ref":"3f9a1c0b72de","power_w":812,"running":true,"nickname":"Main Pump"}`)); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"run_change", "run_change", "alarm"} {
		if err := nc.Publish("gorai.pool.pool-pump.event", []byte(`{"kind":"`+kind+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	_ = nc.Publish("gorai.pool.pool-pump.data", []byte(`not json`))
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "data sample", func() bool { return r.pendingLen() == 2 })
	waitFor(t, "events", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.events[eventKey{"pool_pump", "alarm"}] == 1 && r.stats.decodeErrors["pool_pump"] == 1
	})

	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := vm.all()
	for _, want := range []string{
		`pool_pump_power_w{device_ref="3f9a1c0b72de",robot="pool",source="pool_pump"} 812 1795773600000`,
		`pool_pump_running{device_ref="3f9a1c0b72de",robot="pool",source="pool_pump"} 1 1795773600000`,
		`pool_pump_events_total{kind="run_change",robot="pool",source="pool_pump"} 2 `,
		`pool_pump_events_total{kind="alarm",robot="pool",source="pool_pump"} 1 `,
		`gorai_recorder_messages_total{robot="pool",source="pool_pump"} 1 `,
		`gorai_recorder_decode_errors_total{robot="pool",source="pool_pump"} 1 `,
		`gorai_recorder_uptime_seconds{robot="pool"} `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("write is missing %q\nbody:\n%s", want, body)
		}
	}
	if strings.Contains(body, "nickname") {
		t.Errorf("string field without an enum or label_fields entry was recorded:\n%s", body)
	}
}

func TestRecorderRetriesFailedWrite(t *testing.T) {
	nc := startNATS(t)
	vm := &fakeVM{failures: 1}
	srv := httptest.NewServer(vm)
	defer srv.Close()
	r := newTestRecorder(t, nc, srv.URL)
	defer r.Close(context.Background())

	_ = nc.Publish("gorai.pool.pool-pump.data", []byte(`{"power_w": 5}`))
	_ = nc.Flush()
	waitFor(t, "sample", func() bool { return r.pendingLen() == 1 })

	r.Flush(context.Background()) // fails; sample is kept
	if r.pendingLen() != 1 || vm.all() != "" {
		t.Fatalf("after failed write: pending=%d body=%q", r.pendingLen(), vm.all())
	}
	r.Flush(context.Background()) // succeeds
	if r.pendingLen() != 0 {
		t.Fatalf("pending = %d after successful write", r.pendingLen())
	}
	body := vm.all()
	if !strings.Contains(body, "pool_pump_power_w{") || !strings.Contains(body, "gorai_recorder_write_errors_total{robot=\"pool\"} 1 ") {
		t.Fatalf("retry body:\n%s", body)
	}
}

func TestRecorderDropsOldestBeyondMaxBuffer(t *testing.T) {
	r := newRecorder(&config{maxBuffer: 2, sources: []source{{name: "a"}}}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now)
	for _, p := range []string{`{"v":1}`, `{"v":2}`, `{"v":3}`} {
		r.handleData(source{name: "a"}, []byte(p))
	}
	if len(r.pending) != 2 || !strings.Contains(r.pending[0], " 2 ") || r.stats.dropped != 1 {
		t.Fatalf("pending=%q dropped=%d", r.pending, r.stats.dropped)
	}
}
