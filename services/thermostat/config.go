package thermostat

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type config struct {
	robotID string
	name    string

	pttF float64 // pool target temperature, °F

	pumpName           string // component names, looked up in the runtime's deps
	pumpSubject        string // .data subjects watched for readings
	heatPumpSubject    string
	samplerEventSubj   string // sampler events: a forced sample in progress is left alone
	tickSubject        string // clock tick: state is published (and progress saved) on each one
	minFilter          time.Duration
	minFlowTime        time.Duration // water must flow this long before a temperature counts
	maxReadingAge      time.Duration // older heat pump readings are not acted on
	stopCooldown       time.Duration // after a stop, wait this long before trying again
	samplerBusyMax     time.Duration // a sample_started with no end counts as over after this
	maxRunGap          time.Duration // longest gap between running pump readings counted as run time
	location           *time.Location
	dryRun             bool
	commandTimeout     time.Duration
	samplerProgramName string // the sampler's program: never stopped by the thermostat
}

func parseConfig(conf map[string]any) (*config, error) {
	c := &config{
		name:               "thermostat",
		pumpName:           "pool-pump",
		minFilter:          6 * time.Hour,
		minFlowTime:        30 * time.Second,
		maxReadingAge:      10 * time.Minute,
		stopCooldown:       3 * time.Minute,
		samplerBusyMax:     10 * time.Minute,
		maxRunGap:          3 * time.Minute,
		location:           time.Local,
		commandTimeout:     2 * time.Minute,
		samplerProgramName: "Gorai",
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
	heatPumpName := "heat-pump"
	str("heat_pump", &heatPumpName)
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
	c.heatPumpSubject = fmt.Sprintf("gorai.%s.%s.data", c.robotID, heatPumpName)
	c.samplerEventSubj = fmt.Sprintf("gorai.%s.%s.event", c.robotID, samplerName)
	c.tickSubject = fmt.Sprintf("gorai.%s.clock.data", c.robotID)
	str("pump_subject", &c.pumpSubject)
	str("heat_pump_subject", &c.heatPumpSubject)
	str("sampler_event_subject", &c.samplerEventSubj)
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
	if s, _ := conf["timezone"].(string); s != "" {
		loc, err := time.LoadLocation(s)
		if err != nil {
			return nil, fmt.Errorf("timezone %q: %w", s, err)
		}
		c.location = loc
	}
	if b, ok := conf["dry_run"].(bool); ok {
		c.dryRun = b
	} else if s, ok := conf["dry_run"].(string); ok {
		c.dryRun = s == "true"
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
