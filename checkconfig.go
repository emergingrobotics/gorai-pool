package main

import (
	"encoding/json"
	"fmt"
	"os"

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
	}
	return nil
}
