// Command loadgen sends orders at a steady rate for a while, then prints
// what happened to them second by second: how many were confirmed, refused
// (503: shed by inventory, or refused by orders' own bulkhead or breaker),
// late (504) or failed (502), and how long they took.
//
//	go run ./cmd/loadgen -rate 80 -for 4s
//	go run ./cmd/loadgen -rate 80 -for 4s -low 0.5   # half of them X-Priority: low
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type result struct {
	second   int // which second of the run it was sent in, from 1
	priority string
	code     int
	took     time.Duration
}

func main() {
	url := flag.String("url", "http://localhost:8090/orders", "where to POST orders")
	rate := flag.Int("rate", 80, "orders per second")
	dur := flag.Duration("for", 4*time.Second, "how long to keep sending")
	low := flag.Float64("low", 0, "share (0..1) of orders sent with X-Priority: low")
	sku := flag.String("sku", "PAPERCLIP", "what to order")
	totals := flag.Bool("totals", false, "print only the totals, one line per priority")
	flag.Parse()

	client := &http.Client{Timeout: 10 * time.Second}
	body := fmt.Sprintf(`{"sku":%q,"qty":1}`, *sku)
	var (
		mu      sync.Mutex
		results []result
		wg      sync.WaitGroup
	)
	start := time.Now()
	tick := time.NewTicker(time.Second / time.Duration(*rate))
	defer tick.Stop()
	for time.Since(start) < *dur {
		<-tick.C
		priority := "normal"
		if rand.Float64() < *low {
			priority = "low"
		}
		second := int(time.Since(start)/time.Second) + 1
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", *url, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if priority == "low" {
				req.Header.Set("X-Priority", "low")
			}
			sent := time.Now()
			code := 0 // no answer at all
			if resp, err := client.Do(req); err == nil {
				code = resp.StatusCode
				resp.Body.Close()
			}
			mu.Lock()
			results = append(results, result{second, priority, code, time.Since(sent)})
			mu.Unlock()
		}()
	}
	wg.Wait()

	for _, p := range []string{"normal", "low"} {
		report(p, results, *totals)
	}
}

// report prints one table for one priority: a row per second, and a total.
// With totalsOnly, just the total.
func report(priority string, all []result, totalsOnly bool) {
	var rs []result
	for _, r := range all {
		if r.priority == priority {
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return
	}
	if !totalsOnly {
		fmt.Printf("\n  %s priority, by the second each order was sent in:\n", priority)
	}
	first := "second"
	if totalsOnly {
		first = ""
	}
	fmt.Printf("    %-6s  %5s  %9s  %11s  %9s  %10s  %6s  %s\n", first, "sent", "confirmed", "refused 503", "late 504", "failed 502", "other", "median time")
	last := 0
	for _, r := range rs {
		last = max(last, r.second)
	}
	row := func(label string, keep func(result) bool) {
		var n, ok, shed, late, failed, other int
		var times []time.Duration
		for _, r := range rs {
			if !keep(r) {
				continue
			}
			n++
			times = append(times, r.took)
			switch r.code {
			case 201:
				ok++
			case 503:
				shed++
			case 504:
				late++
			case 502:
				failed++
			default:
				other++
			}
		}
		if n == 0 {
			return
		}
		slices.Sort(times)
		fmt.Printf("    %-6s  %5d  %9d  %11d  %9d  %10d  %6d  %.2fs\n", label, n, ok, shed, late, failed, other, times[len(times)/2].Seconds())
	}
	for s := 1; s <= last && !totalsOnly; s++ {
		row(fmt.Sprint(s), func(r result) bool { return r.second == s })
	}
	row("total", func(result) bool { return true })
}
