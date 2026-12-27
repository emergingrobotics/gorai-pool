package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/emergingrobotics/gorai-pool/internal/timewin"
	"github.com/emergingrobotics/gorai-pool/services/sampler"
	"github.com/emergingrobotics/gorai-pool/services/thermostat"
)

// checkConfig checks the settings of the pool's own services in an RDL file
// with the rules they apply at start-up (gorai's validate checks only the
// file's shape). The web site runs it before it replaces robot.json.
func checkConfig(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var rdl struct {
		Services []struct {
			Name       string         `json:"name"`
			Type       string         `json:"type"`
			Model      string         `json:"model"`
			Attributes map[string]any `json:"attributes"`
		} `json:"services"`
	}
	if err := json.Unmarshal(b, &rdl); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	checks := map[string]func(map[string]any) error{
		"thermostat/pool": thermostat.CheckConfig,
		"sampler/pool":    sampler.CheckConfig,
	}
	confs := map[string]map[string]any{} // by type/model, for the cross-checks
	for _, s := range rdl.Services {
		check, ok := checks[s.Type+"/"+s.Model]
		if !ok {
			continue
		}
		conf := map[string]any{"name": s.Name}
		for k, v := range s.Attributes {
			conf[k] = v
		}
		if err := check(conf); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
		confs[s.Type+"/"+s.Model] = conf
	}
	if th, sa := confs["thermostat/pool"], confs["sampler/pool"]; th != nil && sa != nil {
		if err := checkSampleWindows(th, sa); err != nil {
			return fmt.Errorf("%s: %w", sa["name"], err)
		}
	}
	return nil
}

// checkSampleWindows keeps the sampler's no_sample_windows clear of the times
// the thermostat needs a fresh pool temperature (swimming windows and the
// pre-heat before them): it acts only on a sample at most max_sample_age old.
func checkSampleWindows(thermConf, samplerConf map[string]any) error {
	quiet, sloc, err := sampler.NoSampleWindows(samplerConf)
	if err != nil || len(quiet) == 0 {
		return err
	}
	needs, tloc, err := thermostat.SampleNeeds(thermConf)
	if err != nil {
		return err
	}
	if sloc.String() != tloc.String() {
		return fmt.Errorf("no_sample_windows needs the thermostat's timezone (%s), have %s", tloc, sloc)
	}
	for m := 0; m < 24*60; m++ {
		if timewin.InAny(quiet, m) && timewin.InAny(needs, m) {
			return fmt.Errorf("no_sample_windows %v overlap at %02d:%02d the swimming windows or the pre-heat (preheat_max) before them, %v: the thermostat needs samples then",
				quiet, m/60, m%60, needs)
		}
	}
	return nil
}
