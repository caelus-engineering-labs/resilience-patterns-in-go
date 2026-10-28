#!/usr/bin/env bash
# Rate limiter demo. Usage:
#
#   ./demo.sh [strategy]   one of: fixed-window sliding-log sliding-window token-bucket leaky-bucket
#   ./demo.sh all          each strategy in turn
#
# Starts inventory and orders with a per-client limit of 5 requests per second
# using the chosen strategy, sends a few traffic shapes at it, and after each
# one prints the requests and then the rate limiter's decisions, in order.
set -euo pipefail
cd "$(dirname "$0")"

# Windows' curl ends its output lines with \r\n, and a stray \r turns a time
# like 0.08 into "invalid number". Every curl here goes through this filter.
curl() { command curl "$@" | tr -d '\r'; }

strategies=(fixed-window sliding-log sliding-window token-bucket leaky-bucket)
strategy=${1:-token-bucket}
if [[ $strategy == all ]]; then
  for s in "${strategies[@]}"; do "$0" "$s"; done
  exit
fi
if [[ ! " ${strategies[*]} " == *" $strategy "* ]]; then
  echo "usage: $0 [$(IFS='|'; echo "${strategies[*]}")|all]" >&2
  exit 2
fi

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
  "$@" 2> >(awk -v n="$name" '{ t = $2; sub(/^[0-9\/]+ [0-9:.]+ /, ""); printf "%s\t%s\n", t, $0; fflush() }' >> "$log") &
  pids+=($!)
}
run inventory bin/inventory -addr :9001
run orders    bin/orders -addr :8090 -inventory http://localhost:9001 \
                -rate-strategy "$strategy" -rate-limit 5 -rate-window 1s
sleep 1

seen=$(wc -l < "$log")
# show_decisions: the rate limiter's log lines since last time, in time order
show_decisions() {
  sleep 0.2
  echo
  echo "  what the rate limiter decided (time, client, verdict, why):"
  tail -n +"$((seen + 1))" "$log" | sort -s -t $'\t' -k1,1 | grep -F "[$strategy]" |
    awk -F'\t' '{ printf "      %s  %s\n", substr($1, 1, 12), $2 }'
  seen=$(wc -l < "$log")
}
header() { printf '\n== %s ==\n' "$1"; shift; printf '   %s\n' "$@"; echo; }

# order_curl <client> <out> <url...>: POST one order per URL as <client>, body to
# <out>, then a line "<url> <code> <time> <Retry-After>" per order.
order_curl() {
  local client=$1 out=$2; shift 2
  curl -s -o "$out" -w '%{url} %{http_code} %{time_total} %header{retry-after}\n' --max-time 10 \
    -H "X-Client-ID: $client" -H 'Content-Type: application/json' -d '{"sku":"PHONE-X","qty":1}' "$@" || true
}

# report <client> <idx> <code> <time> [retry]: print a single line for an order placed
report() {
  local client=$1 idx=$2 code=$3 t=$4 retry=${5:-} detail body
  body=$(cat "bin/body.$client.$idx" 2>/dev/null || true); rm -f "bin/body.$client.$idx"
  case $code in
    201) detail="confirmed as $(sed -E 's/.*"id":"([^"]*)".*/\1/' <<<"$body")" ;;
    429) detail="too many requests, Retry-After: ${retry}s" ;;
    *)   detail=$(sed -E 's/.*"error":"([^"]*)".*/\1/' <<<"$body") ;;
  esac
  printf '  %-6s #%-2s ->  %s  %5.2fs  %s\n' "$client" "$idx" "$code" "$t" "$detail"
}

