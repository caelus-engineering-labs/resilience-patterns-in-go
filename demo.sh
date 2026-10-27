#!/usr/bin/env bash
# Timeout pattern demo. Starts inventory and orders (500ms timeout), then makes
# inventory slow in a few ways to show that orders now gives up on time.
set -euo pipefail
cd "$(dirname "$0")"

mkdir -p bin
go build -o bin/inventory ./cmd/inventory
go build -o bin/orders ./cmd/orders

pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

bin/inventory -addr :9001                                                & pids+=($!)
bin/orders    -addr :8090 -inventory http://localhost:9001 -timeout 500ms & pids+=($!)
sleep 1

order() {
  echo "### POST /orders $1"
  curl -s -w '(HTTP %{http_code}, %{time_total}s)\n' \
    -H 'Content-Type: application/json' -d "$1" http://localhost:8090/orders
  echo
}
faults() {
  echo "### inventory faults -> $1"
  curl -s -X PUT -d "$1" http://localhost:9001/admin/faults; echo
}
stock() {
  echo "### stock: $(curl -s http://localhost:9001/stock/LAPTOP-14)"; echo
}

echo; echo "== healthy: well inside the timeout =="
order '{"sku":"LAPTOP-14","qty":1}'

echo "== inventory takes 30s: orders answers 504 at 500ms, inventory stops too =="
faults '{"latency":"30s"}'
order '{"sku":"LAPTOP-14","qty":1}'    # inventory logs "-> ---": it noticed and gave up
faults '{}'; stock                     # 49: the timed-out order reserved nothing

echo "== inventory sometimes slow: the tail gets cut off =="
faults '{"latency":"100ms","jitter":"800ms"}'
for _ in 1 2 3 4 5; do order '{"sku":"LAPTOP-14","qty":1}'; done

echo "== timeouts do not help with failures: one 503 still fails the order =="
faults '{"fail_rate":1}'
order '{"sku":"LAPTOP-14","qty":1}'

faults '{}'
