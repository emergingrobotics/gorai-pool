// Package recorder implements the "recorder"/"victoriametrics" service: it
// subscribes to telemetry subjects on the gorai NATS bus and writes them to
// VictoriaMetrics as time series.
//
// This is the NATS -> VictoriaMetrics bridge described in gorai-docs'
// observability note: components keep publishing JSON to NATS as they always
// have, and this one service turns that stream into stored metrics, so no
// component needs its own exporter.
//
// Each configured source names a .data subject (JSON objects; numeric and
// boolean fields become samples, see convert) and optionally an .event subject
// (events counted by "kind" into <source>_events_total). Samples are buffered
// in memory and flushed every flush_interval. If a write fails the batch is
// kept and retried on the next flush, up to max_buffer samples; beyond that the
// oldest samples are dropped and counted.
//
// Every flush also writes the recorder's own counters and an uptime heartbeat
// (gorai_recorder_uptime_seconds). Push has no scrape "up" signal, so alert on
// that series going absent to detect a dead recorder.
package recorder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/emergingrobotics/gorai/pkg/registry"
)

func init() {
	registry.RegisterService("recorder", "victoriametrics", New)
}

// Recorder is the service instance.
type Recorder struct {
	logger *slog.Logger
	conn   *nats.Conn
	cfg    *config
	client *http.Client
	now    func() time.Time

	baseLabels map[string]string
	started    time.Time

	mu      sync.Mutex
	pending []string
	events  map[eventKey]uint64
	stats   stats
	subs    []*nats.Subscription

	cancel context.CancelFunc
	done   chan struct{}
}

type eventKey struct{ source, kind string }

type stats struct {
	messages      map[string]uint64 // per source
	decodeErrors  map[string]uint64 // per source
	written       uint64
	writeErrors   uint64
	dropped       uint64
	lastWriteUnix float64
}

// New builds the service from its RDL attributes. It needs the runtime's NATS
// connection.
func New(ctx context.Context, deps registry.Dependencies, conf registry.Config) (any, error) {
	cfg, err := parseConfig(conf)
	if err != nil {
		return nil, fmt.Errorf("recorder config: %w", err)
	}
	logger := slog.Default()
	var conn *nats.Conn
	if deps != nil {
		if v, err := deps.Get("logger"); err == nil {
			if l, ok := v.(*slog.Logger); ok {
				logger = l
			}
		}
		if v, err := deps.Get("nats"); err == nil {
			conn, _ = v.(*nats.Conn)
		}
	}
	if conn == nil {
		return nil, fmt.Errorf("recorder: NATS connection unavailable")
	}
	return newRecorder(cfg, conn, logger, time.Now), nil
}

func newRecorder(cfg *config, conn *nats.Conn, logger *slog.Logger, now func() time.Time) *Recorder {
	base := map[string]string{}
	for k, v := range cfg.labels {
		base[k] = v
	}
	if cfg.robot != "" {
		if _, set := base["robot"]; !set {
			base["robot"] = cfg.robot
		}
	}
	return &Recorder{
		logger:     logger.With("service", "recorder"),
		conn:       conn,
		cfg:        cfg,
		client:     &http.Client{Timeout: defaultWriteTimeout},
		now:        now,
		baseLabels: base,
		events:     map[eventKey]uint64{},
		stats: stats{
			messages:     map[string]uint64{},
			decodeErrors: map[string]uint64{},
		},
	}
}

// Start subscribes to every source and starts the flush loop.
func (r *Recorder) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		return fmt.Errorf("recorder already started")
	}
	r.started = r.now()

	for _, src := range r.cfg.sources {
		src := src
		sub, err := r.conn.Subscribe(src.subject, func(m *nats.Msg) { r.handleData(src, m.Data) })
		if err != nil {
			r.unsubscribeLocked()
			return fmt.Errorf("subscribe %s: %w", src.subject, err)
		}
		r.subs = append(r.subs, sub)
		if src.eventSubject != "" {
			sub, err := r.conn.Subscribe(src.eventSubject, func(m *nats.Msg) { r.handleEvent(src, m.Data) })
			if err != nil {
				r.unsubscribeLocked()
				return fmt.Errorf("subscribe %s: %w", src.eventSubject, err)
			}
			r.subs = append(r.subs, sub)
		}
	}

	loopCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.done = make(chan struct{})
	go r.run(loopCtx, r.done)

	r.logger.Info("recorder started", "url", r.cfg.writeURL, "sources", len(r.cfg.sources), "flush_interval", r.cfg.flushInterval)
	return nil
}

