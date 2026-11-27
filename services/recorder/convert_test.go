package recorder

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func mustJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestConvertHeatPump(t *testing.T) {
	src := source{
		name:        "heat_pump",
		labelFields: []string{"device_code"},
		enums: map[string]map[string]float64{
			"state": {"off": 0, "idle": 1, "heating": 2},
		},
	}
	payload := mustJSON(t, `{
		"ts": "2026-11-27T10:00:00Z",
		"device_code": "289C",
		"device_name": "Pool heater",
		"state": "heating",
		"mode": "heat",
		"inlet_temp_c": 26.5,
		"compressor_running": true,
		"water_flowing": false,
		"faults": ["E1"],
		"nested": {"x": 1}
	}`)
	got := convert(src, map[string]string{"robot": "pool"}, payload, time.Unix(0, 0))

	labels := `{device_code="289C",robot="pool",source="heat_pump"}`
	ts := " 1795773600000"
	want := []string{
		"heat_pump_compressor_running" + labels + " 1" + ts,
		"heat_pump_inlet_temp_c" + labels + " 26.5" + ts,
		"heat_pump_state" + labels + " 2" + ts,
		"heat_pump_water_flowing" + labels + " 0" + ts,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("convert:\n got %q\nwant %q", got, want)
	}
}

func TestConvertFallsBackToReceivedTime(t *testing.T) {
	src := source{name: "p"}
	received := time.UnixMilli(1234)
	for _, payload := range []string{`{"v": 1}`, `{"v": 1, "ts": "not a time"}`} {
		got := convert(src, nil, mustJSON(t, payload), received)
		want := []string{`p_v{source="p"} 1 1234`}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, want %q", payload, got, want)
		}
	}
}

func TestConvertUnmappedEnumValueIsDropped(t *testing.T) {
	src := source{name: "p", enums: map[string]map[string]float64{"state": {"on": 1}}}
	got := convert(src, nil, mustJSON(t, `{"state": "exploding"}`), time.UnixMilli(1))
	if len(got) != 0 {
		t.Fatalf("got %q, want nothing", got)
	}
}

func TestMetricNameAndLabelEscaping(t *testing.T) {
	if got := metricName("pool_pump", "flow-gpm.avg"); got != "pool_pump_flow_gpm_avg" {
		t.Errorf("metricName = %q", got)
	}
	got := formatLabels(map[string]string{"a": `say "hi"\` + "\n"})
	if want := `{a="say \"hi\"\\\n"}`; got != want {
		t.Errorf("formatLabels = %s, want %s", got, want)
	}
}

func TestParseConfig(t *testing.T) {
	conf := mustJSON(t, `{
		"robot_name": "pool",
		"victoria_metrics_url": "http://vm:8428",
		"flush_interval": "5s",
		"labels": {"site": "home"},
		"sources": [{
			"name": "pool_pump",
			"subject": "gorai.pool.pool-pump.data",
			"event_subject": "gorai.pool.pool-pump.event",
			"label_fields": ["device_ref"],
			"enums": {"source": {"poll": 0, "ws": 1}}
		}]
	}`)
	c, err := parseConfig(conf)
	if err != nil {
		t.Fatal(err)
	}
	if c.writeURL != "http://vm:8428/api/v1/import/prometheus" {
		t.Errorf("writeURL = %s", c.writeURL)
	}
	if c.robot != "pool" || c.flushInterval != 5*time.Second || c.labels["site"] != "home" {
		t.Errorf("config = %+v", c)
	}
	s := c.sources[0]
	if s.eventSubject == "" || s.labelFields[0] != "device_ref" || s.enums["source"]["ws"] != 1 {
		t.Errorf("source = %+v", s)
	}
}

func TestParseConfigKeepsExplicitImportPath(t *testing.T) {
	c, err := parseConfig(mustJSON(t, `{"victoria_metrics_url":"https://vm.example/custom/write","sources":[{"name":"a","subject":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.writeURL != "https://vm.example/custom/write" {
		t.Errorf("writeURL = %s", c.writeURL)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := map[string]string{
		"no url":         `{"sources":[{"name":"a","subject":"x"}]}`,
		"bad url":        `{"victoria_metrics_url":"vm:8428","sources":[{"name":"a","subject":"x"}]}`,
		"no sources":     `{"victoria_metrics_url":"http://vm"}`,
		"bad name":       `{"victoria_metrics_url":"http://vm","sources":[{"name":"pool-pump","subject":"x"}]}`,
		"no subject":     `{"victoria_metrics_url":"http://vm","sources":[{"name":"a"}]}`,
		"duplicate":      `{"victoria_metrics_url":"http://vm","sources":[{"name":"a","subject":"x"},{"name":"a","subject":"y"}]}`,
		"short flush":    `{"victoria_metrics_url":"http://vm","flush_interval":"10ms","sources":[{"name":"a","subject":"x"}]}`,
		"bad enum value": `{"victoria_metrics_url":"http://vm","sources":[{"name":"a","subject":"x","enums":{"s":{"on":"one"}}}]}`,
		"bad label":      `{"victoria_metrics_url":"http://vm","labels":{"bad-name":"x"},"sources":[{"name":"a","subject":"x"}]}`,
	}
	for name, raw := range cases {
		if _, err := parseConfig(mustJSON(t, raw)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
