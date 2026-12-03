package main

import (
	"reflect"
	"testing"
)

func TestNormalize(t *testing.T) {
	ok := []struct {
		key  string
		in   any
		want any
	}{
		{"ptt_f", "87.5", 87.5},
		{"ptt_f", 88.0, 88.0},
		{"enabled", false, false},
		{"enabled", "true", true},
		{"hptt_c", 104.0, 40.0}, // shown in °F, stored in °C
		{"hptt_c", "96.8", 36.0},
		{"at_minute", "5", 5},
		{"preheat_max", "6h", "6h"},
		{"preheat_max", "90m", "1h30m"},
		{"min_flow_time", " 5m ", "5m"},
		{"heat_program", " TemperatureUp ", "TemperatureUp"},
		{"timezone", "America/Regina", "America/Regina"},
		{"swim_windows", []any{"14:00-18:00", "9:00-10:00"}, []string{"09:00-10:00", "14:00-18:00"}},
		{"swim_windows", []any{}, []string{}},
		{"no_swim_windows", []any{"21:00-09:00"}, []string{"21:00-09:00"}},
	}
	for _, tc := range ok {
		got, err := settingByKey(tc.key).normalize(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s %v = %#v, %v; want %#v", tc.key, tc.in, got, err, tc.want)
		}
	}
	bad := []struct {
		key string
		in  any
	}{
		{"ptt_f", "120"}, {"ptt_f", "hot"}, {"ptt_f", "NaN"}, {"hptt_c", 110.0}, {"at_minute", 5.5},
		{"preheat_max", "13h"}, {"sample_max_wait", "10s"}, {"preheat_max", "soon"},
		{"heat_program", ""}, {"heat_program", `a"b`}, {"timezone", "Mars/Base"}, {"timezone", "Local"},
		{"swim_windows", []any{"14:00-18:00", "17:00-19:00"}}, {"swim_windows", []any{"14:00-14:00"}},
		{"swim_windows", []any{"2pm-6pm"}}, {"enabled", "maybe"},
	}
	for _, tc := range bad {
		if v, err := settingByKey(tc.key).normalize(tc.in); err == nil {
			t.Errorf("%s %v = %v, want an error", tc.key, tc.in, v)
		}
	}
}

func TestCatalogPathsAreUnique(t *testing.T) {
	seen := map[path]string{}
	for _, s := range catalog {
		if len(s.Paths) == 0 {
			t.Errorf("%s has no path", s.Key)
		}
		for _, pp := range s.Paths {
			if other, dup := seen[pp]; dup {
				t.Errorf("%s and %s both write %s", other, s.Key, pp)
			}
			seen[pp] = s.Key
		}
	}
}
