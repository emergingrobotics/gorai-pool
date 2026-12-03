package main

// The robot, seen from the site: the latest state from its NATS subjects,
// commands (request/reply), the pool temperature history from VictoriaMetrics
// and firing alerts from vmalert. Everything is on localhost.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// Robot is what the handlers need; a fake stands in for tests.
type Robot interface {
	Command(ctx context.Context, subject string, payload map[string]any) (map[string]any, error)
	Latest() map[string]Reading
	Event(kind string, fields map[string]any)
	History(ctx context.Context) ([]Point, error)
	Alerts(ctx context.Context) ([]string, error)
}

// Reading is the latest message on one subject and when it arrived.
type Reading struct {
	Data map[string]any `json:"data"`
	At   time.Time      `json:"at"`
}

// Point is one pool temperature, °F.
type Point struct {
	T int64   `json:"t"` // Unix seconds
	F float64 `json:"f"`
}

// watched subjects, by the short name the status uses.
var watched = map[string]string{
	"thermostat": "gorai.pool.thermostat.data",
	"heat_pump":  "gorai.pool.heat-pump.data",
	"pump":       "gorai.pool.pool-pump.data",
	"sample":     "gorai.pool.sampler.data",
}

const webEventSubject = "gorai.pool.web.event"

type natsRobot struct {
	nc         *nats.Conn
	vmURL      string
	vmalertURL string
	http       *http.Client

	mu     sync.Mutex
	latest map[string]Reading
}

func newRobot(natsURL, vmURL, vmalertURL string) (*natsRobot, error) {
	nc, err := nats.Connect(natsURL, nats.Name("gorai-pool-web"), nats.MaxReconnects(-1), nats.ReconnectWait(2*time.Second))
	if err != nil {
		return nil, fmt.Errorf("connect to NATS %s: %w", natsURL, err)
	}
	r := &natsRobot{nc: nc, vmURL: vmURL, vmalertURL: vmalertURL, http: &http.Client{Timeout: 10 * time.Second},
		latest: map[string]Reading{}}
	for name, subj := range watched {
		name := name
		if _, err := nc.Subscribe(subj, func(m *nats.Msg) {
			var v map[string]any
			if json.Unmarshal(m.Data, &v) != nil {
				return
			}
			r.mu.Lock()
			r.latest[name] = Reading{Data: v, At: time.Now()}
			r.mu.Unlock()
		}); err != nil {
			nc.Close()
			return nil, err
		}
	}
	return r, nil
}

func (r *natsRobot) Close() { r.nc.Close() }

func (r *natsRobot) Latest() map[string]Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]Reading, len(r.latest))
	for k, v := range r.latest {
		out[k] = v
	}
	return out
}

// Command sends a request and turns an error status into an error.
func (r *natsRobot) Command(ctx context.Context, subject string, payload map[string]any) (map[string]any, error) {
	b, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	msg, err := r.nc.RequestWithContext(ctx, subject, b)
	if err != nil {
		return nil, fmt.Errorf("the robot did not answer (%v): is it running?", err)
	}
	var reply map[string]any
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return nil, fmt.Errorf("bad reply from the robot")
	}
	if reply["status"] == "error" {
		return reply, fmt.Errorf("%v", reply["error"])
	}
	return reply, nil
}

// Event publishes an audit event (recorded like the robot's own).
func (r *natsRobot) Event(kind string, fields map[string]any) {
	ev := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339), "kind": kind}
	for k, v := range fields {
		ev[k] = v
	}
	b, _ := json.Marshal(ev)
	_ = r.nc.Publish(webEventSubject, b)
}

// History is the last 24 hours of trusted pool temperatures, 15-minute steps.
func (r *natsRobot) History(ctx context.Context) ([]Point, error) {
	now := time.Now()
	q := url.Values{
		"query": {"max_over_time(thermostat_pool_temp_c[15m])"},
		"start": {strconv.FormatInt(now.Add(-24*time.Hour).Unix(), 10)},
		"end":   {strconv.FormatInt(now.Unix(), 10)},
		"step":  {"900"},
	}
	var resp struct {
		Data struct {
			Result []struct {
				Values [][2]any `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := r.getJSON(ctx, r.vmURL+"/api/v1/query_range?"+q.Encode(), &resp); err != nil {
		return nil, err
	}
	var out []Point
	if len(resp.Data.Result) == 0 {
		return out, nil
	}
	for _, v := range resp.Data.Result[0].Values {
		ts, _ := v[0].(float64)
		s, _ := v[1].(string)
		c, err := strconv.ParseFloat(s, 64)
		if err != nil {
			continue
		}
		out = append(out, Point{T: int64(ts), F: round(cToF(c), 0.1)})
	}
	return out, nil
}

// Alerts are the names of firing alerts (Watchdog, which always fires, left out).
func (r *natsRobot) Alerts(ctx context.Context) ([]string, error) {
	if r.vmalertURL == "" {
		return nil, nil
	}
	var resp struct {
		Data struct {
			Alerts []struct {
				Name  string `json:"name"`
				State string `json:"state"`
			} `json:"alerts"`
		} `json:"data"`
	}
	if err := r.getJSON(ctx, r.vmalertURL+"/api/v1/alerts", &resp); err != nil {
		return nil, err
	}
	var out []string
	for _, a := range resp.Data.Alerts {
		if a.State == "firing" && a.Name != "Watchdog" {
			out = append(out, a.Name)
		}
	}
	return out, nil
}

func (r *natsRobot) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}
