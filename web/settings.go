package main

// The settings the site manages: where each lives in robot.json, how it is
// shown and checked, and whether the robot can take it live (a NATS command)
// or must restart. The robot's own checks (gorai-pool check-config) are the
// final word; these give quick, plain answers in the form.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Kinds of setting.
const (
	tBool     = "bool"
	tNumber   = "number"
	tInt      = "int"
	tDuration = "duration"
	tString   = "string"
	tWindows  = "windows"
	tTempF    = "tempF" // stored in °F
	tTempC    = "tempC" // stored in °C, shown in °F
	tTimezone = "timezone"
)

// liveCommand is a NATS command that applies a setting without a restart.
type liveCommand struct {
	subject string
	payload func(v any) map[string]any
}

// Setting is one thing people can change.
type Setting struct {
	Key   string // the form's name for it
	Label string
	Help  string
	Group string
	Page  string // "pool" or "settings"
	Type  string
	Unit  string // shown after the input (numbers and durations)
	Paths []path // where it is stored; the first is read for the current value
	Min   float64
	Max   float64
	Step  float64
	// MinDur/MaxDur bound durations (0 = no bound).
	MinDur, MaxDur time.Duration
	Live           []liveCommand // nil: applying it restarts the robot
	// Default is the value the robot uses when robot.json has none (a live
	// setting's rollback sends it).
	Default any
	// NoRestore: restoring an old version leaves it as it is (robot on/off:
	// undoing a temperature change must not switch the robot back on).
	NoRestore bool
}

// IsLive reports whether the robot takes the setting without a restart.
func (s *Setting) IsLive() bool { return len(s.Live) > 0 }

func cmd(subject, command, field string) liveCommand {
	return liveCommand{subject: subject, payload: func(v any) map[string]any {
		return map[string]any{"command": command, field: v}
	}}
}

const (
	thermostatCmd = "gorai.pool.thermostat.command"
	samplerCmd    = "gorai.pool.sampler.command"
)

func p(s string) path {
	pp, err := parsePath(s)
	if err != nil {
		panic(err)
	}
	return pp
}

