package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRobot struct {
	mu       sync.Mutex
	cmds     []string
	failOn   string // command name that fails
	failSubj string // ... only on this subject ("" = any)
	events   []string
	latest   map[string]Reading
	restarts int
	queries  []string
}

func (f *fakeRobot) Command(_ context.Context, subject string, payload map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(payload)
	f.cmds = append(f.cmds, subject+" "+string(b))
	if payload["command"] == f.failOn && (f.failSubj == "" || f.failSubj == subject) {
		return nil, errors.New("robot says no")
	}
	reply := map[string]any{"status": "ok"}
	if ws, ok := payload["windows"]; ok {
		reply["swim_windows"] = jsonValue(ws)
	}
	return reply, nil
}
func (f *fakeRobot) Latest() map[string]Reading { return f.latest }
func (f *fakeRobot) Event(kind string, _ map[string]any) {
	f.mu.Lock()
	f.events = append(f.events, kind)
	f.mu.Unlock()
}
func (f *fakeRobot) Series(_ context.Context, query string, start, end time.Time, step time.Duration) ([][2]float64, error) {
	f.mu.Lock()
	f.queries = append(f.queries, query)
	f.mu.Unlock()
	if strings.Contains(query, "pool_temp_c") {
		return [][2]float64{{float64(start.Unix()), 28.5}, {float64(end.Unix()), 29}}, nil
	}
	return nil, nil
}
func (f *fakeRobot) Alerts(context.Context) ([]string, error) { return nil, nil }
func (f *fakeRobot) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

type site struct {
	t     *testing.T
	srv   *httptest.Server
	robot *fakeRobot
	store *Store
	app   *Server
	c     *http.Client
	csrf  string
}

