// Command sample-now asks the running robot for an immediate pool sample
// (gorai.pool.sampler.command, sample_now) and prints the pump, heat pump and
// sampler messages until the result arrives.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/nats-io/nats.go"
)

func main() {
	url := flag.String("nats", "nats://localhost:4222", "NATS URL of the stack's bus")
	flag.Parse()
	nc, err := nats.Connect(*url)
	if err != nil {
		panic(err)
	}
	defer nc.Close()
	t0 := time.Now()
	done := make(chan struct{})
	keys := map[string][]string{
		"gorai.pool.pool-pump.data": {"running", "power_w", "flow_gpm", "active_program_name"},
		"gorai.pool.heat-pump.data": {"power", "state", "water_flowing", "water_temp_status", "pool_temp_c", "compressor_running"},
	}
	nc.Subscribe("gorai.pool.>", func(m *nats.Msg) {
		var v map[string]any
		json.Unmarshal(m.Data, &v)
		show := v
		if ks, ok := keys[m.Subject]; ok {
			show = map[string]any{}
			for _, k := range ks {
				if x, ok := v[k]; ok {
					show[k] = x
				}
			}
		} else if m.Subject == "gorai.pool.clock.data" || m.Subject[:len("gorai.pool.system")] == "gorai.pool.system" {
			return
		}
		b, _ := json.Marshal(show)
		fmt.Printf("+%5.1fs %-27s %s\n", time.Since(t0).Seconds(), m.Subject, b)
		if m.Subject == "gorai.pool.sampler.data" {
			close(done)
		}
	})
	nc.Flush()
	r, err := nc.Request("gorai.pool.sampler.command", []byte(`{"command":"sample_now"}`), 5*time.Second)
	if err != nil {
		fmt.Println("request:", err)
		os.Exit(1)
	}
	fmt.Printf("+%5.1fs command reply %s\n", time.Since(t0).Seconds(), r.Data)
	select {
	case <-done:
		time.Sleep(3 * time.Second)
	case <-time.After(8 * time.Minute):
		fmt.Println("no result after 8 minutes")
	}
}