// catalog is every managed setting, in page order.
var catalog = []*Setting{
	// Page 1.
	{Key: "enabled", Label: "Robot", Help: "Off = hands-off: the robot keeps recording but runs no pump program, takes no samples and holds the heat pump off.",
		Group: "Pool", Page: "pool", Type: tBool, Paths: []path{p("thermostat.enabled"), p("sampler.enabled")},
		Live:    []liveCommand{cmd(thermostatCmd, "set_enabled", "enabled"), cmd(samplerCmd, "set_enabled", "enabled")},
		Default: true, NoRestore: true},
	{Key: "ptt_f", Label: "Swimming temperature", Help: "The pool is heated to this and no further.",
		Group: "Pool", Page: "pool", Type: tTempF, Unit: "°F", Paths: []path{p("thermostat.ptt_f")}, Min: 60, Max: 104, Step: 0.5,
		Live: []liveCommand{cmd(thermostatCmd, "set_ptt", "f")}},
	{Key: "swim_windows", Label: "Swimming windows, every day", Help: "When people swim. The pool is heated for these, and pre-heated before them.",
		Group: "Pool", Page: "pool", Type: tWindows, Paths: []path{p("thermostat.swim_windows")},
		Live: []liveCommand{cmd(thermostatCmd, "set_swim_windows", "windows")}, Default: []string{}},

	// Page 2: thermostat.
	{Key: "hptt_c", Label: "Heat pump target", Help: "The heat pump's own target, kept well above the swimming temperature so it heats at full speed. The robot stops the pump at the swimming temperature.",
		Group: "Heating", Page: "settings", Type: tTempC, Unit: "°F", Paths: []path{p("thermostat.hptt_c")}, Min: 10, Max: 40, Step: 0.5,
		Live: []liveCommand{cmd(thermostatCmd, "set_hptt", "c")}, Default: 0.0},
	{Key: "restart_margin_f", Label: "Re-heat when this far below", Help: "In a swimming window, heating starts again once the pool is this far below the swimming temperature.",
		Group: "Heating", Page: "settings", Type: tNumber, Unit: "°F", Paths: []path{p("thermostat.restart_margin_f")}, Min: 0, Max: 10, Step: 0.5},
	{Key: "heat_program", Label: "Heating pump program", Help: "The Pentair program the robot runs to heat, and to filter (a manual program: it runs until stopped).",
		Group: "Heating", Page: "settings", Type: tString, Paths: []path{p("thermostat.heat_program")}},
	{Key: "no_swim_windows", Label: "Never-swimming windows", Help: "Nobody swims: any pump program is stopped once the day's filtration is done (except the robot's own pre-heat).",
		Group: "Heating", Page: "settings", Type: tWindows, Paths: []path{p("thermostat.no_swim_windows")}},
	{Key: "filter_windows", Label: "Filtration windows", Help: "Each day the pump runs as long as these windows add up to (e.g. 10:00-14:00 = 4 h), heat pump off. Time the pump already ran that day (heating, samples) counts, so the robot only starts filtering in a window if the day is short, and stops once it is met. No program is stopped before then. Windows must not cross midnight. Empty = no daily minimum.",
		Group: "Filtration", Page: "settings", Type: tWindows, Paths: []path{p("thermostat.filter_windows")}},

	// Pre-heating.
	{Key: "preheat", Label: "Pre-heat", Help: "Start heating early so the pool is at temperature when a swimming window opens.",
		Group: "Pre-heating", Page: "settings", Type: tBool, Paths: []path{p("thermostat.preheat")}},
	{Key: "heat_rate_f_per_h", Label: "Starting heating rate", Help: "How fast the pool warms, until the robot has learned it from its own runs.",
		Group: "Pre-heating", Page: "settings", Type: tNumber, Unit: "°F/h", Paths: []path{p("thermostat.heat_rate_f_per_h")}, Min: 0.1, Max: 3, Step: 0.05},
	{Key: "preheat_margin", Label: "Safety margin", Help: "The estimated heating time is multiplied by this.",
		Group: "Pre-heating", Page: "settings", Type: tNumber, Unit: "×", Paths: []path{p("thermostat.preheat_margin")}, Min: 1, Max: 3, Step: 0.05},
	{Key: "preheat_max", Label: "Longest pre-heat", Help: "Never start more than this before a window (heating at night barely beats the losses).",
		Group: "Pre-heating", Page: "settings", Type: tDuration, Paths: []path{p("thermostat.preheat_max")}, MaxDur: 12 * time.Hour},

	// Hourly sample.
	{Key: "sample_program", Label: "Sample pump program", Help: "The Pentair program an hourly sample runs while the pump is otherwise off.",
		Group: "Hourly sample", Page: "settings", Type: tString, Paths: []path{p("sampler.program")}},
	{Key: "at_minute", Label: "Minute of the hour", Help: "When the hourly sample runs.",
		Group: "Hourly sample", Page: "settings", Type: tInt, Paths: []path{p("sampler.at_minute")}, Min: 0, Max: 59, Step: 1},
	{Key: "sample_max_wait", Label: "Longest sample", Help: "A sample gives up after this.",
		Group: "Hourly sample", Page: "settings", Type: tDuration, Paths: []path{p("sampler.max_wait")}, MinDur: 30 * time.Second, MaxDur: 30 * time.Minute},
	{Key: "sample_min_flow_time", Label: "Sample flow before reading", Help: "Water flows this long before the temperature counts (pipe water first).",
		Group: "Hourly sample", Page: "settings", Type: tDuration, Paths: []path{p("sampler.min_flow_time")}, MaxDur: 30 * time.Minute},
	{Key: "heat_pump_refresh", Label: "Heat pump refresh during a sample", Help: "How often a sample asks the heat pump for a fresh reading.",
		Group: "Hourly sample", Page: "settings", Type: tDuration, Paths: []path{p("sampler.heat_pump_refresh")}, MinDur: 30 * time.Second},
	{Key: "sample_on_start", Label: "Sample when the robot starts", Help: "Take a sample right after a restart instead of waiting for the hour.",
		Group: "Hourly sample", Page: "settings", Type: tBool, Paths: []path{p("sampler.sample_on_start")}},
	{Key: "no_sample_windows", Label: "No-sample windows", Help: "No hourly sample starts the pump in these windows (e.g. 20:00-08:00 overnight). Samples while the pump runs anyway, and Sample now, still happen; air temperature is logged all the time. They must stay clear of the swimming windows and the pre-heat before them.",
		Group: "Hourly sample", Page: "settings", Type: tWindows, Paths: []path{p("sampler.no_sample_windows")}},

	// Readings and timing.
	{Key: "min_flow_time", Label: "Flow before a reading counts", Help: "While the pump runs, a pool temperature counts only after water has flowed this long.",
		Group: "Readings", Page: "settings", Type: tDuration, Paths: []path{p("thermostat.min_flow_time")}, MaxDur: time.Hour},
	{Key: "max_reading_age", Label: "Oldest reading acted on", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("thermostat.max_reading_age")}, MinDur: time.Minute, MaxDur: time.Hour},
	{Key: "max_sample_age", Label: "Oldest sample that starts heating", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("thermostat.max_sample_age")}, MinDur: 10 * time.Minute, MaxDur: 6 * time.Hour},
	{Key: "stop_cooldown", Label: "Wait after a stop", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("thermostat.stop_cooldown")}, MinDur: 30 * time.Second, MaxDur: time.Hour},
	{Key: "start_cooldown", Label: "Wait after a start", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("thermostat.start_cooldown")}, MinDur: time.Minute, MaxDur: time.Hour},
	{Key: "pump_poll", Label: "Pump polling", Help: "How often the pump is read from Pentair's cloud.", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("pool-pump.poll_interval")}, MinDur: 10 * time.Second, MaxDur: 10 * time.Minute},
	{Key: "heat_pump_poll", Label: "Heat pump polling", Help: "How often the heat pump is read from the Aqua Temp cloud.", Group: "Readings", Page: "settings", Type: tDuration,
		Paths: []path{p("heat-pump.poll_interval")}, MinDur: 30 * time.Second, MaxDur: 10 * time.Minute},
	{Key: "timezone", Label: "Time zone", Help: "The pool's local time, for every window and the daily filtration.", Group: "Readings", Page: "settings", Type: tTimezone,
		Paths: []path{p("thermostat.timezone"), p("clock.timezone"), p("sampler.timezone")}},
}

