#!/usr/bin/env bash
# Load shedding demo. Inventory has 4 workers at 100ms a request: 40 requests
# a second at most. Orders arrive at 80 a second for 4 seconds, twice what
# inventory can do, first without load shedding, then with it, then with
# half of them marked as background work. Orders runs with its own bulkhead
# turned off, so nothing on the caller's side holds the load back: inventory
# has to protect itself.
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
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t      %-10s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
run inventory bin/inventory -addr :9001
# No bulkhead, a lenient breaker and no fallback: this demo is about what
# inventory does on its own. Timeouts, retries and deadlines stay on.
run orders    bin/orders -addr :8090 -inventory http://localhost:9001 -timeout 300ms \
                -bulkhead-max 0 -breaker-failures 1000 -fallback=false -rate-strategy none
sleep 1

seen=$(wc -l < "$log")
grab_logs() { sleep 0.3; logs=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log"); }
admin() { curl -s -o /dev/null -X PUT -d "$2" "http://localhost:9001/admin/$1"; grab_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; }

# load [loadgen flags]: 80 orders a second for 4 seconds, then what inventory did
load() {
  bin/loadgen -rate 80 -for 4s "$@"
  grab_logs
  echo
  awk '/inventory .*POST \/reservations/ {
         if (/ -> 201/) ok++
         else if (/ SHED /) shed++
         else if (/ stopped:| -> abandoned/) gaveup++
       } END {
         printf "  inventory: %d reserved | %d shed on arrival, costing no worker time | %d abandoned in the queue or half-done\n", ok, shed, gaveup
       }' <<<"$logs"
  echo "  from inventory's log:"
  { grep -E ' SHED ' <<<"$logs" | head -1; grep -E 'stopped:' <<<"$logs" | head -1; } || true
}

admin faults '{"latency":"100ms","workers":4}'
admin shedding '{"max_queue":0}'

header "1. WITHOUT load shedding: 80 orders a second for 4 seconds, against room for 40" \
  "Every order joins inventory's queue, so the queue only grows. Soon every request waits" \
  "longer than orders' 300ms timeout. It gives up, retries, and joins the back of the queue" \
  "again. Inventory stays busy all the time, yet almost nothing it does arrives in time."
load

sleep 2
header "2. WITH load shedding: at most 4 may wait for a worker, the rest are refused at once" \
  "The queue stays short, so whatever is accepted is done in time. The refusals (503," \
  "X-Load-Shed) cost inventory nothing. Orders retries them after a jittered backoff, which" \
  "spreads them out. Inventory now confirms about the 40 a second it has room for."
admin shedding '{"max_queue":4,"max_queue_low":0}'
load

sleep 2
header "3. The same, with half the orders marked as background work (X-Priority: low)" \
  "Low priority may not wait at all: it gets a worker only if one is free right now. When" \
  "inventory is full, background work is refused first, and customers keep the queue."
load -low 0.5
echo
