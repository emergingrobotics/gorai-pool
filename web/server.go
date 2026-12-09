package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Server is the web site.
type Server struct {
	cfg     *Config
	auth    *Auth
	store   *Store
	robot   Robot
	log     *slog.Logger
	pages   *template.Template
	now     func() time.Time
	runCmd  func(ctx context.Context, argv []string) ([]byte, error) // output and errors together
	readCmd func(ctx context.Context, argv []string) ([]byte, error) // standard output only

	charts     chartCache
	started    time.Time // when the site started: the robot's state takes up to a minute to arrive
	alertsMu   sync.Mutex
	alerts     []string
	alertsAt   time.Time
	alertsBusy bool
}

func newServer(cfg *Config, auth *Auth, store *Store, robot Robot, log *slog.Logger) (*Server, error) {
	pages, err := template.New("").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, auth: auth, store: store, robot: robot, log: log, pages: pages, now: time.Now, started: time.Now(),
		runCmd: func(ctx context.Context, argv []string) ([]byte, error) {
			return exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
		}, readCmd: defaultReadCmd}, nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /login", s.auth.handleLogin)
	mux.HandleFunc("GET /callback", s.auth.handleCallback)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /{$}", s.page("pool"))
	mux.HandleFunc("GET /settings", s.page("settings"))
	mux.HandleFunc("GET /admin", s.page("admin"))
	mux.HandleFunc("GET /api/status", s.api(s.handleStatus))
	mux.HandleFunc("GET /api/versions", s.api(s.handleVersions))
	mux.HandleFunc("GET /api/history", s.api(s.handleHistory))
	mux.HandleFunc("GET /api/logs", s.api(s.handleLogs))
	mux.HandleFunc("GET /api/service", s.api(s.handleService))
	mux.HandleFunc("POST /api/restart", s.change(s.handleRestart))
	mux.HandleFunc("POST /api/setting", s.change(s.handleSetting))
	mux.HandleFunc("POST /api/today", s.change(s.handleToday))
	mux.HandleFunc("POST /api/preheat-today", s.change(s.handlePreheatToday))
	mux.HandleFunc("POST /api/sample-now", s.change(s.handleSampleNow))
	mux.HandleFunc("POST /api/restore", s.change(s.handleRestore))
	return headers(mux)
}

// headers adds the security headers every response carries.
func headers(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("X-Frame-Options", "DENY")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

// logout needs the session's CSRF token (a form field), so another site
// cannot log people out.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sess := s.auth.session(r); sess != nil {
		tok := r.PostFormValue("csrf")
		if !s.auth.validToken(sess, tok) {
			http.Error(w, "the page is out of date: reload it", http.StatusForbidden)
			return
		}
	}
	s.auth.handleLogout(w, r)
}

// pageData is what the page templates get.
type pageData struct {
	Page     string
	User     string
	CSRF     string
	Settings []*settingView
	Groups   []string
}

type settingView struct {
	*Setting
	Value                any
	InMin, InMax, InStep float64 // the input's bounds, in what the page shows (°F for °C settings)
	ValueJSON            string
}

func newSettingView(st *Setting, v any) *settingView {
	sv := &settingView{Setting: st, Value: st.display(v), InMin: st.Min, InMax: st.Max, InStep: st.Step}
	if st.Type == tTempC {
		sv.InMin, sv.InMax, sv.InStep = math.Round(cToF(st.Min)), math.Round(cToF(st.Max)), 1
	}
	b, _ := json.Marshal(sv.Value)
	sv.ValueJSON = string(b)
	return sv
}

func (s *Server) page(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.auth.session(r)
		w.Header().Set("Cache-Control", "no-store")
		if sess == nil {
			s.render(w, "login.html", pageData{Page: "login"})
			return
		}
		vals, err := s.store.Values()
		if err != nil {
			http.Error(w, "cannot read robot.json: "+err.Error(), http.StatusInternalServerError)
			return
		}
		d := pageData{Page: name, User: sess.email, CSRF: sess.csrf}
		seen := map[string]bool{}
		for _, st := range catalog {
			if st.Page != name {
				continue
			}
			d.Settings = append(d.Settings, newSettingView(st, vals[st.Key]))
			if !seen[st.Group] {
				seen[st.Group] = true
				d.Groups = append(d.Groups, st.Group)
			}
		}
		s.render(w, name+".html", d)
	}
}

func (s *Server) render(w http.ResponseWriter, name string, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages.ExecuteTemplate(w, name, d); err != nil {
		s.log.Error("render", "page", name, "error", err)
	}
}

