// Package natstest starts an in-process NATS server for tests.
package natstest

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// Start runs a NATS server on a random local port for the life of the test and
// returns a connection to it.
func Start(t *testing.T) *nats.Conn {
	t.Helper()
	return start(t, &natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
}

// StartJS is Start with JetStream enabled (storage in a temp dir).
func StartJS(t *testing.T) *nats.Conn {
	t.Helper()
	return start(t, &natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, JetStream: true, StoreDir: t.TempDir()})
}

func start(t *testing.T, opts *natsserver.Options) *nats.Conn {
	t.Helper()
	srv, err := natsserver.NewServer(opts)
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

// Collector gathers JSON messages published on a subject.
type Collector struct {
	mu   sync.Mutex
	msgs []map[string]any
}

// Collect subscribes to subject and records every message as a JSON object.
func Collect(t *testing.T, nc *nats.Conn, subject string) *Collector {
	t.Helper()
	c := &Collector{}
	sub, err := nc.Subscribe(subject, func(m *nats.Msg) {
		var v map[string]any
		if err := json.Unmarshal(m.Data, &v); err != nil {
			v = map[string]any{"_raw": string(m.Data)}
		}
		c.mu.Lock()
		c.msgs = append(c.msgs, v)
		c.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return c
}

// Wait blocks until at least n messages arrived and returns a copy of them.
func (c *Collector) Wait(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		if len(c.msgs) >= n {
			out := append([]map[string]any(nil), c.msgs...)
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d messages", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Len reports how many messages arrived so far.
func (c *Collector) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.msgs)
}

// Deps is a minimal registry.Dependencies for constructing services in tests.
type Deps map[string]any

// Get returns the named dependency.
func (d Deps) Get(name string) (any, error) { return d[name], nil }

// GetByType is unused by these services.
func (d Deps) GetByType(string) ([]any, error) { return nil, nil }
