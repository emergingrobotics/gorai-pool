// Command pool-watch is a live view of the gorai-pool robot on its NATS bus.
//
// It prints one readable line per meaningful change: pump state (on change, or
// once a minute while running), every heat pump poll, every hourly sample, and
// every event. Problems are flagged with "!!": a device going down, a sample
// that failed or was skipped, a heat pump that could not be turned back on, a
// pump alarm, and any device (or the robot itself) going quiet.
//
//	pool-watch -nats nats://localhost:4222
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
)

var color = isTerminal()

func paint(code, s string) string {
	if !color {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// quiet is how long a source may be silent before it is flagged.
var quiet = map[string]time.Duration{
	"robot (clock tick)": 3 * time.Minute,
	"pool pump":          4 * time.Minute,
	"heat pump":          6 * time.Minute,
}

type watcher struct {
	mu        sync.Mutex
	lastSeen  map[string]time.Time
	flagged   map[string]bool
	lastPump  string
	lastPumpT time.Time
	lastTherm string
}

func main() {
	url := flag.String("nats", "nats://localhost:4222", "NATS URL of the stack's bus")
	robot := flag.String("robot", "pool", "robot_id (first subject segment)")
	flag.Parse()

	w := &watcher{lastSeen: map[string]time.Time{}, flagged: map[string]bool{}}
	nc, err := nats.Connect(*url,
		nats.Name("pool-watch"),
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			line("!!", paint("31", fmt.Sprintf("lost the NATS bus: %v (reconnecting)", err)))
		}),
		nats.ReconnectHandler(func(c *nats.Conn) { line("ok", "reconnected to "+c.ConnectedUrl()) }),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot connect to %s: %v\n", *url, err)
		os.Exit(1)
	}
	defer nc.Close()

	p := "gorai." + *robot + "."
	_, err = nc.Subscribe(p+">", func(m *nats.Msg) {
		var v map[string]any
		if json.Unmarshal(m.Data, &v) != nil {
			return
		}
		switch subj := strings.TrimPrefix(m.Subject, p); {
		case subj == "clock.data":
			w.seen("robot (clock tick)")
			if v["minute"] == float64(0) {
				line("--", paint("2", fmt.Sprintf("%v %v:00 %v", v["date"], v["hour"], v["tz"])))
			}
		case subj == "pool-pump.data":
			w.seen("pool pump")
			w.pump(v)
		case subj == "heat-pump.data":
			w.seen("heat pump")
			line("HP", heat(v))
		case subj == "sampler.data":
			line("SM", sample(v))
		case subj == "thermostat.data":
			w.thermostat(v)
		case strings.HasSuffix(subj, ".event"):
			event(strings.TrimSuffix(subj, ".event"), v)
		}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	line("ok", fmt.Sprintf("watching %s> on %s  (pump changes, heat pump polls, samples, events; !! = needs attention)", p, nc.ConnectedUrl()))

	go func() {
		for range time.Tick(30 * time.Second) {
			w.checkQuiet()
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}

func (w *watcher) seen(src string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastSeen[src] = time.Now()
	if w.flagged[src] {
		w.flagged[src] = false
		line("ok", src+" is publishing again")
	}
}

func (w *watcher) checkQuiet() {
	w.mu.Lock()
	defer w.mu.Unlock()
	names := make([]string, 0, len(quiet))
	for n := range quiet {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, src := range names {
		last, ok := w.lastSeen[src]
		if !ok || w.flagged[src] || time.Since(last) < quiet[src] {
			continue
		}
		w.flagged[src] = true
		line("!!", paint("31", fmt.Sprintf("no %s messages for %s", src, time.Since(last).Round(time.Second))))
	}
}

// pump prints on a change of running/program/alarm, and otherwise at most once
// a minute while running (it publishes every few seconds then).
func (w *watcher) pump(v map[string]any) {
	running := v["running"] == true
	key := fmt.Sprintf("%v|%v|%v|%v", running, v["active_program_name"], v["alarm"], v["online"])
	w.mu.Lock()
	changed := key != w.lastPump
	due := running && time.Since(w.lastPumpT) >= time.Minute
	if changed || due {
		w.lastPump, w.lastPumpT = key, time.Now()
	}
	w.mu.Unlock()
	if !changed && !due {
		return
	}
	state := paint("2", "off")
	if running {
		state = paint("32", "RUNNING")
		if n, ok := v["active_program_name"].(string); ok {
			state += " " + n
		}
	}
	s := fmt.Sprintf("pump %s  %s  %s  %s", state, f(v["power_w"], "W"), f(v["flow_gpm"], "gpm"), f(v["speed_pct"], "%"))
	if v["online"] == false {
		s += "  " + paint("31", "OFFLINE")
	}
	if v["alarm"] == true {
		s += "  " + paint("31", fmt.Sprintf("ALARM bits=%v", v["alarm_bits"]))
	}
	line("PP", s)
}

func heat(v map[string]any) string {
	power := paint("2", "off")
	if v["power"] == true {
		power = "on"
	}
	water := "pool " + temp(v["pool_temp_c"])
	if _, ok := v["pool_temp_c"]; !ok {
		water = paint("2", fmt.Sprintf("no flow (inlet %s)", temp(v["inlet_temp_c"])))
	}
	s := fmt.Sprintf("heat %s %v/%v  %s  air %s  target %s  compressor %s",
		power, v["mode"], v["state"], water, temp(v["ambient_temp_c"]), temp(v["target_temp_c"]), onOff(v["compressor_running"]))
	s += compressor(v)
	if v["fault"] == true {
		s += "  " + paint("31", fmt.Sprintf("FAULT %v", v["faults"]))
	}
	return s
}

// compressor is the compressor speed as the app shows it: output frequency as a
// share of the maximum for the current direction, e.g. " 82% (70/85 Hz)".
// Empty when the compressor is stopped or the heat pump does not report it.
func compressor(v map[string]any) string {
	pct, ok := v["compressor_speed_pct"].(float64)
	if !ok || v["compressor_running"] != true {
		return ""
	}
	s := fmt.Sprintf(" %.0f%%", pct)
	if hz, ok := v["compressor_freq_hz"].(float64); ok {
		if max, ok := v["compressor_max_freq_hz"].(float64); ok {
			s += fmt.Sprintf(" (%.0f/%.0f Hz)", hz, max)
		}
	}
	return s
}

func sample(v map[string]any) string {
	ok := v["ok"] == true
	head := paint("32", "sample OK")
	if !ok {
		head = paint("31", "!! sample FAILED")
	}
	s := fmt.Sprintf("%s %v/%v  pool %s  inlet %s  outlet %s  pump %s %s",
		head, v["mode"], v["trigger"], temp(v["pool_temp_c"]), temp(v["inlet_temp_c"]), temp(v["outlet_temp_c"]),
		f(v["flow_gpm"], "gpm"), f(v["power_w"], "W"))
	if v["mode"] == "forced" {
		s += fmt.Sprintf("  run %ss", trim(v["run_s"]))
		if v["timed_out"] == true {
			s += paint("31", "  TIMED OUT")
		}
		if v["pump_stopped"] == false {
			s += paint("31", "  PUMP NOT STOPPED")
		}
		if v["heat_pump_was_on"] == true && v["heat_pump_restored"] != true {
			s += paint("31", "  HEAT PUMP NOT RESTORED")
		}
	}
	if e, ok := v["error"].(string); ok && e != "" {
		s += paint("31", "  error: "+e)
	}
	return s
}

// thermostat prints the thermostat's state when something in it changes (it
// publishes every minute).
func (w *watcher) thermostat(v map[string]any) {
	key := fmt.Sprintf("%v|%v|%v|%v|%v|%v|%v|%v|%v", v["ptt_f"], v["at_target"], v["filter_met"], v["pump_running"],
		v["in_swim_window"], v["in_no_swim_window"], v["heating_run"], v["preheating"], v["preheat_start_at_s"])
	w.mu.Lock()
	changed := key != w.lastTherm
	w.lastTherm = key
	w.mu.Unlock()
	if !changed {
		return
	}
	pool := "pool -"
	if c, ok := v["pool_temp_c"].(float64); ok {
		pool = "pool " + temp(c)
		if v["at_target"] == true {
			pool += paint("32", " (at target)")
		}
	}
	filter := fmt.Sprintf("filtered %s/%s today", hours(v["filter_s"]), hours(v["min_filter_s"]))
	s := fmt.Sprintf("thermostat PTT %v°F  %s  %s", trim(v["ptt_f"]), pool, filter)
	switch {
	case v["in_swim_window"] == true:
		s += "  swim window"
	case v["in_no_swim_window"] == true:
		s += "  no-swim window"
	}
	if v["heating_run"] == true {
		s += paint("33", "  HEATING")
	}
	s += preheat(v)
	line("TH", s)
}

// preheat describes the pre-heat in progress or planned for the next window.
func preheat(v map[string]any) string {
	clock := func(k string) string {
		f, _ := v[k].(float64)
		return time.Unix(int64(f), 0).Format("15:04")
	}
	if v["preheating"] == true {
		return paint("33", "  PRE-HEATING for "+clock("preheat_ready_by_s"))
	}
	if _, ok := v["preheat_start_at_s"].(float64); !ok {
		return ""
	}
	s := fmt.Sprintf("  preheat %s (%sh at %s°F/h) -> %s°F by %s", clock("preheat_start_at_s"), trim(v["preheat_need_h"]),
		trim(v["heat_rate_f_per_h"]), trim(v["expected_f_at_ready"]), clock("preheat_ready_by_s"))
	if v["preheat_short"] == true {
		s += " (short)"
	}
	return s
}

func hours(v any) string {
	s, _ := v.(float64)
	return trim(s/3600) + "h"
}

var alarming = map[string]bool{
	"source_down": true, "alarm": true, "sample_incomplete": true, "sample_skipped": true,
	"heat_pump_restore_failed": true, "stop_failed": true, "start_failed": true,
}

// boring events are already visible in the data lines.
var boring = map[string]bool{"sample_done": true, "state_change": true, "run_change": true, "program_change": true}

func event(src string, v map[string]any) {
	kind, _ := v["kind"].(string)
	if boring[kind] {
		return
	}
	var extra []string
	for _, k := range []string{"reason", "mode", "program", "program_name", "from", "to", "raised", "alarm_bits", "heat_pump_was_on",
		"ptt_f", "from_f", "to_f", "deferred", "start_at_or_below_f", "error"} {
		if x, ok := v[k]; ok {
			extra = append(extra, fmt.Sprintf("%s=%v", k, x))
		}
	}
	if c, ok := v["pool_temp_c"].(float64); ok {
		extra = append(extra, "pool="+temp(c))
	}
	if fs, ok := v["filter_s"]; ok {
		extra = append(extra, "filtered="+hours(fs)+"/"+hours(v["min_filter_s"]))
	}
	s := fmt.Sprintf("%s %s %s", src, kind, strings.Join(extra, " "))
	switch {
	case kind == "heat_pump_restore_failed":
		line("!!", paint("41;97", s+"  (heat pump may be OFF: check it)"))
	case alarming[kind] && !(kind == "alarm" && v["raised"] == false):
		line("!!", paint("31", s))
	case kind == "source_up":
		line("ok", paint("32", s))
	default:
		line("EV", s)
	}
}

func line(tag, s string) {
	fmt.Printf("%s %s %s\n", time.Now().Format("15:04:05"), tag, s)
}

func f(v any, unit string) string {
	if v == nil {
		return "-"
	}
	return trim(v) + unit
}

// temp shows a °C reading in both units, e.g. "30°C/86°F".
func temp(v any) string {
	c, ok := v.(float64)
	if !ok {
		return "-"
	}
	return trim(c) + "°C/" + trim(c*9/5+32) + "°F"
}

func trim(v any) string {
	if n, ok := v.(float64); ok {
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.1f", n), "0"), ".")
	}
	return fmt.Sprint(v)
}

func onOff(v any) string {
	if v == true {
		return "ON"
	}
	return "off"
}
