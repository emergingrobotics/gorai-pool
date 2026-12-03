package main

import (
	"os"
	"strings"
	"testing"
)

func TestDocRoundTripKeepsLayout(t *testing.T) {
	b, err := os.ReadFile("../robot.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseDoc(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(doc.marshal()); got != string(b) {
		t.Fatalf("round trip changed robot.json:\n%s", got)
	}
}

func TestDocLookupAndPut(t *testing.T) {
	doc, err := parseDoc([]byte(`{"components":[{"name":"heat-pump","attributes":{"poll_interval":"2m"}}],
		"services":[{"name":"thermostat","attributes":{"ptt_f":88,"swim_windows":["14:00-18:00"]}},{"name":"clock"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := doc.lookup(p("thermostat.ptt_f")); !ok || v != 88.0 {
		t.Fatalf("ptt_f = %v %v", v, ok)
	}
	if v, ok := doc.lookup(p("heat-pump.poll_interval")); !ok || v != "2m" {
		t.Fatalf("poll_interval = %v %v", v, ok)
	}
	if _, ok := doc.lookup(p("thermostat.hptt_c")); ok {
		t.Fatal("hptt_c should be absent")
	}
	if !doc.put(p("thermostat.ptt_f"), 87.5) || !doc.put(p("clock.timezone"), "America/Regina") || doc.put(p("nope.x"), 1) {
		t.Fatal("put")
	}
	doc.put(p("thermostat.swim_windows"), []string{"10:00-12:00", "14:00-18:00"})
	out := string(doc.marshal())
	for _, want := range []string{`"ptt_f": 87.5`, `"swim_windows": ["10:00-12:00", "14:00-18:00"]`, `"timezone": "America/Regina"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	// ptt_f keeps its place before swim_windows.
	if strings.Index(out, "ptt_f") > strings.Index(out, "swim_windows") {
		t.Error("key order changed")
	}
}

// A change touches only its own line.
func TestDocChangeIsOneLine(t *testing.T) {
	b, err := os.ReadFile("../robot.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := parseDoc(b)
	doc.put(p("thermostat.ptt_f"), 87.5)
	doc.put(p("heat-pump.poll_interval"), "3m")
	before, after := strings.Split(string(b), "\n"), strings.Split(string(doc.marshal()), "\n")
	if len(before) != len(after) {
		t.Fatalf("line count %d -> %d:\n%s", len(before), len(after), doc.marshal())
	}
	var changed []string
	for i := range before {
		if before[i] != after[i] {
			changed = append(changed, after[i])
		}
	}
	if len(changed) != 2 {
		t.Fatalf("changed lines = %q", changed)
	}
}