// api wraps a read-only JSON handler: a session is required.
func (s *Server) api(h func(r *http.Request, sess *session) (any, int)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.auth.session(r)
		if sess == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"status": "error", "error": "please log in again"})
			return
		}
		v, code := h(r, sess)
		writeJSON(w, code, v)
	}
}

// change wraps a handler that changes something: session, CSRF token and a
// small JSON body.
func (s *Server) change(h func(r *http.Request, sess *session, body map[string]any) (any, int)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := s.auth.session(r)
		if sess == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"status": "error", "error": "please log in again"})
			return
		}
		if s.cfg.ReadOnly {
			writeJSON(w, http.StatusForbidden, map[string]any{"status": "error", "error": "this is a read-only preview: nothing was changed"})
			return
		}
		if !s.auth.checkCSRF(r, sess) {
			writeJSON(w, http.StatusForbidden, map[string]any{"status": "error", "error": "the page is out of date: reload it"})
			return
		}
		body := map[string]any{}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "error": "bad request"})
			return
		}
		v, code := h(r, sess, body)
		writeJSON(w, code, v)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errReply(code int, format string, a ...any) (any, int) {
	return map[string]any{"status": "error", "error": fmt.Sprintf(format, a...)}, code
}

const restartNote = "This restarts the robot: it takes a startup sample (the pump runs ~5 minutes), and a heating run in progress carries on."

// handleSetting changes one managed setting: checked, sent to the robot live
// when it can take it, written to robot.json (a new version), and the robot
// restarted when it cannot.
func (s *Server) handleSetting(r *http.Request, sess *session, body map[string]any) (any, int) {
	key, _ := body["key"].(string)
	st := settingByKey(key)
	if st == nil {
		return errReply(http.StatusBadRequest, "unknown setting %q", key)
	}
	v, err := st.normalize(body["value"])
	if err != nil {
		return errReply(http.StatusBadRequest, "%v", err)
	}
	if !st.IsLive() && body["confirm"] != true {
		return map[string]any{"status": "confirm", "message": restartNote}, http.StatusConflict
	}
	values := map[path]any{}
	for _, pp := range st.Paths {
		values[pp] = v
	}
	ctx := r.Context()
	pend, changes, unlock, err := s.store.Prepare(ctx, values, sess.email, "set "+st.Key)
	if errors.Is(err, errNoChange) && st.IsLive() {
		// robot.json already says so; make sure the running robot does too
		// (it may have been changed live and restarted since).
		for _, lc := range st.Live {
			if _, err := s.robot.Command(ctx, lc.subject, lc.payload(v)); err != nil {
				return errReply(http.StatusBadGateway, "%s: %v", st.Label, err)
			}
		}
		return map[string]any{"status": "ok", "message": st.Label + ": " + st.describe(jsonValue(v))}, http.StatusOK
	}
	if errors.Is(err, errNoChange) {
		return map[string]any{"status": "ok", "message": st.Label + " is already " + st.describe(jsonValue(v))}, http.StatusOK
	}
	if err != nil {
		return errReply(http.StatusBadRequest, "%v", err)
	}
	old := st.Default
	if pend.old != nil {
		if ov, ok := pend.old.lookup(st.Paths[0]); ok {
			old = ov
		}
	}
	for i, lc := range st.Live {
		if _, err := s.robot.Command(ctx, lc.subject, lc.payload(v)); err != nil {
			pend.abort()
			unlock()
			// The commands that went through are put back, so the robot is
			// not left half-changed (thermostat off, sampler on).
			var undo []string
			for _, done := range st.Live[:i] {
				if _, uerr := s.robot.Command(context.WithoutCancel(ctx), done.subject, done.payload(old)); uerr != nil {
					undo = append(undo, fmt.Sprintf("%s (%v)", done.subject, uerr))
				}
			}
			if len(undo) > 0 {
				s.log.Error("live setting half applied", "setting", st.Key, "error", err, "undo_failed", strings.Join(undo, "; "))
				return errReply(http.StatusBadGateway, "%s: %v; putting the earlier part back also failed (%s): the robot is half-changed, try again",
					st.Label, err, strings.Join(undo, "; "))
			}
			return errReply(http.StatusBadGateway, "%s: %v", st.Label, err)
		}
	}
	version, err := pend.commit()
	unlock()
	if err != nil {
		return errReply(http.StatusInternalServerError, "%v", err)
	}
	out := map[string]any{"status": "ok", "version": version, "restart": !st.IsLive(),
		"message": fmt.Sprintf("%s: %s", st.Label, st.describe(jsonValue(v)))}
	s.audit(sess, "setting_changed", map[string]any{"setting": st.Key, "changes": changes, "version": version, "restart": !st.IsLive()})
	if !st.IsLive() {
		if err := s.restartRobot(ctx); err != nil {
			out["status"] = "error"
			out["error"] = "saved, but restarting the robot failed: " + err.Error()
			return out, http.StatusInternalServerError
		}
		out["message"] = out["message"].(string) + " (robot restarting: back in a minute)"
	}
	return out, http.StatusOK
}

