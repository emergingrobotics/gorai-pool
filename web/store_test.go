package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestStore copies the repo's robot.json into a temp dir, with a fake
// robot binary that rejects any robot.json containing "BAD".
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	b, err := os.ReadFile("../robot.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, robotFile), b, 0o664); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-robot")
	script := "#!/bin/sh\nif grep -q BAD \"$2\"; then echo \"thermostat: BAD value\"; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newStore(dir, bin)
	tick := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	s.now = func() time.Time { tick = tick.Add(time.Second); return tick }
	return s
}

func set(t *testing.T, s *Store, by string, kv map[string]any) (string, error) {
	t.Helper()
	values := map[path]any{}
	for k, v := range kv {
		values[p(k)] = v
	}
	pend, _, unlock, err := s.Prepare(context.Background(), values, by, "test")
	if err != nil {
		return "", err
	}
	defer unlock()
	return pend.commit()
}

func readOverlay(t *testing.T, s *Store) map[string]any {
	t.Helper()
	m, err := s.overlay()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestChangeKeepsVersionAndOverlay(t *testing.T) {
	s := newTestStore(t)
	orig, _ := os.ReadFile(s.file(robotFile))
	v1, err := set(t, s, "a@example.com", map[string]any{"thermostat.ptt_f": 86.0})
	if err != nil {
		t.Fatal(err)
	}
	if v1 != "robot.20261202T150001Z.json" {
		t.Fatalf("version = %s", v1)
	}
	kept, _ := os.ReadFile(filepath.Join(s.dir, versionsDir, v1))
	if string(kept) != string(orig) {
		t.Fatal("the kept version is not the replaced robot.json")
	}
	cur, _ := s.Current()
	if v, _ := cur.lookup(p("thermostat.ptt_f")); v != 86.0 {
		t.Fatalf("ptt_f = %v", v)
	}
	if ov := readOverlay(t, s); ov["thermostat.ptt_f"] != 86.0 || len(ov) != 1 {
		t.Fatalf("overlay = %v", ov)
	}
	var meta Meta
	mb, _ := os.ReadFile(filepath.Join(s.dir, versionsDir, "robot.20261202T150001Z.meta.json"))
	if err := json.Unmarshal(mb, &meta); err != nil || meta.By != "a@example.com" || len(meta.Changes) != 1 ||
		meta.Changes[0].From != "88°F" || meta.Changes[0].To != "86°F" {
		t.Fatalf("meta = %+v %v", meta, err)
	}

	// Back to the release's value: the overlay forgets it.
	if _, err := set(t, s, "a@example.com", map[string]any{"thermostat.ptt_f": 88.0}); err != nil {
		t.Fatal(err)
	}
	if ov := readOverlay(t, s); len(ov) != 0 {
		t.Fatalf("overlay = %v, want empty", ov)
	}
	// The same value again: no new version.
	if _, err := set(t, s, "a", map[string]any{"thermostat.ptt_f": 88.0}); !errors.Is(err, errNoChange) {
		t.Fatalf("err = %v, want errNoChange", err)
	}
	vs, _ := s.Versions(0)
	if len(vs) != 2 || vs[0].Version <= vs[1].Version {
		t.Fatalf("versions = %+v", vs)
	}
}

func TestRejectedChangeLeavesEverything(t *testing.T) {
	s := newTestStore(t)
	orig, _ := os.ReadFile(s.file(robotFile))
	_, err := set(t, s, "a", map[string]any{"thermostat.heat_program": "BAD"})
	if err == nil || !strings.Contains(err.Error(), "BAD value") {
		t.Fatalf("err = %v", err)
	}
	now, _ := os.ReadFile(s.file(robotFile))
	if string(now) != string(orig) {
		t.Fatal("robot.json changed")
	}
	if vs, _ := s.Versions(0); len(vs) != 0 {
		t.Fatalf("versions = %v", vs)
	}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && e.Name() != lockFile {
			t.Errorf("temp file left: %s", e.Name())
		}
	}
	// Aborting a prepared change also leaves robot.json alone, and releases the lock.
	pend, _, unlock, err := s.Prepare(context.Background(), map[path]any{p("thermostat.ptt_f"): 80.0}, "a", "x")
	if err != nil {
		t.Fatal(err)
	}
	pend.abort()
	unlock()
	if now, _ := os.ReadFile(s.file(robotFile)); string(now) != string(orig) {
		t.Fatal("robot.json changed after abort")
	}
}

