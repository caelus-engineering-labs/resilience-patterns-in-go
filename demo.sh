#!/usr/bin/env bash
# Adaptive concurrency demo. Inventory starts with 4 workers at 100ms a request
# (40 a second), and halfway through each run gets 8 (80 a second). Orders
# arrive at 80 a second for 6 seconds, through three copies of orders that
# differ only in their bulkhead: fixed at 40 (too big), fixed at 4 (right at
# first, too small later), and adaptive, finding its own size between 1 and 40.
set -euo pipefail
cd "$(dirname "$0")"

# Windows' curl ends its output lines with \r\n, and a stray \r turns a time
# like 0.08 into "invalid number". Every curl here goes through this filter.
curl() { command curl "$@" | tr -d '\r'; }

mkdir -p bin
go build -o bin/inventory ./cmd/inventory
go build -o bin/orders ./cmd/orders
go build -o bin/loadgen ./cmd/loadgen

log=bin/demo.log
: > "$log"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

# run <name> <command...>: start a service. Each log line goes to $log as
# "<time><TAB><name> | <message>", so lines can be put back in time order.
run() {
  local name=$1; shift
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t      %-18s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
# No load shedding in inventory, a lenient breaker, no fallback: this demo is
# about orders finding inventory's capacity on its own.
common=(-inventory http://localhost:9001 -timeout 300ms -bulkhead-wait 100ms
        -breaker-failures 100000 -fallback=false -rate-strategy none)
run inventory           bin/inventory -addr :9001
run "orders (adaptive)" bin/orders -addr :8090 "${common[@]}" -bulkhead-max 40 -bulkhead-adaptive -bulkhead-target 150ms
run "orders (fixed 40)" bin/orders -addr :8091 "${common[@]}" -bulkhead-max 40
run "orders (fixed 4)"  bin/orders -addr :8092 "${common[@]}" -bulkhead-max 4
sleep 1

seen=$(wc -l < "$log")
grab_logs() { sleep 0.3; logs=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log"); }
workers() { curl -s -o /dev/null -X PUT -d "{\"latency\":\"100ms\",\"workers\":$1}" http://localhost:9001/admin/faults; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; }

# load <port>: 80 orders a second for 6 seconds; inventory doubles at 3s
load() {
  local port=$1 doubler sampler=""
  workers 4; grab_logs
  (sleep 3; workers 8) & doubler=$!
  if [[ $port == 8090 ]]; then
    # Sample the adaptive limit every half second while the load runs.
    (for i in $(seq 1 12); do
       sleep 0.5
       curl -s localhost:8090/healthz | sed -E 's/.*"inventory_in_flight":"[0-9]+ of ([0-9]+)".*/\1/'
     done > bin/limits) & sampler=$!
  fi
  bin/loadgen -url "http://localhost:$port/orders" -rate 80 -for 6s | sed '1{/^$/d;}'
  wait $doubler ${sampler:+"$sampler"}
  grab_logs
  if [[ -n $sampler ]]; then
    echo
    echo "  the adaptive limit, every half second (inventory doubled at 3s):"
    awk '{ printf "    %4.1fs  %2d  ", NR / 2, $1; for (i = 0; i < $1; i++) printf "#"; print (NR == 6 ? "   <- 4 workers" : NR == 7 ? "   <- now 8 workers" : "") }' bin/limits
    echo "  from its log:"
    grep -m2 'adaptive limit .*over the' <<<"$logs" || true
    grep -m2 -E 'adaptive limit (7|8|9) -> .*in use' <<<"$logs" || true
  fi
  sleep 2
}

header "1. A fixed bulkhead of 40: too big" \
  "40 calls in flight for room to work on 4 means a queue of 36 in inventory. The ones" \
  "at the back wait past the 300ms timeout. Doubling inventory helps, but not enough."
load 8091

header "2. A fixed bulkhead of 4: right, until inventory doubles" \
  "Exactly 4 calls at a time, so none queue and none time out. The rest are refused at" \
  "once. But when inventory doubles to 8 workers, orders still sends only 4 at a time:" \
  "half the new capacity is wasted, and orders refuses work inventory could do."
load 8092

header "3. An adaptive bulkhead, between 1 and 40" \
  "It starts at 40, sees calls slow down past the 150ms target, and backs off fast" \
  "(x0.9 per slow call) to about 5. Fast calls at full use nudge it up (+1/limit each)." \
  "When inventory doubles, calls get fast again and the limit climbs to about 8-10."
load 8090
echo
