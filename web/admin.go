package main

// The Admin page: the robot's service state, its log (from the journal) and a
// restart button, so it can be looked after from anywhere.
//
// The log comes from `journalctl -u gorai-pool.service -o json` (the site's
// user is in the systemd-journal group). Each journal entry's MESSAGE is the
// robot's slog JSON line, or plain text (systemd's own "Started …" lines).
// Fields whose names look like secrets are blanked, though the robot logs none.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	logLinesDefault = 300
	logLinesMax     = 2000
	logOutputMax    = 8 << 20 // journalctl output read at most
)

// LogEntry is one line of the robot's log for the page.
type LogEntry struct {
	Cursor  string         `json:"cursor"`
	TS      int64          `json:"ts"` // unix ms
	Level   string         `json:"level"`
	Msg     string         `json:"msg"`
	Service string         `json:"service,omitempty"`
	Fields  map[string]any `json:"fields,omitempty"`
}

var secretKey = regexp.MustCompile(`(?i)passw|secret|token|api_?key|authoriz|bearer|cookie|credential`)

// handleLogs: GET /api/logs?lines=300 (the newest lines) or ?after=<cursor>
// (the lines since, for following).
func (s *Server) handleLogs(r *http.Request, _ *session) (any, int) {
	argv := strings.Fields(s.cfg.LogCmd)
	if len(argv) == 0 {
		return errReply(http.StatusServiceUnavailable, "the robot's log is not available here")
	}
	q := r.URL.Query()
	n := logLinesDefault
	if v := q.Get("lines"); v != "" {
		i, err := strconv.Atoi(v)
		if err != nil || i < 1 {
			return errReply(http.StatusBadRequest, "lines must be a positive number")
		}
		n = min(i, logLinesMax)
	}
	after := q.Get("after")
	if after != "" {
		// Cursors are journald's own (s=…;i=…;b=…;m=…;t=…;x=…): nothing else goes to journalctl.
		if len(after) > 512 || strings.ContainsAny(after, " \t\n\x00") || strings.HasPrefix(after, "-") {
			return errReply(http.StatusBadRequest, "bad cursor")
		}
		argv = append(argv, "--after-cursor="+after, "-n", strconv.Itoa(logLinesMax))
	} else {
		argv = append(argv, "-n", strconv.Itoa(n))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out, err := s.readCmd(ctx, argv)
	if err != nil {
		s.log.Warn("logs", "error", err)
		return errReply(http.StatusBadGateway, "could not read the robot's log")
	}
	entries := parseJournal(out)
	if entries == nil {
		entries = []LogEntry{}
	}
	reply := map[string]any{"status": "ok", "entries": entries}
	if vals, err := s.store.Values(); err == nil {
		if tz, _ := vals["timezone"].(string); tz != "" {
			reply["timezone"] = tz
		}
	}
	return reply, http.StatusOK
}

// parseJournal turns `journalctl -o json` output (one JSON object per line)
// into entries, oldest first.
func parseJournal(out []byte) []LogEntry {
	var entries []LogEntry
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var j map[string]any
		if json.Unmarshal(sc.Bytes(), &j) != nil {
			continue
		}
		e := LogEntry{Cursor: str(j["__CURSOR"]), Level: priorityLevel(str(j["PRIORITY"]))}
		if us, err := strconv.ParseInt(str(j["__REALTIME_TIMESTAMP"]), 10, 64); err == nil {
			e.TS = us / 1000
		}
		msg := journalMessage(j["MESSAGE"])
		var sl map[string]any
		if strings.HasPrefix(msg, "{") && json.Unmarshal([]byte(msg), &sl) == nil {
			e.Msg = str(sl["msg"])
			if lv := strings.ToLower(str(sl["level"])); lv != "" {
				e.Level = lv
			}
			e.Service = str(sl["service"])
			drop := []string{"time", "level", "msg", "service"}
			if e.Service == "" && str(sl["name"]) != "" {
				// A component (pump, heat pump): its name says which; component
				// and model add nothing.
				e.Service = str(sl["name"])
				drop = append(drop, "name", "component", "model")
			}
			for _, k := range drop {
				delete(sl, k)
			}
			if len(sl) > 0 {
				e.Fields = redact(sl).(map[string]any)
			}
		} else {
			e.Msg = msg
		}
		entries = append(entries, e)
	}
	return entries
}

// journalMessage: MESSAGE is a string, or an array of bytes when it is not
// valid UTF-8.
func journalMessage(v any) string {
	switch m := v.(type) {
	case string:
		return m
	case []any:
		b := make([]byte, 0, len(m))
		for _, x := range m {
			if f, ok := x.(float64); ok {
				b = append(b, byte(f))
			}
		}
		return strings.ToValidUTF8(string(b), "�")
	}
	return ""
}

func priorityLevel(p string) string {
	switch p {
	case "0", "1", "2", "3":
		return "error"
	case "4":
		return "warn"
	case "7":
		return "debug"
	}
	return "info"
}

func redact(v any) any {
	switch m := v.(type) {
	case map[string]any:
		for k, x := range m {
			if secretKey.MatchString(k) {
				m[k] = "•••"
			} else {
				m[k] = redact(x)
			}
		}
	case []any:
		for i, x := range m {
			m[i] = redact(x)
		}
	}
	return v
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// handleService: GET /api/service, the robot's systemd state.
func (s *Server) handleService(r *http.Request, _ *session) (any, int) {
	argv := strings.Fields(s.cfg.ServiceCmd)
	if len(argv) == 0 {
		return map[string]any{"status": "ok", "known": false}, http.StatusOK
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := s.readCmd(ctx, argv)
	if err != nil {
		s.log.Warn("service state", "error", err)
		return errReply(http.StatusBadGateway, "could not read the robot's service state")
	}
	p := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			p[k] = v
		}
	}
	st := map[string]any{"status": "ok", "known": true, "active": p["ActiveState"], "sub": p["SubState"]}
	if n, err := strconv.Atoi(p["NRestarts"]); err == nil {
		st["restarts"] = n
	}
	// --timestamp=unix: "@1796587200".
	if sec, err := strconv.ParseInt(strings.TrimPrefix(p["ActiveEnterTimestamp"], "@"), 10, 64); err == nil && sec > 0 {
		st["since"] = sec
	}
	if pid, err := strconv.Atoi(p["MainPID"]); err == nil && pid > 0 {
		st["pid"] = pid
	}
	return st, http.StatusOK
}

// handleRestart: POST /api/restart, asked to confirm first.
func (s *Server) handleRestart(r *http.Request, sess *session, body map[string]any) (any, int) {
	if body["confirm"] != true {
		return map[string]any{"status": "confirm", "action": "Restart the robot",
			"message": "Restart the robot now? " + restartNote}, http.StatusConflict
	}
	s.audit(sess, "robot_restart", map[string]any{})
	if err := s.restartRobot(r.Context()); err != nil {
		return errReply(http.StatusBadGateway, "restarting the robot failed: %v", err)
	}
	return map[string]any{"status": "ok", "message": "Robot restarting: back in a minute"}, http.StatusOK
}

// defaultReadCmd runs a command for its standard output (at most logOutputMax bytes).
func defaultReadCmd(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stdout limitedBuffer
	stdout.max = logOutputMax
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %v: %s", argv[0], err, lastLines(stderr.String(), 2))
	}
	return stdout.Bytes(), nil
}

// limitedBuffer keeps the first max bytes and drops the rest.
type limitedBuffer struct {
	bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
