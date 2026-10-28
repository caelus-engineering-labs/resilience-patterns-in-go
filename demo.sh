#!/usr/bin/env bash
# Circuit breaker demo, on top of timeouts and retries. Runs inventory plus two
# copies of orders, one with a circuit breaker (:8090) and one without (:8091),
# breaks inventory, then lets it recover. Prints one line per order followed
# by what each service logged.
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
# "<time><TAB>      <name> | <message>", so lines from different services can be
# put back in time order.
run() {
  local name=$1; shift
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t      %-20s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
open_for=3
run inventory             bin/inventory -addr :9001
run orders                bin/orders -addr :8090 -inventory http://localhost:9001 -timeout 300ms \
                            -breaker-failures 5 -breaker-open-for ${open_for}s
run "orders (no breaker)" bin/orders -addr :8091 -inventory http://localhost:9001 -timeout 300ms \
                            -breaker-failures 0
sleep 1

seen=$(wc -l < "$log")
inventory_calls=0
skip_logs() { sleep 0.1; seen=$(wc -l < "$log"); }
show_logs() {
  sleep 0.1
  local new; new=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-)
  [[ -n $new ]] && echo "$new"
  inventory_calls=$((inventory_calls + $(grep -c 'inventory .*POST /reservations' <<<"$new" || true)))
  seen=$(wc -l < "$log")
}

faults()  { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; skip_logs; }
circuit() { curl -s localhost:8090/healthz | sed -E 's/.*"inventory_circuit":"([^"]*)".*/\1/' | tr a-z A-Z; }
header()  { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }
tally()   { # tally <label> <orders> <start seconds>
  printf '  => %s: %d orders in %.2fs, %d calls reached inventory\n' "$1" "$2" "$(awk -v a="$(now)" -v b="$3" 'BEGIN { print a - b }')" "$inventory_calls"
}
now() { perl -MTime::HiRes=time -e 'printf "%.3f", time'; }

# order <sku> <qty> [port]
# Prints: which orders, what, status, time, the circuit state after the order, details.
order() {
  local port=${3:-8090} label code t body detail state
  [[ $port == 8090 ]] && label="orders, breaker" || label="orders, no breaker"
  rm -f bin/body
  read -r code t < <(curl -s -o bin/body -w '%{http_code} %{time_total}\n' --max-time 10 \
    -H 'Content-Type: application/json' -d "{\"sku\":\"$1\",\"qty\":$2}" "http://localhost:$port/orders" || true)
  body=$(cat bin/body 2>/dev/null || true)
  case $code in
    201) detail="confirmed as $(sed -E 's/.*"id":"([^"]*)".*/\1/' <<<"$body")" ;;
    *)   detail=$(sed -E 's/.*"error":"([^"]*)".*/\1/' <<<"$body") ;;
  esac
  [[ $port == 8090 ]] && state="circuit $(circuit)" || state="no circuit"
  printf '  %-18s  %s x%s  ->  %-3s  %5.2fs  %-17s  %s\n' "$label" "$1" "$2" "$code" "$t" "$state" "$detail"
  show_logs
}

header "1. Healthy" \
  "Calls go through. Successes keep the failure count at zero, so the circuit stays closed."
order LAPTOP-14 1

header "2. Inventory hangs (every call takes 30s): WITHOUT a breaker" \
  "Each order pays for 4 attempts x 300ms timeout, and inventory gets every one of them."
faults '{"latency":"30s"}'
inventory_calls=0; start=$(now)
for _ in 1 2 3; do order LAPTOP-14 1 8091; done
tally "no breaker" 3 "$start"

header "3. Same outage, WITH the breaker (opens after 5 failures in a row)" \
  "Order 1 uses 4 attempts. Order 2's first attempt is failure 5: the circuit opens and" \
  "its retries stop. From then on orders get 503 at once and inventory is left alone."
inventory_calls=0; start=$(now)
for _ in 1 2 3 4 5 6; do order LAPTOP-14 1; done
tally "breaker" 6 "$start"

header "4. ${open_for}s later, inventory is still down" \
  "The circuit lets ONE trial call through (half-open). It times out, so the circuit opens again."
sleep "$open_for"
order LAPTOP-14 1
order LAPTOP-14 1

header "5. Inventory recovers" \
  "Nothing changes until the open period ends: the breaker does not know yet." \
  "Then the trial call succeeds, the circuit closes and orders flow again."
faults '{}'
order LAPTOP-14 1
sleep "$open_for"
order LAPTOP-14 1
order LAPTOP-14 1
echo
