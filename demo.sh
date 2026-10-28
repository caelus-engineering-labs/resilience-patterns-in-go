#!/usr/bin/env bash
# Retry budget demo. Runs inventory plus two copies of orders, the same in
# every way except that one has a retry budget of 10% (:8090) and one does not
# (:8091). Both retry up to 4 attempts per call. Then inventory fails a little,
# fails completely, and is overloaded, and the demo counts how many calls each
# copy made to inventory for the same orders.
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
# Breaker, fallback and bulkhead out of the way: this demo is about retries alone.
common=(-inventory http://localhost:9001 -timeout 300ms -attempts 4 -bulkhead-max 0
        -breaker-failures 100000 -fallback=false -rate-strategy none)
run inventory           bin/inventory -addr :9001
run orders              bin/orders -addr :8090 "${common[@]}" -retry-budget-ratio 0.1
run "orders (no budget)" bin/orders -addr :8091 "${common[@]}" -retry-budget-ratio 0
sleep 1

seen=$(wc -l < "$log")
grab_logs() { sleep 0.3; logs=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log"); }
admin() { curl -s -o /dev/null -X PUT -d "$2" "http://localhost:9001/admin/$1"; grab_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; }

# load <port> [loadgen flags]: orders through one copy, then how many calls reached inventory
load() {
  local port=$1; shift
  [[ $port == 8090 ]] && echo "  orders WITH a 10% retry budget:" || echo "  orders WITHOUT a retry budget:"
  bin/loadgen -url "http://localhost:$port/orders" -totals "$@" | sed '/^$/d'
  grab_logs
  awk '/inventory .*POST \/reservations/ { calls++ } /retry budget: no retry/ { refused++ }
       END { printf "      => %d calls reached inventory%s\n", calls, refused ? sprintf(", %d retries refused by the budget", refused) : "" }' <<<"$logs"
  grep -m1 'retry budget: no retry' <<<"$logs" || true
}

header "1. Inventory fails 1 call in 20 (5%): 40 orders a second for 3 seconds" \
  "Ordinary bad luck. Each failure is retried and the order goes through. The budget" \
  "earns 4 retries a second here and only about 2 are needed, so it never gets in the way."
admin faults '{"fail_rate":0.05}'
load 8091 -rate 40 -for 3s
load 8090 -rate 40 -for 3s

header "2. Inventory fails every call: the same 40 orders a second" \
  "Retrying cannot help, but without a budget every order still makes 4 attempts:" \
  "4 times the load, on a service that is already failing. That is a retry storm." \
  "With the budget, the saved-up retries go first, then orders stop retrying."
admin faults '{"fail_rate":1}'
load 8091 -rate 40 -for 3s
load 8090 -rate 40 -for 3s

header "3. Overloaded, as in 09-load-shedding: 80 orders a second, room for 40, shedding on" \
  "A shed request is worth retrying, a moment later. But each retry is one more request" \
  "for inventory to refuse. With the budget, there are far fewer of them, and about as" \
  "many orders go through: inventory's capacity is the limit either way."
admin faults '{"latency":"100ms","workers":4}'
admin shedding '{"max_queue":4,"max_queue_low":0}'
load 8091 -rate 80 -for 4s
sleep 2
load 8090 -rate 80 -for 4s
echo
