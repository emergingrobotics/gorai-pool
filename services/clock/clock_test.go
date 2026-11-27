package clock

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/emergingrobotics/gorai-pool/internal/natstest"
)

func newClock(t *testing.T, conf map[string]any) (*Clock, *natstest.Collector) {
	t.Helper()
	nc := natstest.Start(t)
	svc, err := New(context.Background(), natstest.Deps{"nats": nc, "logger": slog.New(slog.NewTextHandler(io.Discard, nil))}, conf)
	if err != nil {
		t.Fatal(err)
	}
	return svc.(*Clock), natstest.Collect(t, nc, "gorai.pool.clock.data")
}

func TestPayload(t *testing.T) {
	c, _ := newClock(t, map[string]any{"robot_id": "pool", "timezone": "America/Los_Angeles"})
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	got := c.Payload(at, 7)
	want := map[string]any{
		"ts": "2026-11-27T12:00:00Z", "ts_ms": int64(1795780800000), "seq": uint64(7), "interval_s": 60,
		"local": "2026-11-27T04:00:00-08:00", "tz": "America/Los_Angeles", "utc_offset_s": -28800,
		"date": "2026-11-27", "weekday": "friday", "hour": 4, "minute": 0, "second": 0, "day_of_year": 331,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v (%T), want %v (%T)", k, got[k], got[k], v, v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("payload has %d fields, want %d: %v", len(got), len(want), got)
	}
}

func TestTicksOnBoundariesWithIncreasingSeq(t *testing.T) {
	c, msgs := newClock(t, map[string]any{"robot_id": "pool", "interval": "1s", "timezone": "UTC"})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := msgs.Wait(t, 2)
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, m := range got[:2] {
		if m["seq"] != float64(i+1) {
			t.Errorf("tick %d seq = %v", i, m["seq"])
		}
		if ms := int64(m["ts_ms"].(float64)); ms%1000 != 0 {
			t.Errorf("tick %d ts_ms %d is not on a second boundary", i, ms)
		}
	}
	if d := got[1]["ts_ms"].(float64) - got[0]["ts_ms"].(float64); d != 1000 {
		t.Errorf("ticks %vms apart, want 1000", d)
	}
}

func TestConfigErrors(t *testing.T) {
	nc := natstest.Start(t)
	deps := natstest.Deps{"nats": nc}
	for name, conf := range map[string]map[string]any{
		"bad interval": {"interval": "7m"},
		"bad timezone": {"timezone": "Mars/Olympus"},
		"bad robot_id": {"robot_id": "pool.deck"},
	} {
		if _, err := New(context.Background(), deps, conf); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := New(context.Background(), natstest.Deps{}, map[string]any{}); err == nil {
		t.Error("missing NATS: expected an error")
	}
}
