package timewin

import "testing"

func TestParseAndContains(t *testing.T) {
	ws, err := Parse([]any{"20:00-08:00", "12:30-13:00"})
	if err != nil {
		t.Fatal(err)
	}
	for minute, want := range map[int]bool{
		19*60 + 59: false, 20 * 60: true, 0: true, 7*60 + 59: true, 8 * 60: false,
		12*60 + 29: false, 12*60 + 30: true, 12*60 + 59: true, 13 * 60: false,
	} {
		if got := InAny(ws, minute); got != want {
			t.Errorf("InAny(%02d:%02d) = %v, want %v", minute/60, minute%60, got, want)
		}
	}
	if ws[0].String() != "20:00-08:00" {
		t.Errorf("String = %s", ws[0])
	}
}

func TestParseForms(t *testing.T) {
	for _, v := range []any{nil, "", []any{}} {
		if ws, err := Parse(v); err != nil || len(ws) != 0 {
			t.Errorf("Parse(%#v) = %v, %v; want none", v, ws, err)
		}
	}
	if ws, err := Parse("01:00-02:00, 03:00-04:00"); err != nil || len(ws) != 2 {
		t.Errorf("comma list = %v, %v", ws, err)
	}
	for _, bad := range []any{"8-20", "20:00", "10:00-10:00", "25:00-01:00", []any{1.0}, 3.0} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%#v): expected an error", bad)
		}
	}
}
