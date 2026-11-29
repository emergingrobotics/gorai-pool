// Command swim-today changes the thermostat's swimming windows for today only
// (local date in the robot's timezone); tomorrow it is back to swim_windows in
// robot.json.
//
//	swim-today 12:00-14:00          today: swim 12:00-14:00
//	swim-today 10:00-11:00,15:00-17:00
//	swim-today none                 today: no swimming window
//	swim-today clear                back to swim_windows for today
//	swim-today                      show today's windows
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

func main() {
	url := flag.String("nats", "nats://localhost:4222", "NATS URL of the stack's bus")
	robot := flag.String("robot", "pool", "robot_id")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: swim-today [-nats URL] [HH:MM-HH:MM[,HH:MM-HH:MM...] | none | clear]")
		flag.PrintDefaults()
	}
	flag.Parse()

	cmd := map[string]any{"command": "get_state"}
	switch arg := strings.TrimSpace(strings.Join(flag.Args(), ",")); arg {
	case "":
	case "clear", "normal", "reset":
		cmd = map[string]any{"command": "clear_swim_today"}
	case "none", "off":
		cmd = map[string]any{"command": "set_swim_today", "windows": []string{}}
	default:
		cmd = map[string]any{"command": "set_swim_today", "windows": strings.Split(arg, ",")}
	}

	nc, err := nats.Connect(*url, nats.Name("swim-today"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot connect to %s: %v\n", *url, err)
		os.Exit(1)
	}
	defer nc.Close()
	b, _ := json.Marshal(cmd)
	msg, err := nc.Request("gorai."+*robot+".thermostat.command", b, 5*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "no reply from the thermostat: %v\n", err)
		os.Exit(1)
	}
	var r map[string]any
	if err := json.Unmarshal(msg.Data, &r); err != nil {
		fmt.Fprintf(os.Stderr, "bad reply: %s\n", msg.Data)
		os.Exit(1)
	}
	if r["status"] != "ok" {
		fmt.Fprintf(os.Stderr, "thermostat: %v\n", r["error"])
		os.Exit(1)
	}
	ws, override := r["swim_windows"], r["swim_override"]
	if st, ok := r["state"].(map[string]any); ok {
		ws, override = st["swim_windows"], st["swim_override"]
	}
	list := "none"
	if a, ok := ws.([]any); ok && len(a) > 0 {
		parts := make([]string, len(a))
		for i, w := range a {
			parts[i] = fmt.Sprint(w)
		}
		list = strings.Join(parts, ", ")
	}
	note := "normal (robot.json)"
	if override == true {
		note = "today only; back to normal tomorrow"
	}
	fmt.Printf("swimming today: %s  [%s]\n", list, note)
}
