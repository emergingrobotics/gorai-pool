package sampler

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type config struct {
	robotID string
	name    string

	// triggerSubject carries the clock tick; a sample starts on the tick whose
	// minute equals atMinute.
	triggerSubject string
	atMinute       int

	pumpName        string // component names, looked up in the runtime's deps
	heatPumpName    string
	pumpSubject     string // their .data subjects, watched for fresh readings
	heatPumpSubject string

	program         string        // pump program to run for a forced sample
	maxWait         time.Duration // longest the pump runs waiting for readings
	heatRefresh     time.Duration // how often to ask the heat pump for a fresh poll
	minFlowTime     time.Duration // water must flow this long before a temperature counts
	maxReadingAge   time.Duration // older component readings count as unknown
	cleanupAttempts int
	cleanupDelay    time.Duration

	// sampleOnStart takes a sample as soon as both components report after the
	// robot starts, so the pool temperature is known without waiting for the
	// next at_minute. startupWait bounds how long it waits for them.
	sampleOnStart bool
	startupWait   time.Duration
	startupPoll   time.Duration

	// enabled false = hands-off: no forced samples (observed ones still are
	// recorded, they command nothing).
	enabled bool
}

func parseConfig(conf map[string]any) (*config, error) {
	c := &config{
		name:            "sampler",
		atMinute:        0,
		pumpName:        "pool-pump",
		heatPumpName:    "heat-pump",
		maxWait:         5 * time.Minute,
		heatRefresh:     30 * time.Second,
		minFlowTime:     30 * time.Second,
		maxReadingAge:   3 * time.Minute,
		cleanupAttempts: 4,
		cleanupDelay:    20 * time.Second,
		sampleOnStart:   true,
		startupWait:     10 * time.Minute,
		startupPoll:     15 * time.Second,
		enabled:         true,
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
	str("heat_pump", &c.heatPumpName)
	str("program", &c.program)
	for field, v := range map[string]string{"robot_id": c.robotID, "name": c.name} {
		if !tokenPattern.MatchString(v) {
			return nil, fmt.Errorf("%s %q must match %s", field, v, tokenPattern)
		}
	}
	if c.program == "" {
		return nil, fmt.Errorf("program is required (the pump program a sample runs, e.g. \"Gorai\")")
	}

	c.triggerSubject = fmt.Sprintf("gorai.%s.clock.data", c.robotID)
	c.pumpSubject = fmt.Sprintf("gorai.%s.%s.data", c.robotID, c.pumpName)
	c.heatPumpSubject = fmt.Sprintf("gorai.%s.%s.data", c.robotID, c.heatPumpName)
	str("trigger_subject", &c.triggerSubject)
	str("pump_subject", &c.pumpSubject)
	str("heat_pump_subject", &c.heatPumpSubject)

	for key, dst := range map[string]*bool{"sample_on_start": &c.sampleOnStart, "enabled": &c.enabled} {
		switch v := conf[key].(type) {
		case nil:
		case bool:
			*dst = v
		case string: // RDL ${VAR} substitutions arrive as strings
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("%s must be true or false", key)
			}
			*dst = b
		default:
			return nil, fmt.Errorf("%s must be true or false", key)
		}
	}
	if v, ok := conf["at_minute"]; ok {
		n, ok := v.(float64)
		if !ok || n < 0 || n > 59 || n != float64(int(n)) {
			return nil, fmt.Errorf("at_minute must be a whole number 0-59")
		}
		c.atMinute = int(n)
	}
	for key, dst := range map[string]*time.Duration{"max_wait": &c.maxWait, "heat_pump_refresh": &c.heatRefresh, "min_flow_time": &c.minFlowTime, "startup_wait": &c.startupWait} {
		if s, _ := conf[key].(string); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, fmt.Errorf("%s %q: %w", key, s, err)
			}
			*dst = d
		}
	}
	if c.maxWait < 30*time.Second || c.maxWait > 30*time.Minute {
		return nil, fmt.Errorf("max_wait must be between 30s and 30m")
	}
	if c.minFlowTime < 0 || c.minFlowTime >= c.maxWait {
		return nil, fmt.Errorf("min_flow_time must be at least 0 and less than max_wait")
	}
	if c.startupWait < time.Minute {
		return nil, fmt.Errorf("startup_wait must be at least 1m")
	}
	if c.heatRefresh < 30*time.Second {
		return nil, fmt.Errorf("heat_pump_refresh must be at least 30s (the heat pump's minimum poll interval)")
	}
	return c, nil
}

// CheckConfig reports whether conf (a sampler's RDL attributes) is valid, with
// the same rules the service applies when it starts.
func CheckConfig(conf map[string]any) error {
	_, err := parseConfig(conf)
	return err
}