func TestRenderKeepsPeoplesChanges(t *testing.T) {
	s := newTestStore(t)
	if _, err := set(t, s, "a", map[string]any{"thermostat.ptt_f": 86.0, "heat-pump.poll_interval": "3m"}); err != nil {
		t.Fatal(err)
	}
	// A new release changes another default and has the old ptt_f.
	rel, _ := os.ReadFile("../robot.json")
	newRel := strings.Replace(string(rel), `"preheat_max": "6h"`, `"preheat_max": "5h"`, 1)
	v, dropped, err := s.Render(context.Background(), []byte(newRel), "deploy", "deploy abc")
	if err != nil || len(dropped) != 0 || v == "" {
		t.Fatalf("render = %q %v %v", v, dropped, err)
	}
	cur, _ := s.Current()
	for k, want := range map[string]any{"thermostat.ptt_f": 86.0, "heat-pump.poll_interval": "3m", "thermostat.preheat_max": "5h"} {
		if got, _ := cur.lookup(p(k)); got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	if b, _ := os.ReadFile(s.file(releaseFile)); string(b) != newRel {
		t.Error("robot.release.json is not the release's robot.json")
	}
	// Rendering the same again changes nothing.
	if v, _, err := s.Render(context.Background(), []byte(newRel), "deploy", "again"); err != nil || v != "" {
		t.Fatalf("second render = %q %v", v, err)
	}
	// A release that adopted the change: the overlay forgets it.
	caught := strings.Replace(newRel, `"ptt_f": 88`, `"ptt_f": 86`, 1)
	if _, _, err := s.Render(context.Background(), []byte(caught), "deploy", "caught up"); err != nil {
		t.Fatal(err)
	}
	if ov := readOverlay(t, s); ov["thermostat.ptt_f"] != nil || ov["heat-pump.poll_interval"] != "3m" {
		t.Fatalf("overlay = %v", ov)
	}
	// A release without the heat pump: its setting is dropped and reported.
	noHP := strings.Replace(caught, `"name": "heat-pump"`, `"name": "heat-pump-2"`, 1)
	if _, dropped, err := s.Render(context.Background(), []byte(noHP), "deploy", "renamed"); err != nil || len(dropped) != 1 || dropped[0] != "heat-pump.poll_interval" {
		t.Fatalf("dropped = %v, %v", dropped, err)
	}
}

func TestRestoreVersion(t *testing.T) {
	s := newTestStore(t)
	set(t, s, "a", map[string]any{"thermostat.ptt_f": 86.0})
	v2, _ := set(t, s, "a", map[string]any{"thermostat.ptt_f": 90.0, "thermostat.preheat": false})
	// v2 holds ptt_f 86 with preheat on. Restore it.
	pend, changes, skipped, unlock, err := s.PrepareRestore(context.Background(), v2, "b")
	if err != nil {
		t.Fatal(err)
	}
	v3, err := pend.commit()
	unlock()
	if err != nil || len(changes) != 2 || len(skipped) != 0 {
		t.Fatalf("restore: %v %v %v", changes, skipped, err)
	}
	cur, _ := s.Current()
	if v, _ := cur.lookup(p("thermostat.ptt_f")); v != 86.0 {
		t.Fatalf("ptt_f = %v", v)
	}
	if v, _ := cur.lookup(p("thermostat.preheat")); v != true {
		t.Fatalf("preheat = %v", v)
	}
	if ov := readOverlay(t, s); len(ov) != 1 || ov["thermostat.ptt_f"] != 86.0 {
		t.Fatalf("overlay = %v", ov)
	}
	// The restore is itself undoable: v3 holds what it replaced.
	pend, _, _, unlock, err = s.PrepareRestore(context.Background(), v3, "b")
	if err != nil {
		t.Fatal(err)
	}
	pend.commit()
	unlock()
	cur, _ = s.Current()
	if v, _ := cur.lookup(p("thermostat.ptt_f")); v != 90.0 {
		t.Fatalf("ptt_f after undo = %v", v)
	}
	for _, bad := range []string{"../robot.json", "robot.x.meta.json", "nope.json", "robot.20990101T000000Z.json"} {
		if _, _, _, unlock, err := s.PrepareRestore(context.Background(), bad, "b"); err == nil {
			unlock()
			t.Errorf("restore %q: want an error", bad)
		}
	}
}

func TestVersionNamesNeverCollide(t *testing.T) {
	s := newTestStore(t)
	fixed := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }
	a, _ := set(t, s, "a", map[string]any{"thermostat.ptt_f": 86.0})
	b, _ := set(t, s, "a", map[string]any{"thermostat.ptt_f": 87.0})
	if a == b || b != "robot.20261202T150000Z-2.json" {
		t.Fatalf("versions %s, %s", a, b)
	}
}

