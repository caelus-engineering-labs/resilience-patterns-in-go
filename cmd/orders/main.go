// Command orders runs the upstream service that calls inventory.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/caelus-engineering-labs/resilience-patterns-in-go/internal/orders"
)

func main() {
	addr := flag.String("addr", ":8090", "listen address")
	inventoryURL := flag.String("inventory", "http://localhost:9001", "inventory service base URL")
	flag.Parse()

	srv := &orders.Server{
		Inventory: &orders.InventoryClient{
			BaseURL: *inventoryURL,
			HTTP:    &http.Client{}, // no timeout on purpose: this is the baseline
		},
	}
	log.Printf("orders on %s, inventory at %s", *addr, *inventoryURL)
	log.Fatal(http.ListenAndServe(*addr, srv.Routes()))
}
