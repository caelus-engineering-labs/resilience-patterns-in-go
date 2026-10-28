#!/usr/bin/env bash
# Timeout pattern demo. Runs inventory plus two copies of orders, one with a
# 500ms timeout (:8090) and one without (:8091), makes inventory slow in a few
# ways, and prints one line per order followed by what each service logged.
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

# run <name> <command...>: start a service, prefixing its log lines with its name
run() {
  local name=$1; shift
  "$@" 2> >(awk -v n="$name" '{ sub(/^[0-9\/]+ [0-9:]+ /, ""); printf "      %-20s| %s\n", n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
run inventory           bin/inventory -addr :9001
run "orders"            bin/orders -addr :8090 -inventory http://localhost:9001 -timeout 500ms
run "orders (no timeout)" bin/orders -addr :8091 -inventory http://localhost:9001 -timeout 0
sleep 1

seen=$(wc -l < "$log")
skip_logs() { sleep 0.1; seen=$(wc -l < "$log"); }
show_logs() { sleep 0.1; tail -n +"$((seen + 1))" "$log"; seen=$(wc -l < "$log"); }

faults() { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; skip_logs; }
stock()  { curl -s http://localhost:9001/stock/"$1" | sed -E 's/.*"available":([0-9]+).*/\1/'; skip_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }

confirmed=0 gave_up=0 slowest=0
# order <sku> <qty> [port] [curl max seconds]
order() {
  local port=${3:-8090} label code t body detail
  [[ $port == 8090 ]] && label="orders, 500ms timeout" || label="orders, no timeout"
  rm -f bin/body
  read -r code t < <(curl -s -o bin/body -w '%{http_code} %{time_total}\n' --max-time "${4:-10}" \
    -H 'Content-Type: application/json' -d "{\"sku\":\"$1\",\"qty\":$2}" "http://localhost:$port/orders" || true)
  body=$(cat bin/body 2>/dev/null || true)
  case $code in
    201) detail="confirmed as $(sed -E 's/.*"id":"([^"]*)".*/\1/' <<<"$body")"; confirmed=$((confirmed + 1)) ;;
    000) detail="still waiting, curl gave up" ;;
    *)   detail=$(sed -E 's/.*"error":"([^"]*)".*/\1/' <<<"$body") ;;
  esac
  [[ $code == 504 ]] && gave_up=$((gave_up + 1))
  slowest=$(awk -v a="$slowest" -v b="$t" 'BEGIN { print (b > a ? b : a) }')
  printf '  %-22s  %s x%s  ->  %-3s  %5.2fs  %s\n' "$label" "$1" "$2" "${code/000/---}" "$t" "$detail"
  show_logs
}

header "1. Healthy" \
  "Inventory answers in 20-30ms, far inside the 500ms timeout. Nothing changes."
order LAPTOP-14 1

header "2. Inventory hangs: every call takes 30s" \
  "Without a timeout, orders waits as long as inventory does (here, until curl quits at 3s)." \
  "With one, orders answers 504 at 500ms, and inventory abandons the work as well."
before=$(stock LAPTOP-14)
faults '{"latency":"30s"}'
order LAPTOP-14 1 8091 3
order LAPTOP-14 1 8090
faults '{}'
echo "  stock of LAPTOP-14: $before before, $(stock LAPTOP-14) after. The abandoned calls reserved nothing."

header "3. Inventory is sometimes slow: 50ms plus up to 700ms" \
  "Fast answers get through. Slow ones are cut off at 500ms instead of dragging on."
faults '{"latency":"50ms","jitter":"700ms"}'
confirmed=0 gave_up=0 slowest=0
for _ in 1 2 3 4 5 6 7 8; do order LAPTOP-14 1; done
printf '  => %d confirmed, %d gave up, slowest answer %.2fs (never much more than the timeout)\n' "$confirmed" "$gave_up" "$slowest"

header "4. Inventory fails fast: every call gets a 503" \
  "A timeout only helps with slowness. A quick failure still fails the order (502)." \
  "Retrying it is the next pattern."
faults '{"fail_rate":1}'
order LAPTOP-14 1
faults '{}'
echo