// jsonValue makes a normalized value look like one read back from JSON.
func jsonValue(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func (s *Server) restartRobot(ctx context.Context) error {
	argv := strings.Fields(s.cfg.RestartCmd)
	if len(argv) == 0 {
		return errors.New("no restart command")
	}
	// The default command does not wait for the restart (systemctl --no-block):
	// stopping the robot can take minutes while a sample cleans up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	out, err := s.runCmd(ctx, argv)
	if err != nil {
		return fmt.Errorf("%v: %s", err, lastLines(string(out), 2))
	}
	return nil
}

func (s *Server) audit(sess *session, kind string, fields map[string]any) {
	fields["user"] = sess.email
	s.robot.Event(kind, fields)
	args := []any{"user", sess.email}
	for k, v := range fields {
		if k != "user" {
			args = append(args, k, v)
		}
	}
	s.log.Info(kind, args...)
}

// handleToday sets today's swimming windows (an override that ends at
// midnight), "none" for no swimming today, or clears the override.
func (s *Server) handleToday(r *http.Request, sess *session, body map[string]any) (any, int) {
	var payload map[string]any
	switch {
	case body["clear"] == true:
		payload = map[string]any{"command": "clear_swim_today"}
	default:
		ws, err := normalizeWindows(body["windows"])
		if err != nil {
			return errReply(http.StatusBadRequest, "%v", err)
		}
		for _, w := range ws {
			a, b, _ := strings.Cut(w, "-")
			if clockMinute(b) < clockMinute(a) {
				return errReply(http.StatusBadRequest, "%s crosses midnight: today's windows must end today", w)
			}
		}
		payload = map[string]any{"command": "set_swim_today", "windows": ws}
	}
	reply, err := s.robot.Command(r.Context(), thermostatCmd, payload)
	if err != nil {
		return errReply(http.StatusBadGateway, "%v", err)
	}
	s.audit(sess, "swim_today", map[string]any{"command": payload["command"], "windows": payload["windows"]})
	msg := "Back to the every-day windows today"
	if ws, _ := reply["swim_windows"].([]any); payload["command"] == "set_swim_today" {
		if len(ws) == 0 {
			msg = "No swimming today"
		} else {
			msg = "Today: " + joinAny(ws)
		}
	}
	return map[string]any{"status": "ok", "message": msg}, http.StatusOK
}

func joinAny(xs []any) string {
	parts := make([]string, 0, len(xs))
	for _, x := range xs {
		parts = append(parts, fmt.Sprint(x))
	}
	return strings.Join(parts, ", ")
}

func (s *Server) handlePreheatToday(r *http.Request, sess *session, body map[string]any) (any, int) {
	set, ok := body["set"].(bool)
	if !ok {
		return errReply(http.StatusBadRequest, `want "set": true or false`)
	}
	if _, err := s.robot.Command(r.Context(), thermostatCmd, map[string]any{"command": "preheat_today", "set": set}); err != nil {
		return errReply(http.StatusBadGateway, "%v", err)
	}
	s.audit(sess, "preheat_today", map[string]any{"set": set})
	msg := "Pre-heating skipped today"
	if set {
		msg = "Pre-heating back on today"
	}
	return map[string]any{"status": "ok", "message": msg}, http.StatusOK
}

func (s *Server) handleSampleNow(r *http.Request, sess *session, _ map[string]any) (any, int) {
	if _, err := s.robot.Command(r.Context(), samplerCmd, map[string]any{"command": "sample_now"}); err != nil {
		return errReply(http.StatusBadGateway, "%v", err)
	}
	s.audit(sess, "sample_now", map[string]any{})
	return map[string]any{"status": "ok", "message": "Sampling now: the reading arrives in about 6 minutes"}, http.StatusOK
}

func (s *Server) handleVersions(r *http.Request, _ *session) (any, int) {
	vs, err := s.store.Versions(50)
	if err != nil {
		return errReply(http.StatusInternalServerError, "%v", err)
	}
	if vs == nil {
		vs = []Version{}
	}
	return map[string]any{"status": "ok", "versions": vs}, http.StatusOK
}

func (s *Server) handleRestore(r *http.Request, sess *session, body map[string]any) (any, int) {
	name, _ := body["version"].(string)
	if body["confirm"] != true {
		return map[string]any{"status": "confirm", "message": "Put the settings of " + name + " back? Robot on/off stays as it is. " + restartNote}, http.StatusConflict
	}
	pend, changes, skipped, unlock, err := s.store.PrepareRestore(r.Context(), name, sess.email)
	if errors.Is(err, errNoChange) {
		return map[string]any{"status": "ok", "message": "Those are the settings in use already"}, http.StatusOK
	}
	if err != nil {
		return errReply(http.StatusBadRequest, "%v", err)
	}
	version, err := pend.commit()
	unlock()
	if err != nil {
		return errReply(http.StatusInternalServerError, "%v", err)
	}
	s.audit(sess, "settings_restored", map[string]any{"from_version": name, "changes": changes, "version": version, "skipped": skipped})
	out := map[string]any{"status": "ok", "version": version, "changes": changes, "skipped": skipped,
		"message": fmt.Sprintf("Settings of %s restored (%d changed); robot restarting", name, len(changes))}
	if err := s.restartRobot(r.Context()); err != nil {
		out["status"] = "error"
		out["error"] = "restored, but restarting the robot failed: " + err.Error()
		return out, http.StatusInternalServerError
	}
	return out, http.StatusOK
}

// ---- status --------------------------------------------------------------

func (s *Server) handleStatus(r *http.Request, sess *session) (any, int) {
	vals, err := s.store.Values()
	if err != nil {
		return errReply(http.StatusInternalServerError, "cannot read robot.json: %v", err)
	}
	st := buildStatus(s.now(), s.robot.Latest(), vals, s.started)
	st["user"] = sess.email
	alerts := s.firing(r.Context())
	st["alerts"] = alerts
	if len(alerts) > 0 {
		st["problems"] = append(st["problems"].([]string), "Alert firing: "+strings.Join(alerts, ", "))
	}
	return st, http.StatusOK
}

// firing answers from a cache and refreshes it in the background, one
// refresh at a time, so a slow vmalert never holds up the status.
func (s *Server) firing(_ context.Context) []string {
	s.alertsMu.Lock()
	defer s.alertsMu.Unlock()
	if !s.alertsBusy && s.now().Sub(s.alertsAt) >= 30*time.Second {
		s.alertsBusy = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			a, err := s.robot.Alerts(ctx)
			if err != nil {
				s.log.Warn("alerts", "error", err)
			}
			s.alertsMu.Lock()
			defer s.alertsMu.Unlock()
			s.alertsBusy = false
			if err == nil {
				if a == nil {
					a = []string{}
				}
				s.alerts = a
			}
			s.alertsAt = s.now()
		}()
	}
	if s.alerts == nil {
		return []string{}
	}
	return s.alerts
}

