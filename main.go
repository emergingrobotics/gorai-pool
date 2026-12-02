// Command gorai-pool is a Gorai robot for a backyard pool. To start, it is a
// data-collection bot: it reads the pool pump and the heat pump from their
// vendor clouds, publishes both on the gorai NATS bus alongside a time tick, and
// records the readings into VictoriaMetrics.
//
// The import list below is the robot manifest: each blank import registers its
// capability via init(), and gorai.Run() builds the robot that robot.json
// declares from them.
package main

import (
	"fmt"
	"os"

	// Embed the time-zone database so the clock's timezone works in minimal
	// containers (distroless) and on boards without /usr/share/zoneinfo.
	_ "time/tzdata"

	gorai "github.com/emergingrobotics/gorai/pkg/gorai"

	// Pentair IntelliFlo 3 pool pump. Registers "sensor"/"pentair-pump" and
	// publishes on gorai.<robot_id>.<name>.data / .event.
	_ "github.com/emergingrobotics/gorai-pentair/pump"

	// Aqua Temp heat pump. Registers "sensor"/"aquatemp" and publishes on
	// gorai.<robot_id>.<name>.data / .event.
	_ "github.com/emergingrobotics/gorai-aquatemp/heatpump"

	// Time tick on gorai.<robot_id>.clock.data. Registers "clock"/"tick".
	_ "github.com/emergingrobotics/gorai-pool/services/clock"

	// Weather conditions tick on gorai.<robot_id>.weather.data (spec:
	// docs/weather.md). No data source yet, so it is not in robot.json.
	// Registers "weather"/"conditions".
	_ "github.com/emergingrobotics/gorai-pool/services/weather"

	// Hourly pool sample: if the pump is off, briefly run a pump program (with
	// the heat pump off) so the heat pump reads real water temperature.
	// Registers "sampler"/"pool".
	_ "github.com/emergingrobotics/gorai-pool/services/sampler"

	// Pool thermostat: stop the pump once the pool reaches its target (PTT), so
	// pump run time controls heating energy while the heat pump's own target
	// (HPTT) stays higher. Registers "thermostat"/"pool".
	_ "github.com/emergingrobotics/gorai-pool/services/thermostat"

	// NATS -> VictoriaMetrics recorder. Registers "recorder"/"victoriametrics".
	_ "github.com/emergingrobotics/gorai-pool/services/recorder"
)

func main() {
	// gorai-pool check-config robot.json: the pool services' own settings
	// checks (gorai's validate checks only the file's shape).
	if len(os.Args) == 3 && os.Args[1] == "check-config" {
		if err := checkConfig(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(os.Args[2] + ": settings valid")
		return
	}
	serveMetrics()
	gorai.Run()
}
