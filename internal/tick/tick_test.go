package tick

import (
	"context"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	for _, ok := range []time.Duration{time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour} {
		if err := Validate(ok); err != nil {
			t.Errorf("Validate(%s) = %v", ok, err)
		}
	}
	for _, bad := range []time.Duration{0, 500 * time.Millisecond, 7 * time.Minute, 1500 * time.Millisecond, 2 * time.Hour} {
		if err := Validate(bad); err == nil {
			t.Errorf("Validate(%s) accepted", bad)
		}
	}
}

func TestNext(t *testing.T) {
	base := time.Date(2026, 11, 27, 10, 4, 30, 0, time.UTC)
	cases := []struct {
		now   time.Time
		every time.Duration
		want  time.Time
	}{
		{base, time.Minute, time.Date(2026, 11, 27, 10, 5, 0, 0, time.UTC)},
		{base, 15 * time.Minute, time.Date(2026, 11, 27, 10, 15, 0, 0, time.UTC)},
		{base, 15 * time.Second, time.Date(2026, 11, 27, 10, 4, 45, 0, time.UTC)},
		// Exactly on a boundary: the next one, not the same one.
		{time.Date(2026, 11, 27, 10, 5, 0, 0, time.UTC), time.Minute, time.Date(2026, 11, 27, 10, 6, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if got := Next(c.now, c.every); !got.Equal(c.want) {
			t.Errorf("Next(%s, %s) = %s, want %s", c.now.Format(time.TimeOnly), c.every, got.Format(time.TimeOnly), c.want.Format(time.TimeOnly))
		}
	}
}

func TestRunFiresOnBoundaries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	var got []time.Time
	Run(ctx, time.Second, time.Now, func(at time.Time) { got = append(got, at) })
	if len(got) < 2 {
		t.Fatalf("got %d ticks in 2.5s, want at least 2", len(got))
	}
	for _, at := range got {
		if !at.Equal(at.Truncate(time.Second)) {
			t.Errorf("tick %s is not on a second boundary", at.Format(time.StampMicro))
		}
	}
	if d := got[1].Sub(got[0]); d != time.Second {
		t.Errorf("ticks %s apart, want 1s", d)
	}
}
