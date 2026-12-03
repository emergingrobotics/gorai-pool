package main

// The temperature chart on page 1: GET /api/history?range=24h returns each
// series' points (°F) over the range, from VictoriaMetrics. Cached per range for
// a minute, so every open page refreshing does not each query the database.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// chartRange is one choice above the chart.
type chartRange struct {
	span, step time.Duration
}

var chartRanges = map[string]chartRange{
	"6h":  {6 * time.Hour, 2 * time.Minute},
	"24h": {24 * time.Hour, 5 * time.Minute},
	"3d":  {72 * time.Hour, 15 * time.Minute},
	"7d":  {7 * 24 * time.Hour, 30 * time.Minute},
}

// chartSeries is one line: a PromQL query (with %s for the step), in °C or °F.
type chartSeries struct {
	Key, Label string
	query      string
	celsius    bool
}

// Order is the colour order (series-1, -2, -3): pool and outlet are shown by
// default. The outlet temperature means something only while water flows
// (otherwise it is water standing in the heat pump), so it is left out then.
var chartSeriesList = []chartSeries{
	{Key: "pool", Label: "Pool", celsius: true, query: `max(max_over_time(thermostat_pool_temp_c[%[1]s]))`},
	{Key: "outlet", Label: "Heat pump outlet", celsius: true,
		query: `max(max_over_time(heat_pump_outlet_temp_c[%[1]s])) and on() (max(max_over_time(heat_pump_water_flowing[%[1]s])) == 1)`},
	{Key: "air", Label: "Air", celsius: true, query: `max(avg_over_time(heat_pump_ambient_temp_c[%[1]s]))`},
	{Key: "ptt", Label: "Swimming temperature", query: `max(last_over_time(thermostat_ptt_f[%[1]s]))`},
}

// SeriesData is one line for the page: [unix seconds, °F] pairs.
type SeriesData struct {
	Key    string       `json:"key"`
	Label  string       `json:"label"`
	Points [][2]float64 `json:"points"`
}

type chartCache struct {
	mu   sync.Mutex
	data map[string]cachedChart
}

type cachedChart struct {
	at  time.Time
	out map[string]any
}

func (s *Server) handleHistory(r *http.Request, _ *session) (any, int) {
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	rg, ok := chartRanges[name]
	if !ok {
		return errReply(http.StatusBadRequest, "unknown range %q (6h, 24h, 3d, 7d)", name)
	}
	s.charts.mu.Lock()
	if c, ok := s.charts.data[name]; ok && s.now().Sub(c.at) < time.Minute {
		s.charts.mu.Unlock()
		return c.out, http.StatusOK
	}
	s.charts.mu.Unlock()

	end := s.now().Truncate(rg.step)
	start := end.Add(-rg.span)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	series := make([]SeriesData, len(chartSeriesList))
	errs := make([]error, len(chartSeriesList))
	var wg sync.WaitGroup
	for i, cs := range chartSeriesList {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pts, err := s.robot.Series(ctx, fmt.Sprintf(cs.query, promDuration(rg.step)), start, end, rg.step)
			for j := range pts {
				if cs.celsius {
					pts[j][1] = cToF(pts[j][1])
				}
				pts[j][1] = round(pts[j][1], 0.1)
			}
			if pts == nil {
				pts = [][2]float64{}
			}
			series[i], errs[i] = SeriesData{Key: cs.Key, Label: cs.Label, Points: pts}, err
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			s.log.Warn("chart", "range", name, "error", err)
			return errReply(http.StatusBadGateway, "the history is not available right now")
		}
	}
	out := map[string]any{"status": "ok", "range": name, "start": start.Unix(), "end": end.Unix(),
		"step": int(rg.step.Seconds()), "series": series}
	if vals, err := s.store.Values(); err == nil {
		if tz, _ := vals["timezone"].(string); tz != "" {
			out["timezone"] = tz
		}
	}
	s.charts.mu.Lock()
	if s.charts.data == nil {
		s.charts.data = map[string]cachedChart{}
	}
	s.charts.data[name] = cachedChart{at: s.now(), out: out}
	s.charts.mu.Unlock()
	return out, http.StatusOK
}

// promDuration prints a step as PromQL wants it (5m, 2m, 30m).
func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}
