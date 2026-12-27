// Package timewin parses and tests daily time windows ("HH:MM-HH:MM", local
// time), shared by the services that schedule by time of day.
package timewin

import (
	"fmt"
	"strings"
	"time"
)

// Window is a daily time range in local time, [Start, End) in minutes after
// midnight; End < Start crosses midnight.
type Window struct{ Start, End int }

// Contains reports whether minute (after midnight) is inside w.
func (w Window) Contains(minute int) bool {
	if w.Start < w.End {
		return minute >= w.Start && minute < w.End
	}
	return minute >= w.Start || minute < w.End
}

func (w Window) String() string {
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.Start/60, w.Start%60, w.End/60, w.End%60)
}

// InAny reports whether minute is inside any of ws.
func InAny(ws []Window, minute int) bool {
	for _, w := range ws {
		if w.Contains(minute) {
			return true
		}
	}
	return false
}

// Parse reads "HH:MM-HH:MM", a comma-separated string of them, or a list of
// them. nil and "" are no windows.
func Parse(v any) ([]Window, error) {
	var items []string
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		if x == "" {
			return nil, nil
		}
		items = strings.Split(x, ",")
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("%v is not a \"HH:MM-HH:MM\" string", e)
			}
			items = append(items, s)
		}
	case []string:
		items = x
	default:
		return nil, fmt.Errorf("want \"HH:MM-HH:MM\" or a list of them")
	}
	var out []Window
	for _, it := range items {
		a, b, ok := strings.Cut(strings.TrimSpace(it), "-")
		if !ok {
			return nil, fmt.Errorf("%q: want HH:MM-HH:MM", it)
		}
		start, err1 := clockMinute(a)
		end, err2 := clockMinute(b)
		if err1 != nil || err2 != nil || start == end {
			return nil, fmt.Errorf("%q: want HH:MM-HH:MM with different start and end", it)
		}
		out = append(out, Window{start, end})
	}
	return out, nil
}

func clockMinute(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}
