// Command gorai-pool is a Gorai robot for a backyard pool. To start, it is a
// data-collection bot: it reads the pool pump and the heat pump from their
// vendor clouds, publishes both on the gorai NATS bus, and records every
// reading into VictoriaMetrics.
//
// The import list below is the robot manifest: each blank import registers its
// capability via init(), and gorai.Run() builds the robot that robot.json
// declares from them.
package main

import (
	gorai "github.com/emergingrobotics/gorai/pkg/gorai"

	// Pentair IntelliFlo 3 pool pump. Registers "sensor"/"pentair-pump" and
	// publishes on gorai.<robot_id>.<name>.data / .event.
	_ "github.com/emergingrobotics/gorai-pentair/pump"

	// Aqua Temp heat pump. Registers "sensor"/"aquatemp" and publishes on
	// gorai.<robot_id>.<name>.data / .event.
	_ "github.com/emergingrobotics/gorai-aquatemp/heatpump"

	// NATS -> VictoriaMetrics recorder. Registers "recorder"/"victoriametrics".
	_ "github.com/emergingrobotics/gorai-pool/services/recorder"
)

func main() {
	gorai.Run()
}
