package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckConfig(t *testing.T) {
	good, err := os.ReadFile("robot.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := checkConfig(write("good.json", string(good))); err != nil {
		t.Fatalf("robot.json: %v", err)
	}
	for name, bad := range map[string]string{
		"ptt":     strings.Replace(string(good), `"ptt_f": 88`, `"ptt_f": 300`, 1),
		"maxwait": strings.Replace(string(good), `"max_wait": "8m"`, `"max_wait": "1h"`, 1),
		"json":    "{",
		// Pre-heat for a 14:00 window may start at 08:00 (preheat_max 6h).
		"preheat overlap": strings.Replace(string(good), `"20:00-08:00"`, `"20:00-08:01"`, 1),
		"swim overlap":    strings.Replace(string(good), `"20:00-08:00"`, `"17:59-08:00"`, 1),
		"longer preheat":  strings.Replace(string(good), `"preheat_max": "6h"`, `"preheat_max": "6h30m"`, 1),
		"timezone": strings.Replace(string(good), `"timezone": "America/Regina",
        "enabled": true`, `"timezone": "UTC",
        "enabled": true`, 1),
	} {
		if err := checkConfig(write(name+".json", bad)); err != nil {
			t.Logf("%s: %v", name, err)
		} else {
			t.Errorf("%s: want an error", name)
		}
	}
}
