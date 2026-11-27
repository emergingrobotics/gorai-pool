// Package clock implements the "clock"/"tick" service: a time tick on the
// gorai bus.
//
// Every interval, on the wall-clock boundary (on the minute by default), it
// publishes one JSON message on gorai.<robot_id>.<name>.data carrying the tick
// time in UTC and in the configured time zone, broken out into the fields rules
// usually need (date, weekday, hour, minute). Consumers can schedule off the
// bus without each doing their own time-zone arithmetic, and every consumer
// sees the same tick.
//
// Payload (all fields always present):
//
//	{"ts":"2026-11-27T12:00:00Z","ts_ms":1795780800000,"seq":42,"interval_s":60,
//	 "local":"2026-11-27T04:00:00-08:00","tz":"America/Los_Angeles","utc_offset_s":-28800,
//	 "date":"2026-11-27","weekday":"friday","hour":4,"minute":0,"second":0,"day_of_year":331}
//
// seq starts at 1 on each start, so a gap or reset shows a missed tick or a
// restart.
package clock

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/emergingrobotics/gorai/pkg/registry"

	"github.com/emergingrobotics/gorai-pool/internal/tick"
)

func init() {
	registry.RegisterService("clock", "tick", New)
}

const (
	defaultName     = "clock"
	defaultInterval = time.Minute
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Clock is the service instance.
type Clock struct {
	logger   *slog.Logger
	conn     *nats.Conn
	subject  string
	interval time.Duration
	location *time.Location
	now      func() time.Time

	mu     sync.Mutex
	seq    uint64
	cancel context.CancelFunc
	done   chan struct{}
}

// New builds the service from its RDL attributes.
func New(ctx context.Context, deps registry.Dependencies, conf registry.Config) (any, error) {
	c := &Clock{interval: defaultInterval, location: time.Local, now: time.Now, logger: slog.Default()}

	name := defaultName
	if s, _ := conf["name"].(string); s != "" {
		name = s
	}
	robotID := robotIDFrom(conf)
	for field, v := range map[string]string{"name": name, "robot_id": robotID} {
		if !tokenPattern.MatchString(v) {
			return nil, fmt.Errorf("clock: %s %q must match %s", field, v, tokenPattern)
		}
	}
	c.subject = fmt.Sprintf("gorai.%s.%s.data", robotID, name)

	if s, _ := conf["interval"].(string); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("clock: interval %q: %w", s, err)
		}
		c.interval = d
	}
	if err := tick.Validate(c.interval); err != nil {
		return nil, fmt.Errorf("clock: %w", err)
	}
	if s, _ := conf["timezone"].(string); s != "" {
		loc, err := time.LoadLocation(s)
		if err != nil {
			return nil, fmt.Errorf("clock: timezone %q: %w", s, err)
		}
		c.location = loc
	}

	if deps != nil {
		if v, err := deps.Get("logger"); err == nil {
			if l, ok := v.(*slog.Logger); ok {
				c.logger = l
			}
		}
		if v, err := deps.Get("nats"); err == nil {
			c.conn, _ = v.(*nats.Conn)
		}
	}
	if c.conn == nil {
		return nil, fmt.Errorf("clock: NATS connection unavailable")
	}
	c.logger = c.logger.With("service", "clock")
	return c, nil
}

// robotIDFrom picks the first segment of the subject: the robot_id attribute,
// else the runtime's namespace, else the robot name.
func robotIDFrom(conf registry.Config) string {
	for _, key := range []string{"robot_id", "namespace", "robot_name"} {
		if s, _ := conf[key].(string); s != "" {
			return s
		}
	}
	return "robot"
}

// Payload builds the tick message for time at. Exported for tests and for
// anything that wants the same shape.
func (c *Clock) Payload(at time.Time, seq uint64) map[string]any {
	local := at.In(c.location)
	_, offset := local.Zone()
	return map[string]any{
		"ts":           at.UTC().Format(time.RFC3339),
		"ts_ms":        at.UnixMilli(),
		"seq":          seq,
		"interval_s":   int(c.interval / time.Second),
		"local":        local.Format(time.RFC3339),
		"tz":           c.location.String(),
		"utc_offset_s": offset,
		"date":         local.Format(time.DateOnly),
		"weekday":      strings.ToLower(local.Weekday().String()),
		"hour":         local.Hour(),
		"minute":       local.Minute(),
		"second":       local.Second(),
		"day_of_year":  local.YearDay(),
	}
}

// Tick publishes one tick for time at.
func (c *Clock) Tick(at time.Time) {
	c.mu.Lock()
	c.seq++
	seq := c.seq
	c.mu.Unlock()
	data, err := json.Marshal(c.Payload(at, seq))
	if err != nil {
		c.logger.Error("marshal tick", "error", err)
		return
	}
	if err := c.conn.Publish(c.subject, data); err != nil {
		c.logger.Warn("publish tick", "subject", c.subject, "error", err)
	}
}

// Start begins ticking on the next boundary.
func (c *Clock) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return fmt.Errorf("clock already started")
	}
	loopCtx, cancel := context.WithCancel(ctx)
	c.cancel, c.done = cancel, make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		tick.Run(loopCtx, c.interval, c.now, c.Tick)
	}(c.done)
	c.logger.Info("clock started", "subject", c.subject, "interval", c.interval.String(), "tz", c.location.String())
	return nil
}

// Close stops ticking.
func (c *Clock) Close(ctx context.Context) error {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.cancel, c.done = nil, nil
	c.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	<-done
	return nil
}
