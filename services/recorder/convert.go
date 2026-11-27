package recorder

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// convert turns one JSON object from a source's data subject into Prometheus
// text-format lines with millisecond timestamps, ready for VictoriaMetrics'
// /api/v1/import/prometheus.
//
// Rules, applied to top-level fields only:
//   - numbers become a sample as-is; booleans become 0 or 1
//   - strings with an enum mapping become the mapped number; others are dropped
//   - label_fields become labels on every sample, not samples
//   - arrays, objects, nulls, NaN/Inf and the "ts" field are dropped
//
// The sample time is the payload's "ts" (RFC 3339) when it parses, else
// received, so samples line up with when the device was read, not when the
// message arrived.
func convert(src source, base map[string]string, payload map[string]any, received time.Time) []string {
	ts := received
	if text, ok := payload["ts"].(string); ok {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			ts = parsed
		}
	}

	labels := make(map[string]string, len(base)+len(src.labelFields)+1)
	for k, v := range base {
		labels[k] = v
	}
	labels["source"] = src.name
	skip := map[string]bool{"ts": true}
	for _, f := range src.labelFields {
		skip[f] = true
		if s, ok := payload[f].(string); ok && s != "" {
			labels[f] = s
		}
	}
	labelText := formatLabels(labels)
	tsText := strconv.FormatInt(ts.UnixMilli(), 10)

	keys := make([]string, 0, len(payload))
	for k := range payload {
		if !skip[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		value, ok := sampleValue(src, k, payload[k])
		if !ok {
			continue
		}
		lines = append(lines, metricName(src.name, k)+labelText+" "+formatValue(value)+" "+tsText)
	}
	return lines
}

func sampleValue(src source, field string, v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		if mapping, ok := src.enums[field]; ok {
			n, ok := mapping[x]
			return n, ok
		}
	}
	return 0, false
}

// metricName joins prefix and field and replaces anything outside the
// Prometheus metric-name alphabet with '_'.
func metricName(prefix, field string) string {
	var b strings.Builder
	b.Grow(len(prefix) + 1 + len(field))
	b.WriteString(prefix)
	b.WriteByte('_')
	for _, r := range field {
		if r == '_' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// formatLabels renders {a="x",b="y"} with keys sorted for stable output.
func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabel(labels[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }

func formatValue(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