# one <client> <idx>: place one order, print a single line for it
one() {
  local client=$1 idx=$2 url code t retry
  read -r url code t retry < <(order_curl "$client" "bin/body.$client.$idx" http://localhost:8090/orders)
  report "$client" "$idx" "$code" "$t" "$retry"
}

# burst <client> <from> <to>: those orders all at once, printed in order.
# One curl sends them all in parallel (-Z; ?n=[from-to] makes a request per n,
# #1 is n). A curl per order started from the shell would not do: Git Bash on
# Windows starts processes so slowly that they arrive one after another.
burst() {
  local client=$1 url code t retry
  order_curl "$client" "bin/body.$client.#1" -Z --parallel-immediate --parallel-max 50 \
      "http://localhost:8090/orders?n=[$2-$3]" |
    while read -r url code t retry; do report "$client" "${url##*=}" "$code" "$t" "$retry"; done |
    sort -t'#' -k2 -n
}

# Sleep until the wall clock is <fraction> into a second (windows are aligned to seconds).
until_fraction() {
  perl -MTime::HiRes=time,sleep -e '$f = time - int(time); $d = $ARGV[0] - $f; $d += 1 if $d < 0.05; sleep $d' "$1"
}
quiet() { sleep 1.5; seen=$(wc -l < "$log"); }  # let every limiter forget the last scenario

printf '\n#### strategy: %s, limit: 5 requests per second per client ####\n' "$strategy"
case $strategy in
  fixed-window)   echo "Counts requests in clock-aligned 1s windows; the count resets at every whole second." ;;
  sliding-log)    echo "Remembers each request's time; allows one if fewer than 5 happened in the last 1s." ;;
  sliding-window) echo "Estimates the last 1s from two counts: last window's, weighted by overlap, plus this one's." ;;
  token-bucket)   echo "A bucket of 5 tokens refilled at 5/s. Each request takes one. Allows bursts of up to 5." ;;
  leaky-bucket)   echo "Requests queue in a bucket of 5 and leave one every 200ms. Bursts are delayed, not refused." ;;
esac

header "1. alice sends a burst of 8 at once" \
  "Only 5 per second are allowed. What happens to the other 3?" \
  "(Requests sent together arrive in any order, so which numbers get the 429s varies." \
  " The decisions below are in the order the rate limiter saw them.)"
burst alice 1 8
show_decisions

quiet
header "2. alice sends at a steady 4 per second (one every 250ms)" \
  "Under the limit, so every strategy should allow all of them."
for i in 1 2 3 4 5 6; do one alice "$i"; sleep 0.25; done
show_decisions

quiet
header "3. The window edge: 5 at 0.85s into a second, 5 more 200ms later (just past the edge)" \
  "10 requests in 200ms, double the limit. fixed-window resets its count at the edge and" \
  "lets all 10 through. The others remember the first 5: the sliding ones allow none of" \
  "the second burst, and the buckets 1 (200ms is enough to refill or drain exactly one)."
until_fraction 0.85
burst alice 1 5 > bin/edge.1 & first=$!
sleep 0.2                       # 200ms after the first burst *started*, not after it finished
burst alice 6 10 > bin/edge.2 & second=$!
wait "$first" "$second"
cat bin/edge.1 bin/edge.2; rm -f bin/edge.1 bin/edge.2
show_decisions

quiet
header "4. Fairness: bob floods with 10 at once, and alice sends 1 at the same moment" \
  "Limits are per client (X-Client-ID), so bob's flood does not use up alice's allowance."
burst bob 1 10 & flood=$!
one alice 1 & polite=$!
wait "$flood" "$polite"   # not a bare wait: that would wait for the services too
show_decisions

quiet
header "5. A well-behaved client: alice gets a 429, waits for Retry-After, and tries again" \
  "Retry-After says when to come back. Coming back sooner would only be refused again."
out=$(burst alice 1 6); echo "$out"
retry_after=$(sed -n 's/.*Retry-After: \([0-9]*\)s.*/\1/p' <<<"$out" | sort -n | tail -1)
echo "  ... alice waits ${retry_after:-0}s, as the Retry-After header told her ..."
retry_after=${retry_after:-0}
sleep "$retry_after"
one alice 7
show_decisions
echo
