// Package tick fires a function on wall-clock boundaries (every minute on the
// minute, every 15s on :00/:15/:30/:45, ...), so ticks from different services
// and restarts line up.
package tick

import (
	"context"
	"fmt"
	"time"
)

const (
	// MinInterval and MaxInterval bound the supported tick intervals.
	MinInterval = time.Second
	MaxInterval = time.Hour
)

// Validate checks that every is between 1s and 1h and divides an hour evenly,
// so boundaries are the same every hour (1m, 5m, 15s, 30m, ... but not 7m).
func Validate(every time.Duration) error {
	if every < MinInterval || every > MaxInterval {
		return fmt.Errorf("interval must be between %s and %s, got %s", MinInterval, MaxInterval, every)
	}
	if every%time.Second != 0 || time.Hour%every != 0 {
		return fmt.Errorf("interval must be a whole number of seconds that divides an hour evenly, got %s", every)
	}
	return nil
}

// Next returns the first boundary strictly after now.
func Next(now time.Time, every time.Duration) time.Time {
	return now.Truncate(every).Add(every)
}

// Run calls fn at every boundary until ctx is done. fn receives the scheduled
// boundary time, not the slightly later wake-up time, so tick timestamps are
// exact. A boundary missed because fn ran long (or the host slept) is skipped,
// not replayed.
func Run(ctx context.Context, every time.Duration, now func() time.Time, fn func(time.Time)) {
	for {
		at := Next(now(), every)
		timer := time.NewTimer(at.Sub(now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			fn(at)
		}
	}
}
