// Command inventory runs the downstream stock service.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/inventory"
)

func main() {
	var cfg inventory.FaultConfig
	addr := flag.String("addr", ":9001", "listen address")
	flag.DurationVar(&cfg.Latency, "latency", 20*time.Millisecond, "base response time")
	flag.DurationVar(&cfg.Jitter, "jitter", 10*time.Millisecond, "random extra latency, up to this much")
	flag.Float64Var(&cfg.FailRate, "fail-rate", 0, "probability (0..1) of a 503")
	flag.Float64Var(&cfg.FailAfterRate, "fail-after-rate", 0, "probability (0..1) of doing the work, then a 503")
	flag.IntVar(&cfg.Workers, "workers", 0, "requests worked on at once, the rest queue (0 = no limit)")
	flag.Float64Var(&cfg.SlowRate, "slow-rate", 0, "probability (0..1) that a request is a slow one")
	flag.DurationVar(&cfg.SlowLatency, "slow-latency", 0, "how much longer a slow request takes")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds) // fine enough to order lines across services

	srv := &inventory.Server{
		Store: inventory.NewStore(map[string]int{
			"LAPTOP-14":  50,
			"PHONE-X":    100,
			"MONITOR-27": 5,
		}),
		Faults: inventory.NewFaults(cfg),
	}
	log.Printf("inventory on %s (latency %v + up to %v, fail-rate %.0f%%)", *addr, cfg.Latency, cfg.Jitter, cfg.FailRate*100)
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}
