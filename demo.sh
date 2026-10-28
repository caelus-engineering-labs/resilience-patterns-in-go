#!/usr/bin/env bash
# Deadline propagation demo. Runs inventory plus two copies of orders: one
# with an 800ms deadline per order that it tells inventory about (:8090), and
# one with neither, as before this branch (:8091). Both time out each attempt
# at 300ms and retry up to 4 times. Then inventory gets into trouble twice.
set -euo pipefail
cd "$(dirname "$0")"

# Windows' curl ends its output lines with \r\n, and a stray \r turns a time
# like 0.08 into "invalid number". Every curl here goes through this filter.
curl() { command curl "$@" | tr -d '\r'; }

mkdir -p bin
go build -o bin/inventory ./cmd/inventory
go build -o bin/orders ./cmd/orders

log=bin/demo.log
: > "$log"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT

# run <name> <command...>: start a service. Each log line goes to $log as
# "<time><TAB><name> | <message>", so lines can be put back in time order.
run() {
  local name=$1; shift
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t      %-21s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
# Breaker and fallback out of the way: this demo is about time alone.
common=(-inventory http://localhost:9001 -timeout 300ms -rate-strategy none -fallback=false -breaker-failures 100)
run inventory              bin/inventory -addr :9001
run orders                 bin/orders -addr :8090 "${common[@]}" -deadline 800ms
run "orders (no deadline)" bin/orders -addr :8091 "${common[@]}" -deadline 0 -propagate-deadline=false
sleep 1

seen=$(wc -l < "$log")
# grab_logs: the log lines since last time, in time order, into $logs.
grab_logs() { sleep 0.1; logs=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log"); }
faults() { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; grab_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }

# order <port>: one order, one line, then its log lines and what it cost inventory
order() {
  local port=$1 label code t body
  [[ $port == 8090 ]] && label="orders, 800ms deadline" || label="orders, no deadline"
  read -r code t < <(curl -s -o bin/body -w '%{http_code} %{time_total}\n' --max-time 10 \
    -H 'Content-Type: application/json' -d '{"sku":"PHONE-X","qty":1}' "http://localhost:$port/orders")
  body=$(sed -nE 's/.*"(id|error)":"([^"]*)".*/\2/p' bin/body); rm -f bin/body
  printf '  %-22s  ->  %s  %5.2fs  %s\n' "$label" "$code" "$t" "$body"
  grab_logs
  # The breaker is only there to stay out of the way: leave out its counting.
  grep -v -E 'inventory failure [0-9]+ of|failure count reset' <<<"$logs" || true
  # Inventory time spent on requests that did not end in a reservation.
  awk '/inventory .*POST \/reservations -> / && !/201 Created/ {
         n++
         if (match($0, /(after |\()[0-9.]+(ms|s)/)) {
           v = substr($0, RSTART, RLENGTH); sub(/^(after |\()/, "", v)
           ms = (v ~ /ms$/) ? v + 0 : v * 1000; wasted += ms
         }
       }
       END { printf "      => inventory spent %.0fms on %d request(s) that reserved nothing\n", wasted, n }' <<<"$logs"
}

header "1. Healthy: inventory takes 100ms" \
  "Both work. Each call from the deadline copy tells inventory how long it will wait" \
  "(\"caller allowed 299ms\": this attempt's 300ms timeout, minus the time to send it)."
faults '{"latency":"100ms"}'
order 8091
order 8090

header "2. Inventory gets stuck: every call hangs" \
  "Without a deadline, an order can take 4 attempts x 300ms plus backoff, about 1.4s." \
  "With one, it ends at 800ms, however many attempts that allows. The last attempt only" \
  "gets what is left, and a retry is skipped if the deadline would pass before it starts." \
  "Inventory stops on its own when each call's deadline passes, not only on a hang-up."
faults '{"latency":"20ms","slow_rate":1,"slow_latency":"30s"}'
order 8091
order 8090

header "3. Inventory's work now takes 400ms, longer than any attempt allows (300ms)" \
  "Without propagation, inventory cannot know. It works 300ms on each attempt until orders" \
  "hangs up, 4 times, for nothing. With it, inventory sees the budget is too short and" \
  "refuses at once. Orders does not retry that: the next try would have even less time."
faults '{"latency":"400ms"}'
order 8091
order 8090
faults '{}'
echo
