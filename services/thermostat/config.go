package thermostat

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/emergingrobotics/gorai-pool/internal/cfgval"
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type config struct {
	robotID string
	name    string

	pttF float64 // pool target temperature, °F

	pumpName           string // component names, looked up in the runtime's deps
	heatPumpName       string // needed only with hpttC
	pumpSubject        string // .data subjects watched for readings
	heatPumpSubject    string
	samplerEventSubj   string        // sampler events: a forced sample in progress is left alone
	tickSubject        string        // clock tick: state is published (and progress saved) on each one
	minFilter          time.Duration // pump run time a day before any program is stopped
	filter             []window      // filtration windows: run heatProgram here until minFilter is met; minFilter = their length
	minFlowTime        time.Duration // water must flow this long before a temperature counts
	maxReadingAge      time.Duration // older heat pump readings are not acted on
	stopCooldown       time.Duration // after a stop, wait this long before trying again
	samplerBusyMax     time.Duration // a sample_started with no end counts as over after this
	maxRunGap          time.Duration // longest gap between running pump readings counted as run time
	location           *time.Location
	commandTimeout     time.Duration
	samplerProgramName string // the sampler's program: never stopped by the thermostat

	samplerDataSubj string   // sampler results: the pool temperature while the pump is off
	swim            []window // swimming windows: heat (start heatProgram) when the pool is cold
	noSwim          []window // never-swimming windows: stop any program once filtration is met
	heatProgram     string   // Pentair program started to heat in a swimming window
	restartMarginF  float64  // start heating at or below PTT minus this (°F)
	startCooldown   time.Duration
	maxSampleAge    time.Duration // older pool temperatures do not start heating

	preheat       bool          // start heatProgram early so the pool is at PTT when a swimming window opens
	heatRateF     float64       // °F per hour of heating, until a rate is learned
	preheatMargin float64       // the estimated hours are multiplied by this
	preheatMax    time.Duration // never start more than this before a window

	hpttC float64 // heat pump target, °C, kept set on the heat pump (0 = leave it alone)

	enabled bool // false = hands-off: command no equipment, hold the heat pump off
}

// window is a daily time range in local time, [start, end) in minutes after
// midnight; end < start crosses midnight.
type window struct{ start, end int }

func (w window) contains(minute int) bool {
	if w.start < w.end {
		return minute >= w.start && minute < w.end
	}
	return minute >= w.start || minute < w.end
}

func (w window) String() string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.start/60, w.start%60, w.end/60, w.end%60)
}

func inAny(ws []window, minute int) bool {
	for _, w := range ws {
		if w.contains(minute) {
			return true
		}
	}
	return false
}

// parseWindows reads "HH:MM-HH:MM" or a list of them.
func parseWindows(v any) ([]window, error) {
	var items []string
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		if x == "" {
			return nil, nil
		}
		items = strings.Split(x, ",")
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("%v is not a \"HH:MM-HH:MM\" string", e)
			}
			items = append(items, s)
		}
	case []string:
		items = x
	default:
		return nil, fmt.Errorf("want \"HH:MM-HH:MM\" or a list of them")
	}
	var out []window
	for _, it := range items {
		a, b, ok := strings.Cut(strings.TrimSpace(it), "-")
		if !ok {
			return nil, fmt.Errorf("%q: want HH:MM-HH:MM", it)
		}
		start, err1 := clockMinute(a)
		end, err2 := clockMinute(b)
		if err1 != nil || err2 != nil || start == end {
			return nil, fmt.Errorf("%q: want HH:MM-HH:MM with different start and end", it)
		}
		out = append(out, window{start, end})
	}
	return out, nil
}

func clockMinute(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}

