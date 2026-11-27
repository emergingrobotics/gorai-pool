package recorder

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	importPath           = "/api/v1/import/prometheus"
	defaultFlushInterval = 10 * time.Second
	defaultMaxBuffer     = 100_000
	defaultWriteTimeout  = 10 * time.Second
)

// sourceNamePattern keeps source names usable as a metric-name prefix.
var sourceNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)

// labelNamePattern is the Prometheus label-name rule.
var labelNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// source is one NATS stream to record.
type source struct {
	// name prefixes every metric from this source (pool_pump -> pool_pump_power_w)
	// and is the value of the "source" label.
	name string
	// subject carries JSON objects whose numeric and boolean fields become samples.
	subject string
	// eventSubject, if set, carries events counted by their "kind" field.
	eventSubject string
	// labelFields are string fields copied onto every sample as labels instead of
	// being dropped (for example a device ID).
	labelFields []string
	// enums map a string field's values to numbers so states can be graphed.
	enums map[string]map[string]float64
}

type config struct {
	writeURL      string
	robot         string
	flushInterval time.Duration
	maxBuffer     int
	labels        map[string]string
	sources       []source
}

// parseConfig reads the service attributes. The gorai runtime merges RDL
// attributes into the top level of conf, alongside robot_name and namespace.
func parseConfig(conf map[string]any) (*config, error) {
	c := &config{
		flushInterval: defaultFlushInterval,
		maxBuffer:     defaultMaxBuffer,
		labels:        map[string]string{},
	}

	raw, _ := conf["victoria_metrics_url"].(string)
	if raw == "" {
		return nil, fmt.Errorf("victoria_metrics_url is required")
	}
	writeURL, err := importURL(raw)
	if err != nil {
		return nil, err
	}
	c.writeURL = writeURL

	if name, ok := conf["robot_name"].(string); ok {
		c.robot = name
	}

	if text, ok := conf["flush_interval"].(string); ok && text != "" {
		d, err := time.ParseDuration(text)
		if err != nil {
			return nil, fmt.Errorf("flush_interval %q: %w", text, err)
		}
		if d < time.Second {
			return nil, fmt.Errorf("flush_interval must be at least 1s, got %s", d)
		}
		c.flushInterval = d
	}

	if v, ok := conf["max_buffer"]; ok {
		n, ok := toFloat(v)
		if !ok || n < 1 {
			return nil, fmt.Errorf("max_buffer must be a positive number")
		}
		c.maxBuffer = int(n)
	}

	if v, ok := conf["labels"]; ok {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("labels must be an object of strings")
		}
		for k, val := range m {
			s, ok := val.(string)
			if !ok || !labelNamePattern.MatchString(k) {
				return nil, fmt.Errorf("labels: %q must be a valid label name with a string value", k)
			}
			c.labels[k] = s
		}
	}

	list, ok := conf["sources"].([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("sources is required and must be a non-empty list")
	}
	seen := map[string]bool{}
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("sources[%d] must be an object", i)
		}
		s, err := parseSource(m)
		if err != nil {
			return nil, fmt.Errorf("sources[%d]: %w", i, err)
		}
		if seen[s.name] {
			return nil, fmt.Errorf("sources[%d]: duplicate name %q", i, s.name)
		}
		seen[s.name] = true
		c.sources = append(c.sources, s)
	}
	return c, nil
}

func parseSource(m map[string]any) (source, error) {
	s := source{enums: map[string]map[string]float64{}}
	s.name, _ = m["name"].(string)
	if !sourceNamePattern.MatchString(s.name) {
		return s, fmt.Errorf("name %q must match %s", s.name, sourceNamePattern)
	}
	s.subject, _ = m["subject"].(string)
	if s.subject == "" {
		return s, fmt.Errorf("subject is required")
	}
	s.eventSubject, _ = m["event_subject"].(string)

	if v, ok := m["label_fields"]; ok {
		list, ok := v.([]any)
		if !ok {
			return s, fmt.Errorf("label_fields must be a list of field names")
		}
		for _, f := range list {
			name, ok := f.(string)
			if !ok || !labelNamePattern.MatchString(name) {
				return s, fmt.Errorf("label_fields: %v is not a valid label name", f)
			}
			s.labelFields = append(s.labelFields, name)
		}
	}

	if v, ok := m["enums"]; ok {
		fields, ok := v.(map[string]any)
		if !ok {
			return s, fmt.Errorf("enums must be an object of field -> {value: number}")
		}
		for field, mapping := range fields {
			values, ok := mapping.(map[string]any)
			if !ok {
				return s, fmt.Errorf("enums.%s must be an object of value -> number", field)
			}
			s.enums[field] = map[string]float64{}
			for text, num := range values {
				n, ok := toFloat(num)
				if !ok {
					return s, fmt.Errorf("enums.%s.%s must be a number", field, text)
				}
				s.enums[field][text] = n
			}
		}
	}
	return s, nil
}

// importURL accepts either a VictoriaMetrics base URL (http://host:8428) or the
// full import endpoint, and returns the endpoint.
func importURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("victoria_metrics_url %q must be an http(s) URL", raw)
	}
	if strings.TrimRight(u.Path, "/") == "" {
		u.Path = importPath
	}
	return u.String(), nil
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}
