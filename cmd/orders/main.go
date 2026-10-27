// Command orders runs the upstream service that calls inventory.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/orders"
)

func main() {
	addr := flag.String("addr", ":8090", "listen address")
	inventoryURL := flag.String("inventory", "http://localhost:9001", "inventory service base URL")
	timeout := flag.Duration("timeout", 500*time.Millisecond, "give up on an inventory call after this long (0 = never)")
	flag.Parse()

	srv := &orders.Server{
		Inventory: &orders.InventoryClient{
			BaseURL: *inventoryURL,
			HTTP:    &http.Client{}, // no Client.Timeout: the per-call context deadline does the job
			Timeout: *timeout,
		},
	}
	log.Printf("orders on %s, inventory at %s, timeout %v", *addr, *inventoryURL, *timeout)
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}