func num(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

// buildStatus turns the robot's latest messages into what page 1 shows.
func buildStatus(now time.Time, latest map[string]Reading, vals map[string]any, started time.Time) map[string]any {
	tz, _ := vals["timezone"].(string)
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		loc = time.UTC
	}
	clock := func(unix float64) string { return time.Unix(int64(unix), 0).In(loc).Format("15:04") }
	th := latest["thermostat"].Data
	hp := latest["heat_pump"].Data
	pump := latest["pump"].Data
	sample := latest["sample"].Data
	problems := []string{}

	out := map[string]any{"now": now.In(loc).Format("15:04"), "timezone": loc.String()}
	enabled := true
	if v, ok := vals["enabled"].(bool); ok {
		enabled = v
	}
	if v, ok := th["enabled"].(bool); ok {
		enabled = v
	}
	out["enabled"] = enabled
	// Switched off but the heat pump not off yet: the robot waits for a sample
	// to end, or for 5 minutes since its last power command.
	stopping := !enabled && th["heat_pump_power"] == true
	out["heat_pump_stopping"] = stopping

	// Robot health.
	if th == nil && now.Sub(started) > 2*time.Minute {
		problems = append(problems, "No word from the robot since the site started: is it running?")
	} else if age := now.Sub(latest["thermostat"].At); th != nil && age > 3*time.Minute {
		problems = append(problems, fmt.Sprintf("No word from the robot for %s: is it running?", age.Round(time.Minute)))
	}
	if hp != nil && hp["online"] == false {
		problems = append(problems, "The heat pump is offline in the Aqua Temp cloud")
	}
	if pump != nil && pump["online"] == false {
		problems = append(problems, "The pool pump is offline in Pentair Home")
	}

	// Pool.
	if c, ok := num(th["pool_temp_c"]); ok {
		pool := map[string]any{"f": round(cToF(c), 0.1), "c": c}
		if age, ok := num(th["pool_temp_age_s"]); ok {
			pool["age"] = ago(time.Duration(age) * time.Second)
		}
		pool["at_target"] = th["at_target"] == true
		out["pool"] = pool
	}
	if f, ok := num(th["ptt_f"]); ok {
		out["ptt_f"] = f
	} else if f, ok := vals["ptt_f"].(float64); ok {
		out["ptt_f"] = f
	}

	// Pump.
	if pump != nil {
		p := map[string]any{"running": pump["running"] == true}
		if n, _ := pump["active_program_name"].(string); n != "" {
			p["program"] = n
		}
		if f, ok := num(pump["flow_gpm"]); ok {
			p["flow_gpm"] = math.Round(f)
		}
		if f, ok := num(pump["power_w"]); ok {
			p["power_w"] = math.Round(f)
		}
		out["pump"] = p
	}
	// Heat pump.
	if hp != nil {
		h := map[string]any{"power": hp["power"] == true, "state": hp["state"], "compressor": hp["compressor_running"] == true}
		if f, ok := num(hp["compressor_speed_pct"]); ok && hp["compressor_running"] == true {
			h["compressor_pct"] = math.Round(f)
		}
		if f, ok := num(hp["target_temp_c"]); ok {
			h["target_f"] = math.Round(cToF(f))
		}
		if f, ok := num(hp["ambient_temp_c"]); ok {
			h["air_f"] = math.Round(cToF(f))
		}
		h["held_off"] = th["heat_pump_held_off"] == true
		if w, ok := th["heat_pump_wanted"].(bool); ok {
			h["wanted"] = w
		}
		out["heat_pump"] = h
	}

	// What the robot is doing, in words.
	running := pump != nil && pump["running"] == true
	program, _ := pump["active_program_name"].(string)
	var doing string
	switch {
	case stopping:
		doing = "Off: robot disabled, turning the heat pump off"
	case !enabled:
		doing = "Off: robot disabled, heat pump held off"
	case th["preheating"] == true:
		ready, _ := num(th["preheat_ready_by_s"])
		doing = "Pre-heating for the " + clock(ready) + " swim"
	case th["heating_run"] == true:
		doing = "Heating"
	case th["filtering"] == true:
		doing = "Filtering"
	case running && program == "Gorai":
		doing = "Taking a sample"
	case running:
		doing = "Pump running (" + program + ")"
	case th == nil:
		doing = "Waiting for the robot…"
	default:
		doing = "Idle"
	}
	out["doing"] = doing

	// Swimming windows.
	out["swim_every_day"] = vals["swim_windows"]
	if ws, ok := th["swim_windows"].([]any); ok {
		out["swim_today"] = ws
	}
	out["swim_override"] = th["swim_override"] == true
	out["in_swim_window"] = th["in_swim_window"] == true

	// Pre-heat plan.
	pre := map[string]any{"on": vals["preheat"] == true, "skipped_today": th["preheat_skipped_today"] == true}
	if start, ok := num(th["preheat_start_at_s"]); ok && enabled {
		ready, _ := num(th["preheat_ready_by_s"])
		exp, _ := num(th["expected_f_at_ready"])
		text := fmt.Sprintf("Pre-heats from %s to be about %.0f°F by %s", clock(start), exp, clock(ready))
		if th["preheat_short"] == true {
			text += " (short of the swimming temperature: the gap is too big)"
		}
		pre["text"] = text
	}
	out["preheat"] = pre

	// Last sample.
	if sample != nil {
		smp := map[string]any{"ok": sample["ok"] == true, "mode": sample["mode"]}
		if ts, err := time.Parse(time.RFC3339, fmt.Sprint(sample["ts"])); err == nil {
			smp["age"] = ago(now.Sub(ts))
		}
		out["sample"] = smp
	}
	out["problems"] = problems
	return out
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%.1f h ago", d.Hours())
	}
}
