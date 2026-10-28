#!/usr/bin/env bash
# Retry pattern demo, on top of timeouts. Runs inventory plus two copies of
# orders, one sending idempotency keys (:8090) and one not (:8091), makes
# inventory flaky and slow, and prints one line per order followed by what
# each service logged.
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
  "$@" 2> >(awk -v n="$name" '{ sub(/^[0-9\/]+ [0-9:]+ /, ""); printf "      %-17s| %s\n", n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
run inventory         bin/inventory -addr :9001
run orders            bin/orders -addr :8090 -inventory http://localhost:9001 -timeout 300ms
run "orders (no keys)" bin/orders -addr :8091 -inventory http://localhost:9001 -timeout 300ms -no-idempotency-keys
sleep 1

seen=$(wc -l < "$log")
skip_logs() { sleep 0.1; seen=$(wc -l < "$log"); }
show_logs() { sleep 0.1; tail -n +"$((seen + 1))" "$log"; seen=$(wc -l < "$log"); }

faults() { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; skip_logs; }
stock()  { curl -s http://localhost:9001/stock/"$1" | sed -E 's/.*"available":([0-9]+).*/\1/'; skip_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }

# order <sku> <qty> [port]
order() {
  local port=${3:-8090} label code t body detail
  [[ $port == 8090 ]] && label="orders, with keys" || label="orders, no keys"
  rm -f bin/body
  read -r code t < <(curl -s -o bin/body -w '%{http_code} %{time_total}\n' --max-time 10 \
    -H 'Content-Type: application/json' -d "{\"sku\":\"$1\",\"qty\":$2}" "http://localhost:$port/orders" || true)
  body=$(cat bin/body 2>/dev/null || true)
  case $code in
    201) detail="confirmed as $(sed -E 's/.*"id":"([^"]*)".*/\1/' <<<"$body")" ;;
    *)   detail=$(sed -E 's/.*"error":"([^"]*)".*/\1/' <<<"$body") ;;
  esac
  printf '  %-18s  %s x%s  ->  %-3s  %5.2fs  %s\n' "$label" "$1" "$2" "$code" "$t" "$detail"
  show_logs
}

header "1. Half of all inventory calls fail (503)" \
  "Retries with backoff hide it: each order keeps trying until one attempt works."
faults '{"fail_rate":0.5}'
for _ in 1 2 3 4; do order LAPTOP-14 1; done

header "2. Out of stock, while inventory is still flaky" \
  "409 is an answer, not a failure. A 503 before it is retried; the 409 is not."
order MONITOR-27 9

header "3. Inventory always fails" \
  "After 4 attempts orders stops and answers 502."
faults '{"fail_rate":1}'
order LAPTOP-14 1

header "4. Inventory sometimes slow: up to 600ms, against a 300ms timeout" \
  "An attempt that times out is abandoned on both sides and retried."
faults '{"jitter":"600ms"}'
for _ in 1 2 3 4; do order LAPTOP-14 1; done

header "5. Inventory hangs: every call takes 30s" \
  "Every attempt times out. 504 after 4 x 300ms plus backoff, not after 30s."
faults '{"latency":"30s"}'
order LAPTOP-14 1

header "6. Half of all responses lost AFTER inventory reserved the stock, WITH idempotency keys" \
  "Retries resend the same key, so inventory replays the first reservation instead of making another."
faults '{}'
before=$(stock PHONE-X)
faults '{"fail_after_rate":0.5}'
for _ in 1 2 3 4 5; do order PHONE-X 1 8090; done
faults '{}'
echo "  stock of PHONE-X: $before before, $(stock PHONE-X) after, for 5 orders."

header "7. Same again, WITHOUT idempotency keys" \
  "Every lost response that gets retried reserves the stock again."
before=$(stock PHONE-X)
faults '{"fail_after_rate":0.5}'
for _ in 1 2 3 4 5; do order PHONE-X 1 8091; done
faults '{}'
echo "  stock of PHONE-X: $before before, $(stock PHONE-X) after, for 5 orders."
echo
