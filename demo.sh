#!/usr/bin/env bash
# Starts inventory and orders, places a few orders while everything is healthy,
# then breaks inventory in two ways to show what the naive baseline does.
set -euo pipefail
cd "$(dirname "$0")"

# Windows' curl ends its output lines with \r\n, and a stray \r turns a time
# like 0.08 into "invalid number". Every curl here goes through this filter.
curl() { command curl "$@" | tr -d '\r'; }

mkdir -p bin
go build -o bin/inventory ./cmd/inventory
go build -o bin/orders ./cmd/orders

pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

bin/inventory -addr :9001                                  & pids+=($!)
bin/orders    -addr :8090 -inventory http://localhost:9001 & pids+=($!)
sleep 1

order() {
  echo "### POST /orders $1"
  curl -s --max-time "${2:-10}" -w '(HTTP %{http_code}, %{time_total}s)\n' \
    -H 'Content-Type: application/json' -d "$1" http://localhost:8090/orders || echo "(curl gave up after ${2}s)"
  echo
}
faults() {
  echo "### inventory faults -> $1"
  curl -s -X PUT -d "$1" http://localhost:9001/admin/faults; echo
}

echo; echo "== healthy =="
order '{"sku":"LAPTOP-14","qty":2}'
order '{"sku":"MONITOR-27","qty":9}'   # only 5 in stock -> 409
order '{"sku":"TOASTER","qty":1}'      # unknown -> 404

echo "== inventory failing every request =="
faults '{"fail_rate":1}'
order '{"sku":"LAPTOP-14","qty":1}'    # one 503 from inventory -> 502, no second try

echo "== inventory very slow =="
faults '{"latency":"30s"}'
order '{"sku":"LAPTOP-14","qty":1}' 5  # orders has no timeout, so the caller waits until it gives up

faults '{}'