func settingByKey(k string) *Setting {
	for _, s := range catalog {
		if s.Key == k {
			return s
		}
	}
	return nil
}

// managedPaths is every path the site writes.
func managedPaths() []path {
	var out []path
	for _, s := range catalog {
		out = append(out, s.Paths...)
	}
	return out
}

func settingForPath(pp path) *Setting {
	for _, s := range catalog {
		for _, sp := range s.Paths {
			if sp == pp {
				return s
			}
		}
	}
	return nil
}

func fToC(f float64) float64 { return (f - 32) * 5 / 9 }
func cToF(c float64) float64 { return c*9/5 + 32 }

// round rounds to a multiple of step (0.1, 0.5, 1), without 83.30000000000001.
func round(f float64, step float64) float64 {
	inv := math.Round(1 / step)
	return math.Round(f*inv) / inv
}

// normalize turns what the form sent into the value stored in robot.json, or
// an error saying what is wrong. Temperatures in °C arrive in °F (the page
// shows °F first) and are stored in °C to 0.1°.
func (s *Setting) normalize(in any) (any, error) {
	switch s.Type {
	case tBool:
		switch v := in.(type) {
		case bool:
			return v, nil
		case string:
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("%s: want on or off", s.Label)
			}
			return b, nil
		}
		return nil, fmt.Errorf("%s: want on or off", s.Label)
	case tNumber, tInt, tTempF, tTempC:
		f, err := toFloat(in)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", s.Label, err)
		}
		if s.Type == tTempC {
			f = math.Round(fToC(f)*10) / 10
		}
		if s.Type == tInt && f != math.Trunc(f) {
			return nil, fmt.Errorf("%s: want a whole number", s.Label)
		}
		if f < s.Min || f > s.Max {
			lo, hi, unit := s.Min, s.Max, s.Unit
			if s.Type == tTempC {
				lo, hi = math.Round(cToF(s.Min)), math.Round(cToF(s.Max))
			}
			return nil, fmt.Errorf("%s: must be between %g and %g%s", s.Label, lo, hi, spaced(unit))
		}
		if s.Type == tInt {
			return int(f), nil
		}
		return f, nil
	case tDuration:
		str, ok := in.(string)
		if !ok {
			return nil, fmt.Errorf("%s: want a duration like 5m or 1h30m", s.Label)
		}
		str = strings.TrimSpace(str)
		d, err := time.ParseDuration(str)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a duration like 5m or 1h30m", s.Label, str)
		}
		if d < s.MinDur || (s.MaxDur > 0 && d > s.MaxDur) || d < 0 {
			if s.MaxDur > 0 {
				return nil, fmt.Errorf("%s: must be between %s and %s", s.Label, s.MinDur, s.MaxDur)
			}
			return nil, fmt.Errorf("%s: must be at least %s", s.Label, s.MinDur)
		}
		return shortDuration(d), nil
	case tString:
		str, ok := in.(string)
		str = strings.TrimSpace(str)
		if !ok || str == "" || len(str) > 64 || strings.ContainsAny(str, "\"\\\n\r\t") {
			return nil, fmt.Errorf("%s: want a name (letters, numbers, spaces)", s.Label)
		}
		return str, nil
	case tTimezone:
		str, ok := in.(string)
		if !ok {
			return nil, fmt.Errorf("%s: want a zone like America/Regina", s.Label)
		}
		str = strings.TrimSpace(str)
		if _, err := time.LoadLocation(str); err != nil || str == "" || str == "Local" {
			return nil, fmt.Errorf("%s: %q is not a time zone like America/Regina", s.Label, str)
		}
		return str, nil
	case tWindows:
		return normalizeWindows(in)
	}
	return nil, fmt.Errorf("unknown setting type %s", s.Type)
}