func parseConfig(conf map[string]any) (*config, error) {
	c := &config{
		name:               "thermostat",
		pumpName:           "pool-pump",
		minFilter:          2 * time.Hour,
		minFlowTime:        30 * time.Second,
		maxReadingAge:      10 * time.Minute,
		stopCooldown:       3 * time.Minute,
		samplerBusyMax:     10 * time.Minute,
		maxRunGap:          3 * time.Minute,
		location:           time.Local,
		commandTimeout:     2 * time.Minute,
		samplerProgramName: "Gorai",
		restartMarginF:     1,
		startCooldown:      10 * time.Minute,
		maxSampleAge:       90 * time.Minute,
		heatRateF:          0.45,
		enabled:            true,
		preheatMargin:      1.2,
		preheatMax:         6 * time.Hour,
	}
	for _, key := range []string{"robot_id", "namespace", "robot_name"} {
		if s, _ := conf[key].(string); s != "" {
			c.robotID = s
			break
		}
	}
	if c.robotID == "" {
		c.robotID = "robot"
	}
	str := func(key string, dst *string) {
		if s, _ := conf[key].(string); s != "" {
			*dst = s
		}
	}
	str("name", &c.name)
	str("pump", &c.pumpName)
	c.heatPumpName = "heat-pump"
	str("heat_pump", &c.heatPumpName)
	samplerName := "sampler"
	str("sampler", &samplerName)
	str("sampler_program", &c.samplerProgramName)
	for field, v := range map[string]string{"robot_id": c.robotID, "name": c.name} {
		if !tokenPattern.MatchString(v) {
			return nil, fmt.Errorf("%s %q must match %s", field, v, tokenPattern)
		}
	}

	f, ok, err := number(conf["ptt_f"])
	if err != nil || !ok {
		return nil, fmt.Errorf("ptt_f is required: the pool target temperature in °F (e.g. 88)")
	}
	if err := validPTT(f); err != nil {
		return nil, err
	}
	c.pttF = f

	c.pumpSubject = fmt.Sprintf("gorai.%s.%s.data", c.robotID, c.pumpName)
	c.heatPumpSubject = fmt.Sprintf("gorai.%s.%s.data", c.robotID, c.heatPumpName)
	c.samplerEventSubj = fmt.Sprintf("gorai.%s.%s.event", c.robotID, samplerName)
	c.samplerDataSubj = fmt.Sprintf("gorai.%s.%s.data", c.robotID, samplerName)
	c.tickSubject = fmt.Sprintf("gorai.%s.clock.data", c.robotID)
	str("pump_subject", &c.pumpSubject)
	str("heat_pump_subject", &c.heatPumpSubject)
	str("sampler_event_subject", &c.samplerEventSubj)
	str("sampler_data_subject", &c.samplerDataSubj)
	str("tick_subject", &c.tickSubject)

	if h, ok, err := number(conf["min_filter_hours"]); err != nil {
		return nil, fmt.Errorf("min_filter_hours: %w", err)
	} else if ok {
		if h < 0 || h > 24 {
			return nil, fmt.Errorf("min_filter_hours must be between 0 and 24")
		}
		c.minFilter = time.Duration(h * float64(time.Hour))
	}
	for key, dst := range map[string]*time.Duration{
		"min_flow_time": &c.minFlowTime, "max_reading_age": &c.maxReadingAge, "stop_cooldown": &c.stopCooldown,
		"start_cooldown": &c.startCooldown, "max_sample_age": &c.maxSampleAge, "preheat_max": &c.preheatMax,
	} {
		if s, _ := conf[key].(string); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, fmt.Errorf("%s %q: %w", key, s, err)
			}
			*dst = d
		}
	}
	if c.minFlowTime < 0 {
		return nil, fmt.Errorf("min_flow_time must not be negative")
	}
	if c.maxReadingAge < time.Minute {
		return nil, fmt.Errorf("max_reading_age must be at least 1m")
	}
	if c.stopCooldown < 30*time.Second {
		return nil, fmt.Errorf("stop_cooldown must be at least 30s")
	}
	if c.startCooldown < time.Minute {
		return nil, fmt.Errorf("start_cooldown must be at least 1m")
	}
	if c.maxSampleAge < 10*time.Minute {
		return nil, fmt.Errorf("max_sample_age must be at least 10m")
	}

	if c.swim, err = parseWindows(conf["swim_windows"]); err != nil {
		return nil, fmt.Errorf("swim_windows: %w", err)
	}
	if c.noSwim, err = parseWindows(conf["no_swim_windows"]); err != nil {
		return nil, fmt.Errorf("no_swim_windows: %w", err)
	}
	for m := 0; m < 24*60; m++ {
		if inAny(c.swim, m) && inAny(c.noSwim, m) {
			return nil, fmt.Errorf("swim_windows and no_swim_windows overlap at %02d:%02d", m/60, m%60)
		}
	}
	str("heat_program", &c.heatProgram)
	if len(c.swim) > 0 && c.heatProgram == "" {
		return nil, fmt.Errorf("heat_program is required with swim_windows: the pump program to start for heating")
	}
	if c.heatProgram != "" && c.heatProgram == c.samplerProgramName {
		return nil, fmt.Errorf("heat_program must not be the sampler's program %q", c.samplerProgramName)
	}
	if c.filter, err = parseWindows(conf["filter_windows"]); err != nil {
		return nil, fmt.Errorf("filter_windows: %w", err)
	}
	if len(c.filter) > 0 {
		if _, ok := conf["min_filter_hours"]; ok {
			return nil, fmt.Errorf("filter_windows and min_filter_hours: use one (the daily filtration is the windows' length)")
		}
		if c.heatProgram == "" {
			return nil, fmt.Errorf("filter_windows needs heat_program: the pump program it runs to filter")
		}
		total := 0
		for m := 0; m < 24*60; m++ {
			if inAny(c.filter, m) {
				total++
			}
		}
		for _, w := range c.filter {
			if w.end < w.start {
				return nil, fmt.Errorf("filter_windows: %s crosses midnight; filtration is counted per day", w)
			}
		}
		c.minFilter = time.Duration(total) * time.Minute
	}
	if m, ok, err := number(conf["restart_margin_f"]); err != nil {
		return nil, fmt.Errorf("restart_margin_f: %w", err)
	} else if ok {
		if m < 0 || m > 10 {
			return nil, fmt.Errorf("restart_margin_f must be between 0 and 10")
		}
		c.restartMarginF = m
	}
	for key, dst := range map[string]*bool{"preheat": &c.preheat, "enabled": &c.enabled} {
		if err := cfgval.Bool(conf[key], dst); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	for key, dst := range map[string]*float64{"heat_rate_f_per_h": &c.heatRateF, "preheat_margin": &c.preheatMargin} {
		if f, ok, err := number(conf[key]); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		} else if ok {
			*dst = f
		}
	}
	if !(c.heatRateF > 0 && c.heatRateF <= 3) {
		return nil, fmt.Errorf("heat_rate_f_per_h must be more than 0 and at most 3")
	}
	if !(c.preheatMargin >= 1 && c.preheatMargin <= 3) {
		return nil, fmt.Errorf("preheat_margin must be between 1 and 3")
	}
	if c.preheatMax < 0 || c.preheatMax > 12*time.Hour {
		return nil, fmt.Errorf("preheat_max must be between 0 and 12h")
	}
	if c.preheat && (len(c.swim) == 0 || c.heatProgram == "") {
		return nil, fmt.Errorf("preheat needs swim_windows and heat_program: it heats for the next swimming window")
	}
	if h, ok, err := number(conf["hptt_c"]); err != nil {
		return nil, fmt.Errorf("hptt_c: %w", err)
	} else if ok && h != 0 {
		if err := validHPTT(h, c.pttF); err != nil {
			return nil, err
		}
		c.hpttC = h
	}
	if s, _ := conf["timezone"].(string); s != "" {
		loc, err := time.LoadLocation(s)
		if err != nil {
			return nil, fmt.Errorf("timezone %q: %w", s, err)
		}
		c.location = loc
	}
	return c, nil
}

// validPTT keeps the target to temperatures a pool can sensibly be held at.
func validPTT(f float64) error {
	if math.IsNaN(f) || f < 60 || f > 104 {
		return fmt.Errorf("ptt_f must be between 60 and 104 °F")
	}
	return nil
}

// number reads a JSON number or a numeric string (RDL ${VAR} substitutions
// arrive as strings).
func number(v any) (float64, bool, error) {
	switch n := v.(type) {
	case nil:
		return 0, false, nil
	case float64:
		return n, true, nil
	case int:
		return float64(n), true, nil
	case string:
		if n == "" {
			return 0, false, nil
		}
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%q is not a number", n)
		}
		return f, true, nil
	}
	return 0, false, fmt.Errorf("%v is not a number", v)
}

func fToC(f float64) float64 { return (f - 32) * 5 / 9 }

// CheckConfig reports whether conf (a thermostat's RDL attributes) is valid,
// with the same rules the service applies when it starts.
func CheckConfig(conf map[string]any) error {
	_, err := parseConfig(conf)
	return err
}
