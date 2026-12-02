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
	} {
		if err := checkConfig(write(name+".json", bad)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
