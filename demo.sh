#!/usr/bin/env bash
# Hedged requests demo. Inventory is usually quick, but 1 request in 5 takes
# an extra second: a long tail. Runs orders without hedging (:8091) and with
# it (:8090, another copy every 100ms without an answer, up to 2 extra),
# sends each 20 orders one after
# another, and compares how long they took and what it cost inventory.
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
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t          %-11s| %s\n", t, n, $0; fflush() }' >> "$log") &
  pids+=($!)
}
# A 2s timeout so slow calls are not cut short: this demo is about hedging alone.
common=(-inventory http://localhost:9001 -timeout 2s -rate-strategy none -fallback=false)
run inventory bin/inventory -addr :9001
run orders    bin/orders -addr :8090 "${common[@]}" -hedge-after 100ms -hedge-max 2
run orders    bin/orders -addr :8091 "${common[@]}"
sleep 1

seen=$(wc -l < "$log")
# grab_logs: put the log lines since last time, in time order, into $logs.
# (Not "logs=$(...)": a subshell could not move $seen on.)
grab_logs() { sleep 0.05; logs=$(tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | cut -f2-); seen=$(wc -l < "$log"); }
faults() { curl -s -o /dev/null -X PUT -d "$1" http://localhost:9001/admin/faults; grab_logs; }
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }

# run_orders <port> <n> [show]: n orders one after another, one line and a latency
# bar each (one # per 50ms), then a summary. With "show", hedged orders also
# print the log lines that tell their story.
run_orders() {
  local port=$1 n=$2 show=${3:-} times=() calls=0 hedged=0 i code t bar note
  for i in $(seq 1 "$n"); do
    read -r code t < <(curl -s -o /dev/null -w '%{http_code} %{time_total}\n' --max-time 10 \
      -H 'Content-Type: application/json' -d '{"sku":"PHONE-X","qty":1}' "http://localhost:$port/orders")
    grab_logs
    times+=("$t")
    calls=$((calls + $(grep -c 'inventory .*POST /reservations' <<<"$logs" || true)))
    bar=$(awk -v t="$t" 'BEGIN { n = int(t * 20 + 0.5); if (n < 1) n = 1; if (n > 50) n = 50; while (n--) printf "#" }')
    note=""
    if grep -q 'hedge:.*answered first' <<<"$logs"; then
      hedged=$((hedged + 1))
      note="  <- hedged, $(sed -nE 's/.*(copy [0-9]+ of [0-9]+) answered first.*/\1 won/p' <<<"$logs")"
    fi
    printf '  order %2d  %s  %5.2fs  %s%s\n' "$i" "$code" "$t" "$bar" "$note"
    if [[ -n $show && -n $note ]]; then
      grep -E 'hedge:|abandoned|replayed' <<<"$logs" || true
    fi
  done
  printf '%s\n' "${times[@]}" | sort -n > bin/times
  awk -v calls="$calls" -v n="$n" -v hedged="$hedged" '{ t[NR] = $1 } END {
    p95 = int(0.95 * NR + 0.999); if (p95 < 1) p95 = 1
    for (i = 1; i <= NR; i++) if (t[i] > 0.5) slow++
    printf "\n  => %d of %d orders took over 0.5s | median %.2fs, p95 %.2fs, slowest %.2fs\n",
      slow, n, t[int((NR + 1) / 2)], t[p95], t[NR]
    printf "     %d inventory calls for %d orders (%d of them hedged)\n", calls, n, hedged }' bin/times
}

header "Inventory: usually 20-30ms, but 1 request in 5 takes an extra second" \
  "(slow_rate 0.2, slow_latency 1s: the long tail real services have)"
faults '{"latency":"20ms","jitter":"10ms","slow_rate":0.2,"slow_latency":"1s"}'

header "1. 20 orders WITHOUT hedging" \
  "About 1 in 5 orders waits the full extra second. Retrying would not help:" \
  "nothing fails, it is just slow."
run_orders 8091 20

header "2. The same 20 orders WITH hedging: another copy every 100ms without an answer, up to 2 extra" \
  "A slow order gets a second chance at 100ms. That copy is quick 4 times in 5, so most" \
  "slow orders finish in about 130ms. If it is unlucky too, a third copy goes at 200ms." \
  "All copies carry the same idempotency key, so the stock is reserved once either way."
run_orders 8090 20 show

header "3. When inventory is slow for EVERYONE (300ms each), hedging cannot help" \
  "Every copy is just as slow as the first. Every order now costs 3 calls" \
  "and is no faster: hedging cuts a tail, it does not fix a slow service."
faults '{"latency":"300ms"}'
echo "  without hedging:"
run_orders 8091 5
echo
echo "  with hedging:"
run_orders 8090 5
echo
