#!/usr/bin/env bash
# Bulkhead demo, on top of timeouts, retries and the circuit breaker. Runs
# inventory with room for only 4 requests at a time, plus two copies of
# orders: one with a 4-slot bulkhead (:8090) and one without (:8091). Then
# sends each a burst of 20 orders at once.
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
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t      %-21s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
run inventory              bin/inventory -addr :9001
run orders                 bin/orders -addr :8090 -inventory http://localhost:9001 -timeout 300ms \
                             -bulkhead-max 4 -bulkhead-wait 250ms
run "orders (no bulkhead)" bin/orders -addr :8091 -inventory http://localhost:9001 -timeout 300ms \
                             -bulkhead-max 0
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
circuit() { curl -s "localhost:$1/healthz" | sed -E 's/.*"inventory_circuit":"([^"]*)".*/\1/' | tr a-z A-Z; }
header()  { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }
now() { perl -MTime::HiRes=time -e 'printf "%.3f", time'; }

label_for() { [[ $1 == 8090 ]] && echo "orders, bulkhead" || echo "orders, no bulkhead"; }

# report <port> <idx> <code> <time>: print a single line for an order placed
report() {
  local port=$1 idx=$2 code=$3 t=$4 body detail
  body=$(cat "bin/body.$port.$idx" 2>/dev/null || true); rm -f "bin/body.$port.$idx"
  case $code in
    201) detail="confirmed as $(sed -E 's/.*"id":"([^"]*)".*/\1/' <<<"$body")" ;;
    *)   detail=$(sed -E 's/.*"error":"([^"]*)".*/\1/' <<<"$body") ;;
  esac
  printf '  %-19s  #%-2s  ->  %-3s  %5.2fs  %s\n' "$(label_for "$port")" "$idx" "$code" "$t" "$detail"
}

# one <port> <idx>: place one order and print a single line for it
one() {
  local port=$1 idx=$2 code t
  read -r code t < <(curl -s -o "bin/body.$port.$idx" -w '%{http_code} %{time_total}\n' --max-time 10 \
    -H 'Content-Type: application/json' -d '{"sku":"LAPTOP-14","qty":1}' "http://localhost:$port/orders" || true)
  report "$port" "$idx" "$code" "$t"
}

# burst <port> <n>: n orders at the same moment, then a summary.
# One curl sends them all in parallel (-Z; ?n=[1-n] makes n requests, #1 is n).
# n curls started from the shell would not do: Git Bash on Windows starts
# processes so slowly that they arrive one after another, and nothing queues.
burst() {
  local port=$1 n=$2 out
  out=$({ curl -s -Z --parallel-immediate --parallel-max "$n" --max-time 10 \
      -o "bin/body.$port.#1" -w '%{url} %{http_code} %{time_total}\n' \
      -H 'Content-Type: application/json' -d '{"sku":"LAPTOP-14","qty":1}' \
      "http://localhost:$port/orders?n=[1-$n]" || true; } |
    while read -r url code t; do report "$port" "${url##*=}" "$code" "$t"; done | sort -t'#' -k2 -n)
  echo "$out"
  sleep 0.5   # let abandoned calls finish logging
  local new; new=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log")
  echo
  echo "  what the breaker said:"
  grep -E 'circuit [A-Z-]+ -> |in a row|failure count reset' <<<"$new" || echo "      (nothing: inventory never failed, so the circuit stayed CLOSED)"
  echo
  printf '  => %-19s %2d confirmed, %2d timed out (504), %2d refused by breaker, %2d refused by bulkhead\n' \
    "$(label_for "$port"):" \
    "$(grep -c -- '->  201' <<<"$out" || true)" \
    "$(grep -c -- '->  504' <<<"$out" || true)" \
    "$(grep -c 'circuit open' <<<"$out" || true)" \
    "$(grep -c 'bulkhead full' <<<"$out" || true)"
  printf '     %-19s %2d calls reached inventory, %d of them abandoned half-done (wasted work)\n' "" \
    "$(grep -c 'inventory .*POST /reservations' <<<"$new" || true)" \
    "$(grep -c 'inventory .*POST /reservations -> abandoned' <<<"$new" || true)"
  printf '     %-19s slowest answer %.2fs, circuit now %s\n' "" \
    "$(sed -E 's/.*->  [0-9]+ +([0-9.]+)s.*/\1/' <<<"$out" | sort -n | tail -1)" \
    "$(circuit "$port")"
}

header "Inventory runs at limited capacity: 4 workers, 100ms per request" \
  "That is 40 requests a second. Anything beyond 4 at once waits in inventory's queue."
faults '{"latency":"100ms","workers":4}'
one 8090 1; show_logs

header "1. A burst of 20 orders at once, WITHOUT a bulkhead" \
  "All 20 go to inventory together. Inventory finishes 4 every 100ms, so the ones at the back" \
  "of its queue pass the 300ms timeout. Five timeouts in a row and the breaker reads the" \
  "overload as an outage: it opens, and refuses everything for the next 5s."
burst 8091 20

header "2. One ordinary order to the same orders, right after" \
  "Collateral damage: the circuit is still open, so even this order is refused."
one 8091 21; show_logs

header "3. The same burst of 20, WITH a 4-slot bulkhead (waits up to 250ms for a slot)" \
  "At most 4 calls reach inventory at a time, so none queue there and none time out." \
  "Orders that cannot get a slot within 250ms are refused, honestly and quickly, as" \
  "'at capacity'. About as many orders succeed as before: inventory's capacity is the" \
  "limit either way. What changes is everything around it."
burst 8090 20

header "4. One ordinary order to the same orders, right after" \
  "Inventory was never overloaded and the breaker never opened, so it just works."
one 8090 21; show_logs
echo
