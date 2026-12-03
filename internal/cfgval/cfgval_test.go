package cfgval

import "testing"

func TestBool(t *testing.T) {
	for in, want := range map[any]bool{nil: true, "": true, true: true, false: false, "false": false, "TRUE": true} {
		got := true
		if err := Bool(in, &got); err != nil || got != want {
			t.Errorf("Bool(%#v) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []any{"maybe", 1.0, []any{}} {
		got := true
		if err := Bool(bad, &got); err == nil {
			t.Errorf("Bool(%#v): want an error", bad)
		}
	}
}