func (r *Recorder) handleData(src source, data []byte) {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		r.mu.Lock()
		r.stats.decodeErrors[src.name]++
		r.mu.Unlock()
		r.logger.Debug("drop undecodable message", "source", src.name, "error", err)
		return
	}
	lines := convert(src, r.baseLabels, payload, r.now())
	r.mu.Lock()
	r.stats.messages[src.name]++
	r.pending = append(r.pending, lines...)
	r.trimLocked()
	r.mu.Unlock()
}

func (r *Recorder) handleEvent(src source, data []byte) {
	var ev struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &ev); err != nil || ev.Kind == "" {
		r.mu.Lock()
		r.stats.decodeErrors[src.name]++
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	r.events[eventKey{src.name, ev.Kind}]++
	r.mu.Unlock()
}

// trimLocked drops the oldest pending samples beyond max_buffer.
func (r *Recorder) trimLocked() {
	if over := len(r.pending) - r.cfg.maxBuffer; over > 0 {
		r.pending = append([]string(nil), r.pending[over:]...)
		r.stats.dropped += uint64(over)
	}
}

func (r *Recorder) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(r.cfg.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.Flush(ctx)
		}
	}
}

// Flush writes all pending samples plus the recorder's own metrics. On failure
// the data samples go back to the front of the queue for the next flush.
func (r *Recorder) Flush(ctx context.Context) {
	r.mu.Lock()
	batch := r.pending
	r.pending = nil
	self := r.selfMetricsLocked(r.now())
	r.mu.Unlock()

	var body bytes.Buffer
	for _, l := range batch {
		body.WriteString(l)
		body.WriteByte('\n')
	}
	for _, l := range self {
		body.WriteString(l)
		body.WriteByte('\n')
	}

	err := r.write(ctx, body.Bytes())

	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.stats.writeErrors++
		r.pending = append(batch, r.pending...)
		r.trimLocked()
		r.logger.Warn("write to VictoriaMetrics failed; will retry", "samples", len(batch), "error", err)
		return
	}
	r.stats.written += uint64(len(batch))
	r.stats.lastWriteUnix = float64(r.now().UnixMilli()) / 1000
}

func (r *Recorder) write(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, defaultWriteTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.writeURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// selfMetricsLocked renders the recorder's counters and the event counts. They
// are cumulative since start, so use increase()/rate() on them.
func (r *Recorder) selfMetricsLocked(now time.Time) []string {
	ts := " " + strconv.FormatInt(now.UnixMilli(), 10)
	base := formatLabels(r.baseLabels)
	with := func(k, v string) string {
		l := make(map[string]string, len(r.baseLabels)+1)
		for bk, bv := range r.baseLabels {
			l[bk] = bv
		}
		l[k] = v
		return formatLabels(l)
	}
	u := func(n uint64) string { return strconv.FormatUint(n, 10) }

	lines := []string{
		"gorai_recorder_uptime_seconds" + base + " " + formatValue(now.Sub(r.started).Seconds()) + ts,
		"gorai_recorder_samples_written_total" + base + " " + u(r.stats.written) + ts,
		"gorai_recorder_write_errors_total" + base + " " + u(r.stats.writeErrors) + ts,
		"gorai_recorder_dropped_samples_total" + base + " " + u(r.stats.dropped) + ts,
		"gorai_recorder_pending_samples" + base + " " + strconv.Itoa(len(r.pending)) + ts,
	}
	if r.stats.lastWriteUnix > 0 {
		lines = append(lines, "gorai_recorder_last_write_timestamp_seconds"+base+" "+formatValue(r.stats.lastWriteUnix)+ts)
	}
	for _, src := range r.cfg.sources {
		lines = append(lines,
			"gorai_recorder_messages_total"+with("source", src.name)+" "+u(r.stats.messages[src.name])+ts,
			"gorai_recorder_decode_errors_total"+with("source", src.name)+" "+u(r.stats.decodeErrors[src.name])+ts,
		)
	}

	keys := make([]eventKey, 0, len(r.events))
	for k := range r.events {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].source != keys[j].source {
			return keys[i].source < keys[j].source
		}
		return keys[i].kind < keys[j].kind
	})
	for _, k := range keys {
		l := make(map[string]string, len(r.baseLabels)+2)
		for bk, bv := range r.baseLabels {
			l[bk] = bv
		}
		l["source"] = k.source
		l["kind"] = k.kind
		lines = append(lines, k.source+"_events_total"+formatLabels(l)+" "+u(r.events[k])+ts)
	}
	return lines
}

func (r *Recorder) unsubscribeLocked() {
	for _, s := range r.subs {
		_ = s.Unsubscribe()
	}
	r.subs = nil
}

// Close stops the subscriptions and the loop, then makes one last flush so
// samples received since the previous flush are not lost on a clean shutdown.
func (r *Recorder) Close(ctx context.Context) error {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.unsubscribeLocked()
	r.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	<-done
	r.Flush(ctx)
	return nil
}