func spaced(unit string) string {
	if unit == "" || strings.HasPrefix(unit, "°") {
		return unit
	}
	return " " + unit
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, fmt.Errorf("not a number")
		}
		return x, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("%q is not a number", x)
		}
		return f, nil
	}
	return 0, fmt.Errorf("not a number")
}

// normalizeWindows checks "HH:MM-HH:MM" windows and returns them sorted by
// start, as []string. They must not overlap each other.
func normalizeWindows(in any) ([]string, error) {
	var items []string
	switch x := in.(type) {
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("windows: want \"HH:MM-HH:MM\" strings")
			}
			items = append(items, s)
		}
	case []string:
		items = x
	case string:
		if strings.TrimSpace(x) != "" {
			items = strings.Split(x, ",")
		}
	default:
		return nil, fmt.Errorf("windows: want a list of \"HH:MM-HH:MM\"")
	}
	if len(items) > 8 {
		return nil, fmt.Errorf("windows: at most 8")
	}
	type win struct {
		s, e int
		str  string
	}
	var ws []win
	for _, it := range items {
		a, b, ok := strings.Cut(strings.TrimSpace(it), "-")
		sa, ea := clockMinute(a), clockMinute(b)
		if !ok || sa < 0 || ea < 0 || sa == ea {
			return nil, fmt.Errorf("window %q: want HH:MM-HH:MM with different start and end", it)
		}
		ws = append(ws, win{sa, ea, fmt.Sprintf("%02d:%02d-%02d:%02d", sa/60, sa%60, ea/60, ea%60)})
	}
	in2 := func(w win, m int) bool {
		if w.s < w.e {
			return m >= w.s && m < w.e
		}
		return m >= w.s || m < w.e
	}
	for m := 0; m < 24*60; m++ {
		n := 0
		for _, w := range ws {
			if in2(w, m) {
				n++
			}
		}
		if n > 1 {
			return nil, fmt.Errorf("windows overlap at %02d:%02d", m/60, m%60)
		}
	}
	// Sorted by start time.
	for i := 1; i < len(ws); i++ {
		for j := i; j > 0 && ws[j].s < ws[j-1].s; j-- {
			ws[j], ws[j-1] = ws[j-1], ws[j]
		}
	}
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.str)
	}
	return out, nil
}

func clockMinute(s string) int {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return t.Hour()*60 + t.Minute()
}

// shortDuration prints 1h0m0s as 1h, 5m0s as 5m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// display turns a stored value into what the form shows (°C → °F).
func (s *Setting) display(v any) any {
	if s.Type == tTempC {
		if f, ok := v.(float64); ok {
			return math.Round(cToF(f)*2) / 2
		}
	}
	if s.Type == tWindows {
		if v == nil {
			return []any{}
		}
	}
	return v
}

// describe is a short human form of a stored value, for history and diffs.
func (s *Setting) describe(v any) string {
	if v == nil {
		return "(default)"
	}
	switch s.Type {
	case tBool:
		if b, _ := v.(bool); b {
			return "on"
		}
		return "off"
	case tTempC:
		if f, ok := v.(float64); ok {
			return fmt.Sprintf("%g°F (%g°C)", math.Round(cToF(f)*10)/10, f)
		}
	case tTempF:
		if f, ok := v.(float64); ok {
			return fmt.Sprintf("%g°F", f)
		}
	case tWindows:
		ws, _ := v.([]any)
		if len(ws) == 0 {
			return "none"
		}
		parts := make([]string, 0, len(ws))
		for _, w := range ws {
			parts = append(parts, fmt.Sprint(w))
		}
		return strings.Join(parts, ", ")
	}
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64) + spaced(s.Unit)
	}
	return fmt.Sprint(v)
}