func newSite(t *testing.T) *site {
	t.Helper()
	cfg := &Config{BaseURL: "http://localhost", DevUser: "dev@example.com", Group: "pool", RestartCmd: "systemctl restart gorai-pool.service"}
	auth, err := newAuth(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := newTestStore(t)
	robot := &fakeRobot{latest: map[string]Reading{}}
	srv, err := newServer(cfg, auth, st, robot, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv.runCmd = func(_ context.Context, argv []string) ([]byte, error) {
		robot.mu.Lock()
		robot.restarts++
		robot.mu.Unlock()
		return nil, nil
	}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	cfg.BaseURL = ts.URL
	jar, _ := cookiejar.New(nil)
	return &site{t: t, srv: ts, robot: robot, store: st, app: srv, c: &http.Client{Jar: jar}}
}

func (s *site) get(path string) (int, string) {
	s.t.Helper()
	res, err := s.c.Get(s.srv.URL + path)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (s *site) login() {
	s.t.Helper()
	code, body := s.get("/login") // dev mode: straight in, then the pool page
	if code != 200 || !strings.Contains(body, "Swimming temperature") {
		s.t.Fatalf("login: %d %s", code, body)
	}
	m := regexp.MustCompile(`name="csrf" content="([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		s.t.Fatal("no csrf token on the page")
	}
	s.csrf = m[1]
}

func (s *site) post(path string, body any) (int, map[string]any) {
	s.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, s.srv.URL+path, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", s.csrf)
	res, err := s.c.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestNotLoggedIn(t *testing.T) {
	s := newSite(t)
	if code, body := s.get("/"); code != 200 || !strings.Contains(body, `href="/login"`) || strings.Contains(body, "Swimming temperature") {
		t.Fatalf("/ = %d %s", code, body)
	}
	if code, _ := s.get("/api/status"); code != http.StatusUnauthorized {
		t.Fatalf("/api/status = %d", code)
	}
	if code, _ := s.post("/api/setting", map[string]any{"key": "ptt_f", "value": 86}); code != http.StatusUnauthorized {
		t.Fatalf("POST = %d", code)
	}
	if len(s.robot.commands()) != 0 {
		t.Fatal("commands sent without a login")
	}
}

func TestCSRFRequired(t *testing.T) {
	s := newSite(t)
	s.login()
	s.csrf = "wrong"
	if code, _ := s.post("/api/setting", map[string]any{"key": "ptt_f", "value": 86}); code != http.StatusForbidden {
		t.Fatalf("POST with a bad token = %d", code)
	}
	if len(s.robot.commands()) != 0 {
		t.Fatal("command sent with a bad token")
	}
}

func TestLiveSetting(t *testing.T) {
	s := newSite(t)
	s.login()
	code, out := s.post("/api/setting", map[string]any{"key": "ptt_f", "value": "86.5"})
	if code != 200 || out["restart"] != false {
		t.Fatalf("set ptt_f = %d %v", code, out)
	}
	if got := s.robot.commands(); len(got) != 1 || got[0] != `gorai.pool.thermostat.command {"command":"set_ptt","f":86.5}` {
		t.Fatalf("commands = %v", got)
	}
	cur, _ := s.store.Current()
	if v, _ := cur.lookup(p("thermostat.ptt_f")); v != 86.5 {
		t.Fatalf("robot.json ptt_f = %v", v)
	}
	if s.robot.restarts != 0 {
		t.Fatal("restarted for a live setting")
	}
	// Robot off: both services told, both paths written.
	if code, out := s.post("/api/setting", map[string]any{"key": "enabled", "value": false}); code != 200 {
		t.Fatalf("enabled = %d %v", code, out)
	}
	got := s.robot.commands()
	if len(got) != 3 || !strings.Contains(got[1], "thermostat") || !strings.Contains(got[2], "sampler") {
		t.Fatalf("commands = %v", got)
	}
	cur, _ = s.store.Current()
	for _, k := range []string{"thermostat.enabled", "sampler.enabled"} {
		if v, _ := cur.lookup(p(k)); v != false {
			t.Fatalf("%s = %v", k, v)
		}
	}
}

func TestLiveSettingRejectedByRobotChangesNothing(t *testing.T) {
	s := newSite(t)
	s.login()
	s.robot.failOn = "set_hptt"
	if code, out := s.post("/api/setting", map[string]any{"key": "hptt_c", "value": 100}); code != http.StatusBadGateway || !strings.Contains(out["error"].(string), "robot says no") {
		t.Fatalf("set = %d %v", code, out)
	}
	cur, _ := s.store.Current()
	if v, _ := cur.lookup(p("thermostat.hptt_c")); v != 40.0 {
		t.Fatalf("hptt_c = %v, want unchanged", v)
	}
	if vs, _ := s.store.Versions(0); len(vs) != 0 {
		t.Fatal("a version was kept for a change that did not happen")
	}
}

func TestRestartSettingAsksFirst(t *testing.T) {
	s := newSite(t)
	s.login()
	code, out := s.post("/api/setting", map[string]any{"key": "preheat_max", "value": "5h"})
	if code != http.StatusConflict || out["status"] != "confirm" {
		t.Fatalf("unconfirmed = %d %v", code, out)
	}
	if s.robot.restarts != 0 {
		t.Fatal("restarted without confirmation")
	}
	code, out = s.post("/api/setting", map[string]any{"key": "preheat_max", "value": "5h", "confirm": true})
	if code != 200 || out["restart"] != true || s.robot.restarts != 1 {
		t.Fatalf("confirmed = %d %v restarts=%d", code, out, s.robot.restarts)
	}
	cur, _ := s.store.Current()
	if v, _ := cur.lookup(p("thermostat.preheat_max")); v != "5h" {
		t.Fatalf("preheat_max = %v", v)
	}
	// Bad values never reach the robot.
	if code, _ := s.post("/api/setting", map[string]any{"key": "preheat_max", "value": "20h", "confirm": true}); code != http.StatusBadRequest {
		t.Fatalf("bad value = %d", code)
	}
	if s.robot.restarts != 1 {
		t.Fatal("restarted for a bad value")
	}
}

func TestTodayAndRestore(t *testing.T) {
	s := newSite(t)
	s.login()
	if code, out := s.post("/api/today", map[string]any{"windows": []any{}}); code != 200 || out["message"] != "No swimming today" {
		t.Fatalf("no swim today = %d %v", code, out)
	}
	if code, _ := s.post("/api/today", map[string]any{"windows": []any{"22:00-02:00"}}); code != http.StatusBadRequest {
		t.Fatal("a window across midnight was accepted for today")
	}
	if code, _ := s.post("/api/today", map[string]any{"clear": true}); code != 200 {
		t.Fatal("clear")
	}
	// Change, then restore the version from before it.
	s.post("/api/setting", map[string]any{"key": "ptt_f", "value": 84})
	code, body := s.get("/api/versions")
	var vs struct{ Versions []Version }
	json.Unmarshal([]byte(body), &vs)
	if code != 200 || len(vs.Versions) != 1 || len(vs.Versions[0].Changes) != 1 {
		t.Fatalf("versions = %d %s", code, body)
	}
	if code, _ := s.post("/api/restore", map[string]any{"version": vs.Versions[0].Version}); code != http.StatusConflict {
		t.Fatal("restore did not ask first")
	}
	code, out := s.post("/api/restore", map[string]any{"version": vs.Versions[0].Version, "confirm": true})
	if code != 200 || s.robot.restarts != 1 {
		t.Fatalf("restore = %d %v", code, out)
	}
	cur, _ := s.store.Current()
	if v, _ := cur.lookup(p("thermostat.ptt_f")); v != 88.0 {
		t.Fatalf("ptt_f after restore = %v", v)
	}
}

func TestStatusWords(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	latest := map[string]Reading{
		"thermostat": {At: now, Data: map[string]any{"enabled": true, "pool_temp_c": 28.5, "pool_temp_age_s": 120.0, "ptt_f": 88.0,
			"preheating": true, "preheat_ready_by_s": float64(time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC).Unix()),
			"swim_windows": []any{"14:00-18:00"}}},
		"heat_pump": {At: now, Data: map[string]any{"power": true, "online": false, "compressor_running": true, "compressor_speed_pct": 82.4}},
		"pump":      {At: now, Data: map[string]any{"running": true, "active_program_name": "TemperatureUp", "flow_gpm": 30.2}},
	}
	st := buildStatus(now, latest, map[string]any{"timezone": "America/Regina", "preheat": true}, now.Add(-time.Hour))
	if st["doing"] != "Pre-heating for the 14:00 swim" {
		t.Errorf("doing = %v", st["doing"])
	}
	if pool := st["pool"].(map[string]any); pool["f"] != 83.3 || pool["age"] != "2 min ago" {
		t.Errorf("pool = %v", pool)
	}
	if probs := st["problems"].([]string); len(probs) != 1 || !strings.Contains(probs[0], "heat pump is offline") {
		t.Errorf("problems = %v", probs)
	}
	latest["thermostat"].Data["enabled"] = false
	if st := buildStatus(now, latest, map[string]any{}, now.Add(-time.Hour)); !strings.HasPrefix(st["doing"].(string), "Off") {
		t.Errorf("doing while disabled = %v", st["doing"])
	}
	if st := buildStatus(now.Add(10*time.Minute), latest, map[string]any{}, now.Add(-time.Hour)); !strings.Contains(strings.Join(st["problems"].([]string), " "), "No word from the robot") {
		t.Errorf("stale robot not reported: %v", st["problems"])
	}
}

func TestAllowedClaims(t *testing.T) {
	ok := map[string]any{"email": "a@b.c", "email_verified": true, "cognito:groups": []any{"x", "pool"}}
	if e, err := allowed(ok, "pool"); err != nil || e != "a@b.c" {
		t.Fatalf("allowed = %v %v", e, err)
	}
	for _, bad := range []map[string]any{
		{"email": "a@b.c", "email_verified": true, "cognito:groups": []any{"x"}},
		{"email": "a@b.c", "email_verified": true},
		{"email": "a@b.c", "email_verified": false, "cognito:groups": []any{"pool"}},
		{"cognito:groups": []any{"pool"}},
	} {
		if _, err := allowed(bad, "pool"); err == nil {
			t.Errorf("allowed(%v): want an error", bad)
		}
	}
}

func TestSignedLoginState(t *testing.T) {
	a, _ := newAuth(context.Background(), &Config{BaseURL: "http://localhost", DevUser: "x"})
	signed := a.sign([]byte(`{"s":"abc"}`))
	if b, ok := a.unsign(signed); !ok || string(b) != `{"s":"abc"}` {
		t.Fatal("unsign failed")
	}
	tampered := strings.Replace(signed, signed[:4], "eyJz", 1) + "x"
	if _, ok := a.unsign(tampered); ok {
		t.Fatal("tampered state accepted")
	}
}

func TestConfigRefusesDevModeOnARealSite(t *testing.T) {
	for _, c := range []Config{
		{Listen: "127.0.0.1:8090", BaseURL: "https://pool.example.com", DevUser: "x"},
		{Listen: "127.0.0.1:8090", BaseURL: "http://pool.example.com", DevUser: "x"},
		{Listen: "127.0.0.1:8090", BaseURL: "http://pool.example.com", Issuer: "i", ClientID: "c", ClientSecret: "s"},
		{Listen: "127.0.0.1:8090", BaseURL: "https://pool.example.com"},
		{Listen: "0.0.0.0:8099", BaseURL: "http://localhost:8099", DevUser: "x"},
		{Listen: ":8099", BaseURL: "http://localhost:8099", DevUser: "x"},
	} {
		if err := c.check(); err == nil {
			t.Errorf("%+v: want an error", c)
		}
	}
	good := Config{Listen: "127.0.0.1:8090", BaseURL: "https://pool.example.com", Issuer: "i", ClientID: "c", ClientSecret: "s"}
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !l.allow("ip") {
			t.Fatal("blocked too early")
		}
	}
	if l.allow("ip") || !l.allow("other") {
		t.Fatal("limiter")
	}
}

// The sampler refuses robot off: the thermostat, already off, is put back on.
func TestHalfAppliedOnOffIsUndone(t *testing.T) {
	s := newSite(t)
	s.login()
	s.robot.failOn, s.robot.failSubj = "set_enabled", samplerCmd
	if code, _ := s.post("/api/setting", map[string]any{"key": "enabled", "value": false}); code != http.StatusBadGateway {
		t.Fatalf("code = %d", code)
	}
	got := s.robot.commands()
	want := []string{
		thermostatCmd + ` {"command":"set_enabled","enabled":false}`,
		samplerCmd + ` {"command":"set_enabled","enabled":false}`,
		thermostatCmd + ` {"command":"set_enabled","enabled":true}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	cur, _ := s.store.Current()
	if v, _ := cur.lookup(p("thermostat.enabled")); v != true {
		t.Fatalf("robot.json enabled = %v", v)
	}
}

func TestLogoutNeedsToken(t *testing.T) {
	s := newSite(t)
	s.login()
	s.c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, _ := s.c.PostForm(s.srv.URL+"/logout", map[string][]string{"csrf": {"wrong"}})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("logout with a bad token = %d", res.StatusCode)
	}
	if code, _ := s.get("/api/status"); code != 200 {
		t.Fatal("logged out by a forged request")
	}
	res, _ = s.c.PostForm(s.srv.URL+"/logout", map[string][]string{"csrf": {s.csrf}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout = %d", res.StatusCode)
	}
	if code, _ := s.get("/api/status"); code != http.StatusUnauthorized {
		t.Fatal("still logged in after logout")
	}
}

func TestHistory(t *testing.T) {
	s := newSite(t)
	if code, _ := s.get("/api/history"); code != http.StatusUnauthorized {
		t.Fatalf("history without login = %d", code)
	}
	s.login()
	code, body := s.get("/api/history?range=6h")
	if code != 200 {
		t.Fatalf("history = %d %s", code, body)
	}
	var out struct {
		Range, Timezone string
		Step            int
		Series          []SeriesData
	}
	json.Unmarshal([]byte(body), &out)
	if out.Range != "6h" || out.Step != 120 || out.Timezone != "America/Regina" || len(out.Series) != 4 {
		t.Fatalf("history = %s", body)
	}
	if out.Series[0].Key != "pool" || len(out.Series[0].Points) != 2 || out.Series[0].Points[0][1] != 83.3 {
		t.Fatalf("pool series = %+v (want °F, 28.5 °C = 83.3 °F)", out.Series[0])
	}
	if out.Series[1].Key != "outlet" || out.Series[1].Points == nil {
		t.Fatalf("outlet series = %+v (want an empty list, not null)", out.Series[1])
	}
	s.robot.mu.Lock()
	q := strings.Join(s.robot.queries, "\n")
	s.robot.mu.Unlock()
	if !strings.Contains(q, "heat_pump_water_flowing[2m]") || !strings.Contains(q, "thermostat_pool_temp_c[2m]") {
		t.Fatalf("queries = %s", q)
	}
	// Cached for a minute: a second request does not query again.
	n := len(s.robot.queries)
	s.get("/api/history?range=6h")
	if len(s.robot.queries) != n {
		t.Fatal("history was not cached")
	}
	if code, _ := s.get("/api/history?range=1y"); code != http.StatusBadRequest {
		t.Fatal("an unknown range was accepted")
	}
}

// Just after the site starts, the robot's first state may not be in yet:
// that is not a problem to show.
func TestStatusRightAfterStart(t *testing.T) {
	now := time.Now()
	st := buildStatus(now, map[string]Reading{}, map[string]any{}, now.Add(-10*time.Second))
	if len(st["problems"].([]string)) != 0 || st["doing"] != "Waiting for the robot…" {
		t.Fatalf("status = %v", st)
	}
	st = buildStatus(now, map[string]Reading{}, map[string]any{}, now.Add(-5*time.Minute))
	if len(st["problems"].([]string)) != 1 {
		t.Fatalf("no warning 5 minutes in: %v", st["problems"])
	}
}

func TestStatusHeatPumpStopping(t *testing.T) {
	now := time.Now()
	th := func(power bool) map[string]Reading {
		return map[string]Reading{"thermostat": {At: now, Data: map[string]any{
			"enabled": false, "heat_pump_power": power, "heat_pump_held_off": !power}}}
	}
	st := buildStatus(now, th(true), map[string]any{}, now.Add(-time.Hour))
	if st["heat_pump_stopping"] != true || st["doing"] != "Off: robot disabled, turning the heat pump off" {
		t.Fatalf("heat pump still on: %v / %v", st["heat_pump_stopping"], st["doing"])
	}
	st = buildStatus(now, th(false), map[string]any{}, now.Add(-time.Hour))
	if st["heat_pump_stopping"] != false || st["doing"] != "Off: robot disabled, heat pump held off" {
		t.Fatalf("heat pump off: %v / %v", st["heat_pump_stopping"], st["doing"])
	}
}