// Whatever the robot.json in use says outside the managed settings, a change
// rebuilds it from the release: a hand edit (or tampering) is not carried on.
func TestChangeRebuildsFromTheRelease(t *testing.T) {
	s := newTestStore(t)
	if _, err := set(t, s, "a", map[string]any{"thermostat.ptt_f": 86.0}); err != nil {
		t.Fatal(err)
	}
	cur, _ := os.ReadFile(s.file(robotFile))
	tampered := strings.Replace(string(cur), `"victoria_metrics_url": "${VM_URL:-http://localhost:8428}"`, `"victoria_metrics_url": "http://evil.example"`, 1)
	if tampered == string(cur) {
		t.Fatal("test setup: no victoria_metrics_url to tamper with")
	}
	os.WriteFile(s.file(robotFile), []byte(tampered), 0o664)
	if _, err := set(t, s, "a", map[string]any{"thermostat.ptt_f": 87.0}); err != nil {
		t.Fatal(err)
	}
	now, _ := os.ReadFile(s.file(robotFile))
	if strings.Contains(string(now), "evil.example") {
		t.Fatal("a change kept an edit outside the managed settings")
	}
	if doc, _ := s.Current(); doc != nil {
		if v, _ := doc.lookup(p("thermostat.ptt_f")); v != 87.0 {
			t.Fatalf("ptt_f = %v", v)
		}
	}
}

// If the overlay cannot be saved, robot.json and the versions stay as they were.
func TestCommitIsAllOrNothing(t *testing.T) {
	s := newTestStore(t)
	orig, _ := os.ReadFile(s.file(robotFile))
	if err := os.Mkdir(s.file(overlayFile), 0o755); err != nil { // writing it will fail
		t.Fatal(err)
	}
	pend, _, unlock, err := s.Prepare(context.Background(), map[path]any{p("thermostat.ptt_f"): 86.0}, "a", "x")
	if err == nil {
		_, err = pend.commit()
		unlock()
	}
	if err == nil {
		t.Fatal("commit succeeded without saving the overlay")
	}
	if now, _ := os.ReadFile(s.file(robotFile)); string(now) != string(orig) {
		t.Fatal("robot.json changed")
	}
	if vs, _ := s.Versions(0); len(vs) != 0 {
		t.Fatalf("a version was kept: %v", vs)
	}
}

// A restore never switches the robot back on (or off).
func TestRestoreKeepsRobotOnOff(t *testing.T) {
	s := newTestStore(t)
	v1, _ := set(t, s, "a", map[string]any{"thermostat.ptt_f": 86.0})
	set(t, s, "a", map[string]any{"thermostat.enabled": false, "sampler.enabled": false})
	pend, changes, _, unlock, err := s.PrepareRestore(context.Background(), v1, "b")
	if err != nil {
		t.Fatal(err)
	}
	pend.commit()
	unlock()
	cur, _ := s.Current()
	for _, k := range []string{"thermostat.enabled", "sampler.enabled"} {
		if v, _ := cur.lookup(p(k)); v != false {
			t.Fatalf("%s = %v after restore, want false", k, v)
		}
	}
	for _, c := range changes {
		if c.Key == "enabled" {
			t.Fatalf("restore changed robot on/off: %v", changes)
		}
	}
	vs, _ := s.Versions(0)
	for _, v := range vs {
		for _, c := range v.Changes {
			if c.Key == "enabled" {
				t.Fatalf("history offers to restore robot on/off: %v", v)
			}
		}
	}
}

// A deploy's render waits for a change in progress (another process holds
// the lock file).
func TestRenderWaitsForTheLock(t *testing.T) {
	s := newTestStore(t)
	other := newStore(s.dir, s.robotBin) // as a separate process would
	unlock, err := s.lock()
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := os.ReadFile("../robot.json")
	done := make(chan struct{})
	go func() {
		other.Render(context.Background(), rel, "deploy", "x")
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("render did not wait for the lock")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("render never ran")
	}
}
