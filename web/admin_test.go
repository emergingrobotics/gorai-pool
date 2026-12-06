package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// journal is two journalctl -o json lines: a robot slog line (with a field
// that must be blanked) and a plain systemd line.
const journal = `{"__CURSOR":"s=a;i=1","__REALTIME_TIMESTAMP":"1796587200123456","PRIORITY":"6","MESSAGE":"{\"time\":\"2026-12-06T03:16:15Z\",\"level\":\"WARN\",\"msg\":\"sample finished\",\"service\":\"sampler\",\"ok\":false,\"api_token\":\"abc\",\"nested\":{\"password\":\"x\",\"n\":1}}"}
not json
{"__CURSOR":"s=a;i=3","__REALTIME_TIMESTAMP":"1796587300000000","PRIORITY":"6","MESSAGE":"{\"level\":\"INFO\",\"msg\":\"applying\",\"component\":\"sensor\",\"model\":\"pentair-pump\",\"name\":\"pool-pump\",\"program\":\"Gorai\"}"}
{"__CURSOR":"s=a;i=2","__REALTIME_TIMESTAMP":"1796587260000000","PRIORITY":"3","MESSAGE":[83,116,97,114,116,101,100]}
`

type cmdRecorder struct {
	mu    sync.Mutex
	argvs [][]string
	out   string
}

func (c *cmdRecorder) run(_ context.Context, argv []string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.argvs = append(c.argvs, argv)
	return []byte(c.out), nil
}

func (c *cmdRecorder) last() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.argvs[len(c.argvs)-1]
}

func TestAdminLogs(t *testing.T) {
	s := newSite(t)
	rec := &cmdRecorder{out: journal}
	s.app.readCmd = rec.run
	s.app.cfg.LogCmd = "journalctl -u gorai-pool.service -o json --no-pager"
	if code, _ := s.get("/api/logs"); code != http.StatusUnauthorized {
		t.Fatalf("logs before login = %d", code)
	}
	s.login()

	code, body := s.get("/api/logs?lines=50")
	if code != 200 {
		t.Fatalf("/api/logs = %d %s", code, body)
	}
	if got := strings.Join(rec.last(), " "); got != "journalctl -u gorai-pool.service -o json --no-pager -n 50" {
		t.Fatalf("argv = %q", got)
	}
	var d struct {
		Entries []LogEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil || len(d.Entries) != 3 {
		t.Fatalf("entries = %v (%v) from %s", d.Entries, err, body)
	}
	e := d.Entries[0]
	if e.Cursor != "s=a;i=1" || e.TS != 1796587200123 || e.Level != "warn" || e.Msg != "sample finished" || e.Service != "sampler" {
		t.Fatalf("slog entry = %+v", e)
	}
	if e.Fields["ok"] != false || e.Fields["api_token"] != "•••" || e.Fields["nested"].(map[string]any)["password"] != "•••" {
		t.Fatalf("fields = %v", e.Fields)
	}
	if _, ok := e.Fields["time"]; ok {
		t.Fatalf("time left in fields: %v", e.Fields)
	}
	if e := d.Entries[1]; e.Service != "pool-pump" || len(e.Fields) != 1 || e.Fields["program"] != "Gorai" {
		t.Fatalf("component entry = %+v", e)
	}
	if e := d.Entries[2]; e.Msg != "Started" || e.Level != "error" || e.Fields != nil {
		t.Fatalf("plain entry = %+v", e)
	}

	// Following: only the cursor goes to journalctl.
	if code, _ := s.get("/api/logs?after=" + "s%3Da%3Bi%3D2"); code != 200 {
		t.Fatalf("after = %d", code)
	}
	if got := strings.Join(rec.last(), " "); !strings.Contains(got, "--after-cursor=s=a;i=2 -n 2000") {
		t.Fatalf("argv = %q", got)
	}
	n := len(rec.argvs)
	for _, bad := range []string{"?lines=0", "?lines=x", "?after=--since%3Dtoday", "?after=a%20b"} {
		if code, _ := s.get("/api/logs" + bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}
	if len(rec.argvs) != n {
		t.Fatalf("a bad request ran journalctl")
	}
	if code, _ := s.get("/api/logs?lines=99999"); code != 200 || rec.last()[len(rec.last())-1] != "2000" {
		t.Fatalf("lines not capped: %v", rec.last())
	}
}

func TestAdminService(t *testing.T) {
	s := newSite(t)
	s.app.readCmd = (&cmdRecorder{out: "ActiveState=active\nSubState=running\nNRestarts=2\nMainPID=4321\nActiveEnterTimestamp=@1796587200\n"}).run
	s.app.cfg.ServiceCmd = "systemctl show gorai-pool.service"
	s.login()
	code, body := s.get("/api/service")
	var d map[string]any
	_ = json.Unmarshal([]byte(body), &d)
	if code != 200 || d["active"] != "active" || d["sub"] != "running" || d["restarts"] != 2.0 || d["pid"] != 4321.0 || d["since"] != 1796587200.0 {
		t.Fatalf("/api/service = %d %v", code, d)
	}
	s.app.cfg.ServiceCmd = ""
	if _, body := s.get("/api/service"); !strings.Contains(body, `"known":false`) {
		t.Fatalf("no service command: %s", body)
	}
}

func TestAdminRestart(t *testing.T) {
	s := newSite(t)
	s.login()
	code, out := s.post("/api/restart", map[string]any{})
	if code != http.StatusConflict || out["status"] != "confirm" || s.robot.restarts != 0 {
		t.Fatalf("restart without confirm = %d %v (restarts %d)", code, out, s.robot.restarts)
	}
	code, out = s.post("/api/restart", map[string]any{"confirm": true})
	if code != 200 || s.robot.restarts != 1 {
		t.Fatalf("restart = %d %v (restarts %d)", code, out, s.robot.restarts)
	}
	s.csrf = "wrong"
	if code, _ := s.post("/api/restart", map[string]any{"confirm": true}); code != http.StatusForbidden || s.robot.restarts != 1 {
		t.Fatalf("restart with a bad CSRF token = %d", code)
	}
}

func TestAdminPage(t *testing.T) {
	s := newSite(t)
	s.login()
	if code, body := s.get("/admin"); code != 200 || !strings.Contains(body, `id="restart-robot"`) || !strings.Contains(body, `id="log"`) {
		t.Fatalf("/admin = %d", code)
	}
}
