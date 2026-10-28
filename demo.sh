#!/usr/bin/env bash
# Fallback demo, on top of timeouts, retries, the circuit breaker and the
# bulkhead. Runs inventory plus two copies of orders, with the fallback (:8090)
# and without it (:8091). Takes inventory down, brings it back, then takes it
# down for longer than a pending order may wait.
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
common=(-inventory http://localhost:9001 -timeout 300ms -rate-strategy none
        -breaker-failures 3 -breaker-open-for 2s)
run inventory              bin/inventory -addr :9001
run orders                 bin/orders -addr :8090 "${common[@]}" -reconcile-every 1s -pending-give-up 10s
run "orders (no fallback)" bin/orders -addr :8091 "${common[@]}" -fallback=false
sleep 1

seen=$(wc -l < "$log")
# show_logs [extra pattern to hide]: orders' log lines since last time, in time
# order. Retry attempts and the breaker's failure count are left out to keep
# the story readable.
show_logs() {
  sleep 0.1
  tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2- |
    grep -v -E '^ *inventory +\||attempt [0-9]+/[0-9]+ failed|inventory failure [0-9]|failure count reset' |
    grep -v -E "${1:-^\$}" || true
  seen=$(wc -l < "$log")
}
faults() { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; sleep 0.1; seen=$(wc -l < "$log"); }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }
field()  { sed -nE "s/.*\"$1\":(\"([^\"]*)\"|([0-9.-]+)).*/\2\3/p" <<<"$2"; }  # flat JSON, no \" in values

# order <sku> <qty> [port]
order() {
  local port=${3:-8090} label code t body detail
  [[ $port == 8090 ]] && label="orders, fallback" || label="orders, no fallback"
  read -r code t < <(curl -s -o bin/body -w '%{http_code} %{time_total}\n' --max-time 10 \
    -H 'Content-Type: application/json' -d "{\"sku\":\"$1\",\"qty\":$2}" "http://localhost:$port/orders" || true)
  body=$(cat bin/body); rm -f bin/body
  case $code in
    201|202) detail="$(field id "$body") $(field status "$body" | tr a-z A-Z)" ;;
    *)       detail=$(field error "$body") ;;
  esac
  printf '  %-19s  %-13s ->  %s  %5.2fs  %s\n' "$label" "$1 x$2" "$code" "$t" "$detail"
  show_logs
}

# statuses <id...>: what GET /orders/{id} says about each order now
statuses() {
  echo "  order status now (GET /orders/{id}):"
  local id body
  for id in "$@"; do
    body=$(curl -s "localhost:8090/orders/$id")
    printf '      %-6s %-13s %-10s %s%s\n' "$id" "$(field sku "$body") x$(field qty "$body")" \
      "$(field status "$body" | tr a-z A-Z)" "$(field reservation_id "$body")" "$(field reason "$body")"
  done
}

header "1. Healthy" "Orders are reserved straight away: 201, CONFIRMED."
order PHONE-X 1

header "2. Inventory goes down (every call fails)" \
  "Without the fallback, the customer gets an error. With it, the order is accepted as" \
  "PENDING (202) and kept, to be reserved later. Once the breaker opens, that takes no time."
faults '{"fail_rate":1}'
order PHONE-X 1 8091
order PHONE-X 1
order LAPTOP-14 2
order MONITOR-27 9      # only 5 in stock, but nobody can tell while inventory is down
echo
statuses ord-2 ord-3 ord-4

header "3. Inventory is still down; the reconciler keeps trying, every second" \
  "It stops at the first order that finds inventory unavailable, so one round costs one call," \
  "and while the circuit is open it costs none."
sleep 2.5; show_logs

header "4. Inventory recovers" \
  "The reconciler's next call is the breaker's trial call. It succeeds, the circuit closes," \
  "and the pending orders are settled oldest first: two CONFIRMED, and the one that asked" \
  "for more than inventory has is REJECTED. Nobody had to place an order again."
faults '{}'
sleep 3; show_logs
echo
statuses ord-2 ord-3 ord-4

header "5. A longer outage: inventory stays down for more than the 10s a pending order may wait" \
  "The fallback has limits. The order is accepted, then FAILED when its time is up, so the" \
  "customer hears an answer instead of waiting forever."
faults '{"fail_rate":1}'
order PHONE-X 1
echo "      (the reconciler and the breaker repeat what they did in step 3; left out here)"
sleep 11; show_logs 'reconciler:|circuit [A-Z-]+ ->'
echo
statuses ord-5
faults '{}'
echo
