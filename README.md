# Resilience Patterns in Go

Two small REST services, used as a test bed for adding resilience patterns
one at a time.

```
client --> orders :8090 --POST /reservations--> inventory :9001
           (upstream)                           (downstream, with a fault injector)
```

Placing an order means reserving stock in inventory. You can make inventory
slow or flaky at runtime, so each pattern can be shown failing first and then
fixed.

Only the standard library is used.

## Branches

Each pattern builds on the one before it.

| Branch | Adds |
|---|---|
| `main` | The two services, with no resilience at all |
| `01-timeout-pattern` | A deadline on every call to inventory |
| `02-retry-pattern` | Retries with exponential backoff and jitter, made safe by idempotency keys |
| `03-circuit-breaker` | Stop calling inventory for a while once it keeps failing |
| `04-bulk-head` | Cap how many calls to inventory can be in flight at once |
| `05-rate-limiter` | Limit how often each client may place orders, with five strategies to choose from |
| `06-fallback` | Accept orders as pending while inventory is unavailable, and reserve them later |
| `07-hedged-requests` | Send another copy of a slow call and take the first answer |
| `08-deadline-propagation` | A time budget per order, shared with inventory so it can refuse or stop work nobody will wait for |
| `09-load-shedding` | Inventory refuses work it has no room for, background work first, instead of letting a queue grow |
| `10-retry-budget` | Cap retries across all calls at about 10% of traffic, so retrying never multiplies the load |
| `11-adaptive-concurrency` | Let the bulkhead find its own size, and follow inventory's capacity as it changes (**this branch**) |

## Layout

| Path | What it is |
|---|---|
| [internal/inventory/store.go](internal/inventory/store.go) | In-memory stock and reservations |
| [internal/inventory/faults.go](internal/inventory/faults.go) | Fault injector: latency, jitter, failure rates and a worker limit, changeable while running |
| [internal/inventory/server.go](internal/inventory/server.go) | Inventory HTTP API, admin endpoint, one access-log line per request |
| [internal/orders/client.go](internal/orders/client.go) | `InventoryClient`, where every resilience pattern is added. The timeout is in `reserveOnce`; `Reserve` wraps it in the breaker, the bulkhead, then the retry loop |
| [internal/orders/retry.go](internal/orders/retry.go) | `RetryPolicy` and `Retryable`: the retry pattern itself |
| [internal/orders/budget.go](internal/orders/budget.go) | `RetryBudget`: retries as a share of calls, shared by all of them |
| [internal/orders/breaker.go](internal/orders/breaker.go) | `Breaker`: the circuit breaker, about 150 lines with comments |
| [internal/orders/bulkhead.go](internal/orders/bulkhead.go) | `Bulkhead`: a buffered channel used as a semaphore, about 60 lines |
| [internal/orders/adaptive.go](internal/orders/adaptive.go) | `AdaptiveBulkhead`: a bulkhead that sizes itself with AIMD, and the `ConcurrencyLimit` interface both kinds satisfy |
| [internal/orders/ratelimit.go](internal/orders/ratelimit.go) | `Limiter` interface, `NewLimiter`, and the `RateLimit` middleware that answers 429 and logs every decision |
| [internal/orders/ratelimit_strategies.go](internal/orders/ratelimit_strategies.go) | The five strategies, 40 to 65 lines each with comments |
| [internal/orders/hedge.go](internal/orders/hedge.go) | Hedging: another copy of a slow attempt, first answer wins, about 90 lines with comments |
| [internal/orders/fallback.go](internal/orders/fallback.go) | The fallback: an in-memory order book, the pending queue and the reconciler |
| [internal/orders/server.go](internal/orders/server.go) | Orders HTTP API that maps inventory answers to HTTP statuses, and falls back to pending |
| [internal/inventory/shedding.go](internal/inventory/shedding.go) | Inventory's load shedder and its admin endpoint |
| [cmd/inventory](cmd/inventory/main.go), [cmd/orders](cmd/orders/main.go) | Binaries |
| [cmd/loadgen](cmd/loadgen/main.go) | Sends orders at a steady rate and reports, second by second, how many were confirmed, shed or late |
| [demo.sh](demo.sh) | Doubles inventory's capacity halfway through a heavy load, and compares a fixed bulkhead of 40, a fixed one of 4, and an adaptive one |

## Run it

```sh
./demo.sh
go test -race ./...
```

Or run the pieces yourself, in separate terminals:

```sh
go run ./cmd/inventory
go run ./cmd/orders
curl -d '{"sku":"LAPTOP-14","qty":2}' localhost:8090/orders
```

Stock starts at `LAPTOP-14: 50`, `PHONE-X: 100`, `MONITOR-27: 5`, plus
`PAPERCLIP: 1,000,000` so that load tests never run out, and resets
when inventory restarts.

## API

**orders**

| Request | Responses |
|---|---|
| `POST /orders` `{"sku","qty"}`, optional `X-Client-ID` header | `201` order confirmed, `202` order pending (inventory unavailable; `Location: /orders/{id}`), `429` rate limited (with `Retry-After`), `400` bad input, `404` unknown SKU, `409` out of stock, `502` inventory failed, `503` circuit open or bulkhead full (inventory not called), `504` inventory too slow. With the fallback on, 502, 503 and 504 become `202` until the pending queue is full |
| `GET /orders/{id}` | `200` the order, with `status` `confirmed`, `pending`, `rejected` or `failed`, and a `reason` for the last three. `404` if there is no such order |
| `GET /healthz` | `200` `{"status":"ok","inventory_circuit":"closed","inventory_in_flight":"2 of 10","pending_orders":0}`. The circuit can also be `open`, `half-open` or `disabled`; in flight is `no limit` without a bulkhead |

**inventory**

| Request | Responses |
|---|---|
| `POST /reservations` `{"sku","qty"}`, optional `Idempotency-Key`, `X-Request-Timeout-Ms` and `X-Priority: low` headers | `201` reservation, `400`, `404`, `409`, `422` key reused for a different request, `503` injected failure, `503` with `X-Load-Shed: true` and `Retry-After` when shedding load, `504` with `X-Deadline-Exceeded: true` when the caller's deadline is too short or passed |
| `GET /stock/{sku}` | `200` `{"sku","available"}`, `404` |
| `GET /admin/faults` | current fault config |
| `PUT /admin/faults` | replace it |
| `GET /admin/shedding` | current load shedding config |
| `PUT /admin/shedding` | replace it, e.g. `{"max_queue":4,"max_queue_low":0}`; `max_queue` 0 turns shedding off |
| `GET /healthz` | `200` |

Faults apply only to `/reservations` and `/stock`, so health and admin
routes keep working however broken the service is.

## Breaking inventory

Startup flags set the initial faults: `-latency 20ms -jitter 10ms -fail-rate 0 -fail-after-rate 0 -workers 0 -slow-rate 0 -slow-latency 0`.
Change them while it runs:

```sh
curl -X PUT -d '{"fail_rate":0.5}'                 localhost:9001/admin/faults  # half of all calls get a 503
curl -X PUT -d '{"fail_after_rate":0.5}'           localhost:9001/admin/faults  # half do the work, then get a 503
curl -X PUT -d '{"latency":"2s","jitter":"1s"}'    localhost:9001/admin/faults  # slow
curl -X PUT -d '{"latency":"100ms","workers":4}'   localhost:9001/admin/faults  # 4 at a time, the rest queue
curl -X PUT -d '{"slow_rate":0.2,"slow_latency":"1s"}' localhost:9001/admin/faults  # 1 in 5 takes a second longer
curl -X PUT -d '{}'                                localhost:9001/admin/faults  # healthy again
```

`fail_rate` fails before any work is done. `fail_after_rate` reserves the
stock and then answers 503, which is what a lost response or a dropped
connection looks like to the caller. The caller cannot tell the two apart.

`workers` gives inventory a fixed pool, like a real service with a limited
number of threads or database connections. Requests beyond the pool wait in
a queue, so latency grows with load. A caller that gives up while queued
leaves the queue.

`slow_rate` and `slow_latency` give inventory a long tail: most requests are
quick, and a few, picked at random, are far slower. Real services look like
this, because of garbage collection pauses, cold caches or a busy neighbour
on the same host.

`PUT` replaces the whole config, so any field you leave out goes back to zero.
Stopping the inventory process is the "down" case: orders gets connection
refused.

## The timeout pattern

Without a timeout, orders is only as fast as inventory. If inventory takes
30 seconds, every order takes 30 seconds, and each of them holds a goroutine
and a connection the whole time. A timeout puts an upper bound on how long
orders waits, whatever inventory does.

```sh
go run ./cmd/orders -timeout 500ms   # the default; 0 waits forever
```

The pattern is a few lines in
[`reserveOnce`](internal/orders/client.go):

```go
ctx, cancel = context.WithTimeoutCause(ctx, c.Timeout, ErrTimeout)
defer cancel()
```

The decisions that matter:

1. **One deadline covers the whole call.** The context deadline bounds
   connecting, sending the request, waiting for the status line and reading
   the body. `Transport.ResponseHeaderTimeout`, by contrast, covers only the
   wait for headers, so a slow body can still hang. `http.Client.Timeout`
   also covers everything, but it is fixed per client. A context can be
   different for each call, and it composes with the caller's own deadline:
   whichever is sooner wins.
2. **Pick it from the downstream's normal latency.** Inventory usually
   answers in 20-30 ms, so 500 ms leaves plenty of room for a slow but
   healthy response, and still cuts off one that is stuck. Set it well
   above the downstream's p99 and below what your own caller will wait.
3. **Say what happened.** A timeout becomes `ErrTimeout` and HTTP `504
   Gateway Timeout`. Any other inventory failure is `502 Bad Gateway`.
   `WithTimeoutCause` is how the code tells "our timeout fired" apart from
   "our caller hung up" or "our caller's deadline passed". Only the first
   one is reported as a timeout (`TestCallerDeadlineIsNotOurTimeout`).
4. **Giving up reaches the other side.** When the deadline passes, the
   HTTP client closes the connection, inventory's `r.Context()` is
   cancelled, and its handler stops. In the inventory log that is
   `POST /reservations -> abandoned after 501ms, caller hung up`. Without
   this, a timeout only hides
   the work. Inventory would keep doing it for nobody.

The demo on `01-timeout-pattern` shows timeouts on their own, next to a copy
of orders without one. The demo on `02-retry-pattern` shows them working
with retries.

### A timeout is an unknown outcome

When orders stops waiting, it does not know whether inventory reserved the
stock. In this lab the injected latency comes *before* the work, so a
timed-out call never reserves anything. In a real system the work might
finish a moment after the caller gave up. That matters as soon as you
retry after a timeout, which is what the next section is about.

### Not covered here

The server-side timeouts on `http.Server` (`ReadHeaderTimeout`,
`ReadTimeout`, `WriteTimeout`, `IdleTimeout`) protect a service from slow
*clients*. They are worth setting in production, but this lab is about
calling a slow dependency, so they are left out.

## The retry pattern

Some failures go away by themselves: a pod restarting, a connection reset,
a brief overload, one unlucky slow response. Trying again a moment later
turns those into successes, and the caller never notices.

```sh
go run ./cmd/orders -timeout 500ms -attempts 4 -backoff 50ms -max-backoff 1s   # the defaults
```

[`RetryPolicy.Do`](internal/orders/retry.go) is about 30 lines.
[`Reserve`](internal/orders/client.go) wraps it around `reserveOnce`, so
**each attempt gets its own timeout**. The decisions that matter:

1. **Only retry what might change.** [`Retryable`](internal/orders/retry.go)
   retries 429, 502, 503, 504, transport errors and our own `ErrTimeout`.
   It does not retry `404 unknown sku` or `409 out of stock`, because the
   same question always gets the same answer. It also does not retry 400,
   422 or 500: a request that is broken is still broken the second time,
   and repeating it only adds load.
2. **Back off exponentially, with jitter.** The wait before try *n* is random
   in `[0, min(max-backoff, backoff * 2^(n-1)))`. Without the doubling, a
   struggling service gets hit just as hard while it tries to recover.
   Without the randomness, every caller that failed at the same moment
   retries at the same moment too.
3. **Cap the attempts.** After `-attempts` tries the error is returned as
   `giving up after 4 attempts: ...`. Orders answers `504` if the last
   attempt timed out and `502` otherwise.
4. **Stop when the caller stops.** If the incoming request is cancelled, Do
   stops at once, even in the middle of a backoff wait. Retrying for someone
   who has gone away is wasted work. Only the *parent* context is checked
   for this. An attempt that hit its own timeout leaves the parent alive, so
   the attempt is retried.

### Timeouts and retries together

A timeout on each attempt turns a stuck call into a failure that can be
retried. With jitter of 600 ms and a 300 ms timeout, about half of all first
attempts time out, but the retry usually lands on a fast response (from the
`02-retry-pattern` demo):

```
  orders, with keys   LAPTOP-14 x1  ->  201   0.53s  confirmed as ord-5
      orders           | attempt 1/4 failed: inventory timed out: no answer within 300ms; retrying in 15ms
      inventory        | POST /reservations -> abandoned after 302ms, caller hung up
      inventory        | POST /reservations -> 201 Created (202ms)
      orders           | LAPTOP-14 x1 -> 201 ord-5 confirmed in 525ms
```

The price is time. The worst case for one order is now
`attempts x timeout + all the backoff waits`. With the defaults that is
4 x 500 ms plus up to 50 + 100 + 200 ms, about 2.35 s. Choose the two
numbers together, against what your own callers will wait.

### Retries need idempotency

Retrying a `POST` is only safe if repeating it does no harm. Suppose
inventory reserves the stock and then the response is lost, or arrives after
our timeout. To orders that is a failure, so it retries, and inventory
reserves the stock again.

The fix is an **idempotency key**. `Reserve` makes one random key per order
and sends it as `Idempotency-Key` on every attempt. Inventory remembers which
reservation each key produced. A repeat of the same key gets the original
reservation back (`Idempotent-Replayed: true`) and takes no more stock. The
same key with a different SKU or quantity gets `422`.

The demo on `02-retry-pattern` runs a second orders on :8091 with
`-no-idempotency-keys`. It then
sets `fail_after_rate` to 0.5 and places 5 orders through each one. A
typical run (the second number varies from run to run):

```
== 6. ... WITH idempotency keys ==
  stock of PHONE-X: 100 before, 95 after, for 5 orders.
== 7. Same again, WITHOUT idempotency keys ==
  stock of PHONE-X: 95 before, 81 after, for 5 orders.
```

With keys, the log shows `replayed res-9 for idempotency key ...` each time a
retry arrives for a reservation that already exists.

`TestLostResponsesWithAndWithoutKeys` checks the same thing deterministically.
`TestTimedOutAfterWorkIsReservedOnce` covers the timeout version: two attempts
reserve the stock and then hang past the timeout, and the order still takes
exactly one unit.

Keys prevent duplicates. They do not prevent orphans. If every attempt
loses its response (0.5^4, about 6% of orders in the demo), orders answers
502 while inventory still holds one reservation for it. Nothing owns that
stock. Real systems clean this up with reservations that expire, or with a
compensating "release" call. Both are outside this lab.

### What retries make worse

When inventory is down or stuck, every order now makes 4 calls instead of 1
and waits for all of them. Across many callers, retries add load to a
service that is already struggling. The circuit breaker below is the answer.

## The circuit breaker pattern

Timeouts and retries treat every order on its own. Each order finds out
for itself that inventory is down, and pays 4 x 300 ms to do it. A circuit
breaker remembers. After enough failures in a row it stops calling inventory
for a while and answers at once instead. Callers get a fast `503`, and
inventory gets a break to recover in.

```
           5 failures in a row               OpenFor has passed
 closed ------------------------> open ------------------------> half-open
   ^                               ^                                 |
   |                               +------- trial call fails --------+
   +------------------------------- trial call succeeds -------------+
```

- **Closed:** every call goes through. Consecutive failures are counted, and
  any success resets the count to zero.
- **Open:** every call is refused at once with `ErrCircuitOpen`. Nothing
  reaches inventory.
- **Half-open:** once `OpenFor` has passed, exactly one trial call goes
  through, and everyone else is still refused. If the trial succeeds, the
  circuit closes. If it fails, the circuit opens for another `OpenFor`.

### Configuration

The breaker has two settings, both passed in from outside as flags on
orders:

| Flag | Default | Meaning |
|---|---|---|
| `-breaker-failures` | `5` | Consecutive inventory failures that open the circuit. `0` turns the breaker off |
| `-breaker-open-for` | `5s` | How long the circuit stays open before it lets a trial call through |

```sh
go run ./cmd/orders -breaker-failures 5 -breaker-open-for 5s   # the defaults
go run ./cmd/orders -breaker-failures 0                        # no breaker
curl localhost:8090/healthz                                    # {"inventory_circuit":"closed",...}
```

In code, the same two settings are a `BreakerConfig`, passed to
`NewBreaker` together with the function that decides what counts as a
failure and a `log.Printf`-style function for the narration below.

### The decisions that matter

1. **Count only what says inventory is unwell.**
   [`IsInventoryFailure`](internal/orders/client.go) counts 5xx, 429,
   timeouts and transport errors. A `409 out of stock` means inventory is
   working fine. A `400` or `422` means our request was wrong. Neither
   should open the circuit.
2. **The breaker wraps each attempt, inside the retry loop.** Every attempt
   counts towards the threshold. Once the circuit opens, `Retryable` treats
   `ErrCircuitOpen` as final, so the remaining retries stop at once instead
   of waiting through their backoff for an answer that is already known.
3. **One trial call, not a flood.** In half-open, only one caller gets
   through. If every waiting order were let through at once, a recovering
   inventory would get the whole backlog at the worst possible moment.
4. **A caller hanging up decides nothing.** If the incoming request is
   cancelled, the call is not counted as a success or a failure. A trial
   abandoned that way leaves the circuit half-open for the next caller.
5. **Say what happened.** An open circuit is `503 Service Unavailable` with
   `circuit open, next trial call in 2.4s`. That is different from `502`
   (inventory failed) and `504` (inventory too slow): this time orders did
   not even try.

### What the demo shows

The demo on `03-circuit-breaker` runs orders with `-breaker-failures 5 -breaker-open-for 3s` on
:8090, and a copy with `-breaker-failures 0` on :8091 for comparison.
Inventory hangs, then recovers:

| Scenario | What happens |
|---|---|
| 2. Inventory hangs, no breaker | 3 orders, 5.0 s, 12 calls reach inventory. Every order pays for 4 timeouts |
| 3. Same, with the breaker | 6 orders, about 2.9 s, 5 calls reach inventory. The circuit opens during order 2. Orders 3-6 get `503` in 0.00 s |
| 4. 3 s later, still down | `open -> half-open`, one trial call times out, `half-open -> open` |
| 5. Inventory recovers | Still `503` until the open period ends. Then the trial succeeds, `half-open -> closed`, orders flow |

### Reading the log

The breaker narrates itself in the orders log, one line per change and
always with the reason. States are in capitals so they stand out:

```
inventory failure 1 of 5 in a row, circuit stays CLOSED
inventory answered, failure count reset (was 1 of 5), circuit stays CLOSED
inventory failure 4 of 5 in a row, circuit stays CLOSED
circuit CLOSED -> OPEN: 5 inventory failures in a row. Refusing calls for 3s
circuit OPEN -> HALF-OPEN: 3s is up, letting one trial call through to see if inventory is back
circuit HALF-OPEN -> OPEN: trial call failed (inventory timed out: no answer within 300ms). Refusing calls for another 3s
circuit HALF-OPEN -> CLOSED: trial call succeeded, inventory is back. Calls flow normally again
```

A refused call shows up on the order's own line as `503 refused by the
breaker, inventory not called`. `TestBreakerNarratesTheCycle` pins this
wording down.

In that demo, each order line also shows the circuit state *after* that
order, and the log lines of both services follow it in time order (the
services log with microsecond timestamps so the demo can sort them).
Here is the outage reaching the threshold:

```
  orders, breaker     LAPTOP-14 x1  ->  504   1.36s  circuit CLOSED     giving up after 4 attempts: ...
      orders              | inventory failure 1 of 5 in a row, circuit stays CLOSED
      ...
      orders              | inventory failure 4 of 5 in a row, circuit stays CLOSED
  orders, breaker     LAPTOP-14 x1  ->  503   0.34s  circuit OPEN       inventory unavailable: circuit open, next trial call in 2.96s
      orders              | circuit CLOSED -> OPEN: 5 inventory failures in a row. Refusing calls for 3s
      orders              | attempt 1/4 failed: inventory timed out: no answer within 300ms; retrying in 39ms
      inventory           | POST /reservations -> abandoned after 300ms, caller hung up
      orders              | LAPTOP-14 x1 -> 503 refused by the breaker, inventory not called: circuit open, next trial call in 2.96s (342ms)
  orders, breaker     LAPTOP-14 x1  ->  503   0.00s  circuit OPEN       inventory unavailable: circuit open, next trial call in 2.742s
      orders              | LAPTOP-14 x1 -> 503 refused by the breaker, inventory not called: circuit open, next trial call in 2.742s (0s)
```

And recovery, a few seconds later:

```
  orders, breaker     LAPTOP-14 x1  ->  201   0.00s  circuit CLOSED     confirmed as ord-2
      orders              | circuit OPEN -> HALF-OPEN: 3s is up, letting one trial call through to see if inventory is back
      inventory           | POST /reservations -> 201 Created (0s)
      orders              | circuit HALF-OPEN -> CLOSED: trial call succeeded, inventory is back. Calls flow normally again
      orders              | LAPTOP-14 x1 -> 201 ord-2 confirmed in 2ms
```

### Kept simple on purpose

- **Consecutive failures, not a failure rate.** Production breakers often
  open when, say, 50% of the calls in the last 10 seconds failed, with a
  minimum number of calls. "N in a row" is easier to reason about, and it
  works well when failures come in bursts, as they do in an outage.
- **One breaker per orders process.** Each instance of orders learns about
  inventory on its own. Sharing that state between instances costs more
  than it is worth for most systems.
- **Recovery is noticed late.** An open circuit cannot see that inventory
  came back. Orders keep getting `503` until the next trial call, at most
  `-breaker-open-for` later. A shorter open period notices recovery sooner,
  but checks a still-broken inventory more often.

## The bulkhead pattern

A ship's hull is split into watertight compartments, called bulkheads, so
one leak floods one compartment and not the whole ship. In software, a
bulkhead gives each dependency a fixed budget of concurrent calls. However
slow or busy that dependency gets, it can never hold more than its share of
our goroutines and connections, and it is never sent more than that many
requests at once.

```sh
go run ./cmd/orders -bulkhead-max 10 -bulkhead-wait 100ms   # the defaults
go run ./cmd/orders -bulkhead-max 0                         # no bulkhead
curl localhost:8090/healthz                                 # "inventory_in_flight":"3 of 10"
```

| Flag | Default | Meaning |
|---|---|---|
| `-bulkhead-max` | `10` | Inventory calls allowed in flight at once. `0` turns the bulkhead off |
| `-bulkhead-wait` | `100ms` | How long a call waits for a free slot before it is refused. `0` refuses at once |

[`Bulkhead`](internal/orders/bulkhead.go) is a buffered channel used as a
semaphore: sending a token takes a slot, receiving it back frees the slot.

### Why it matters even in Go

Goroutines are cheap, so orders itself will not run out of threads the way
a thread-pool server would. The scarce resource is downstream. Inventory
can only work on so many requests at once, and anything above that waits
in its queue. Every caller in that queue is on the clock, so a burst turns
into timeouts, timeouts turn into retries, and retries make the queue
longer. Without a bulkhead, orders has no way to stop sending.

### The decisions that matter

1. **Size it to the dependency, not to the caller.** Inventory in the demo
   has 4 workers, so the bulkhead has 4 slots. More slots than the
   dependency can serve only moves the queue from orders to inventory,
   where it costs timeouts instead of a fast refusal.
2. **Wait a little, then refuse.** A short `-bulkhead-wait` absorbs small
   bursts: a slot frees up every few milliseconds when calls are fast. A
   long wait is just a queue under another name.
3. **It wraps each attempt, outside the breaker.** The order of the layers,
   from the outside in, is retry, bulkhead, breaker, timeout. A bulkhead
   refusal never reaches the breaker. It says nothing about inventory's
   health, so it must not reset the failure count or decide a trial call.
   Retries wait for their backoff *without* holding a slot.
4. **A full bulkhead is not retried.** It is a sign of overload, and
   retrying overload makes it worse. Orders answers `503` with
   `orders is at capacity for inventory calls`, which is different from
   `circuit open` (inventory is unwell) and `504` (inventory too slow).

### What the demo shows

The demo on `04-bulk-head` gives inventory 4 workers at 100 ms per request, which is 40
requests a second. It then sends a burst of 20 orders at once through a
copy of orders without a bulkhead (:8091), and then through one with
`-bulkhead-max 4 -bulkhead-wait 250ms` (:8090). Both have the same 300 ms
timeout, retries and breaker. Each burst ends with a summary:

```
  => orders, no bulkhead: 12 confirmed,  0 timed out (504),  8 refused by breaker,  0 refused by bulkhead
                         20 calls reached inventory, 8 of them abandoned half-done (wasted work)
                         slowest answer 0.35s, circuit now OPEN

  => orders, bulkhead:   12 confirmed,  0 timed out (504),  0 refused by breaker,  8 refused by bulkhead
                         12 calls reached inventory, 0 of them abandoned half-done (wasted work)
                         slowest answer 0.31s, circuit now CLOSED
```

The same number of orders succeed. Inventory's capacity is the limit,
and no pattern on the caller's side can raise it. What the bulkhead changes
is everything around that limit:

- **No wasted work.** Without it, 8 calls sat in inventory's queue until
  orders gave up on them. Inventory spent workers on requests nobody was
  waiting for any more.
- **No false alarm.** Without it, those timeouts tripped the circuit
  breaker. An overload looked like an outage, and the next ordinary order
  (demo step 2) was refused for 5 seconds. With it, the breaker never saw a
  failure and the next order went straight through (step 4).
- **The right error.** The 8 extra orders are refused quickly, with an
  error that says orders is at capacity, not that inventory is broken.

### Kept simple on purpose

- **One compartment.** Orders has one dependency, so it has one bulkhead.
  A service that calls several dependencies gives each its own, which is
  where the name really earns its keep: a slow payments service can then
  use up the payments slots, but never the inventory ones.
- **A fixed size.** An adaptive limit, which grows and shrinks from
  observed latency, finds the right size by itself: see
  `11-adaptive-concurrency`.
- **Per process.** Each orders instance has its own slots. With 3
  instances of orders and a 4-slot bulkhead, inventory can still get 12
  calls at once, so size it with the number of instances in mind.

## The rate limiter pattern

The patterns so far protect orders from inventory. A rate limiter protects
orders, and everything behind it, from its own callers. Each client may
place at most N orders per window. Anything over that is refused with
`429 Too Many Requests` and a `Retry-After` header, before it costs any
work. Limits are per client: the `X-Client-ID` header (think API key), or
the caller's IP address without one. That way a noisy client cannot use up
everyone else's allowance.

```sh
go run ./cmd/orders -rate-strategy token-bucket -rate-limit 10 -rate-window 1s   # the defaults
go run ./cmd/orders -rate-strategy none                                          # no limit
curl -H 'X-Client-ID: alice' -d '{"sku":"PHONE-X","qty":1}' localhost:8090/orders
```

| Flag | Default | Meaning |
|---|---|---|
| `-rate-strategy` | `token-bucket` | `fixed-window`, `sliding-log`, `sliding-window`, `token-bucket`, `leaky-bucket`, or `none` |
| `-rate-limit` | `10` | Requests allowed per client... |
| `-rate-window` | `1s` | ...per this long |

### Five strategies, one setting

All five take the same "N per window" setting. They differ in what "per
window" means, which shows up in how they treat a burst, and a burst that
straddles the edge of a window:

| Strategy | How it decides | Memory per client | Burst of 8 (limit 5/s) | 5 + 5 across a window edge, 200ms apart |
|---|---|---|---|---|
| `fixed-window` | Count per clock-aligned window (12:00:00-12:00:01, ...). The count resets at each edge | 1 counter | 5 allowed, 3 refused | **all 10 allowed** |
| `sliding-log` | Keep the time of every request; allow one if fewer than N in the last window | up to N timestamps | 5, 3 | 5: exact |
| `sliding-window` | Last window's count weighted by how much of it still overlaps, plus this window's count | 2 counters | 5, 3 | 5: nearly as good as the log |
| `token-bucket` | Bucket of N tokens, refilled at N per window. Each request takes one | 1 number, 1 time | 5, 3 | 6: 200ms refills 1 token |
| `leaky-bucket` | Requests queue in a bucket of N and leave at one every window/N. Delays instead of refusing | 1 time | 5 **delayed** 0, 200, ..., 800ms; 3 refused | 6: 200ms drains 1 |

Which to choose:

- **`token-bucket`** is the usual answer for APIs. It allows short bursts up
  to N but holds the average to the rate, and it is cheap.
- **`fixed-window`** is the simplest, and fine when the double-burst at the
  edges does not matter.
- **`sliding-log`** is exact, at the cost of storing timestamps. Good for
  small limits, such as "5 login attempts per minute".
- **`sliding-window`** is the practical middle: smooth like the log, cheap
  like the fixed window.
- **`leaky-bucket`** *shapes* traffic rather than policing it. Callers wait
  instead of being refused, and what comes out is perfectly even. Use it
  in front of something that needs a steady pace, not to answer users.

### Reading the log

Every decision is one line in the orders log: the strategy, the client,
the verdict, and the limiter's state in words. The demo prints the lines
after each scenario, in time order. Here is the window edge, the scenario
that tells the strategies apart:

```
21:31:19.904  [fixed-window]   alice    ALLOWED   5 of 5 used in window 21:31:19.000-21:31:20.000
21:31:20.119  [fixed-window]   alice    ALLOWED   1 of 5 used in window 21:31:20.000-21:31:21.000   <- new window, count reset
...
21:31:20.120  [fixed-window]   alice    ALLOWED   5 of 5 used in window 21:31:20.000-21:31:21.000   <- 10 in 216ms

21:31:32.897  [sliding-log]    alice    ALLOWED   5 of 5 in the last 1s
21:31:33.118  [sliding-log]    alice    REJECTED  5 of 5 in the last 1s, oldest at 21:31:32.894 -> 429, retry in 776ms

21:31:46.119  [sliding-window] alice    REJECTED  estimate 4.4 of 5 (last window 5 x 88% + this window 0) -> 429, retry in 81ms

[token-bucket]   alice    ALLOWED   0.5 of 5 tokens left
[token-bucket]   alice    REJECTED  0.5 of 5 tokens left, refilling at 5 per second -> 429, retry in 100ms

[leaky-bucket]   alice    DELAYED   held 776ms: 4 ahead of it, one leaves every 200ms
[leaky-bucket]   alice    REJECTED  bucket full: 5 of 5 queued, one leaves every 200ms -> 429, retry in 176ms
```

### The demo

On `05-rate-limiter`, `./demo.sh <strategy>` runs orders with a limit of 5
per second per client, then:

1. **A burst of 8 at once.** 5 allowed, 3 refused. With `leaky-bucket`,
   the 5 are spread out 200 ms apart instead.
2. **A steady 4 per second.** Under the limit: every strategy allows all of
   them.
3. **The window edge.** 5 requests at 0.85 s into a second, 5 more 200 ms
   later. Only `fixed-window` allows all 10.
4. **Fairness.** bob sends 10 at once while alice sends 1. bob gets 5,
   and alice gets hers, because her allowance is her own.
5. **Retry-After.** alice gets a 429, waits as long as `Retry-After` says,
   and her retry is allowed.

`./demo.sh all` on that branch runs the five strategies back to back, which
takes about a minute and a half.

### The decisions that matter

1. **At the front door.** The limiter runs before anything else in
   `POST /orders`, so a refused request costs a map lookup, not an
   inventory call. `/healthz` is never limited.
2. **Per client, not global.** A global limit lets one client starve all
   the others. Per-client limits give each its own allowance.
3. **Say when to come back.** `Retry-After` is in whole seconds, as HTTP
   requires, rounded up. The body and the log give the exact time. A
   client that honours it wastes no requests, and the retry pattern from
   `02-retry-pattern` already treats `429` as worth retrying.
4. **One setting for every strategy.** Changing strategy is a flag, with
   no retuning. Under the same "5 per second", their differences come from
   the strategy alone.

### Kept simple on purpose

- **In memory, per process.** Each orders instance counts on its own, so
  3 instances let a client through at 3 times the limit. Shared limits
  keep their counters in a store such as Redis.
- **State is never cleaned up.** Each client's state stays in a map
  forever. A long-running service would evict clients idle for longer
  than a window.
- **One limit for everyone.** Real APIs often have tiers (free, paid),
  per-endpoint limits, and the `RateLimit-*` headers that tell clients how
  much allowance they have left before they hit the limit.

## The fallback pattern

Every pattern so far decides how and when orders *gives up* on inventory.
None of them gives the customer anything better than an error. A fallback
answers the question "and then what?": when the real answer is not
available, give a useful lesser one instead of none.

For a read, the usual fallback is a cached or default value. Placing an
order is a write, and the fallback here is the store-and-forward one most
shops use: **accept the order now, reserve the stock later.**

```
inventory answers           ->  201 CONFIRMED                (as before)
inventory says no           ->  404 / 409                    (an answer: no fallback)
inventory unavailable       ->  202 PENDING, Location: /orders/ord-7
   ... reconciler retries every few seconds ...
      reserved              ->  PENDING -> CONFIRMED
      out of stock after all->  PENDING -> REJECTED
      still down after N s  ->  PENDING -> FAILED
```

```sh
go run ./cmd/orders -fallback -pending-max 100 -reconcile-every 2s -pending-give-up 1m   # the defaults
go run ./cmd/orders -fallback=false                                                     # errors, as before
curl localhost:8090/orders/ord-7                                                        # where is my order?
```

| Flag | Default | Meaning |
|---|---|---|
| `-fallback` | `true` | Accept orders as pending while inventory is unavailable |
| `-pending-max` | `100` | Pending orders held at once. Beyond this, orders answers `503` again |
| `-reconcile-every` | `2s` | How often the reconciler retries pending orders |
| `-pending-give-up` | `1m` | A pending order not reserved by then is `failed` |

### The decisions that matter

1. **Fall back only when there is no answer.**
   [`IsInventoryUnavailable`](internal/orders/client.go) covers an open
   circuit, a full bulkhead, timeouts, 5xx and transport errors. "Out of
   stock" and "unknown SKU" are answers. Accepting those as pending would
   only postpone the same "no".
2. **Be honest about what was promised.** `202 Accepted` and
   `"status":"pending"` say "we have your order", not "we have your stock".
   A pending order can still be `rejected` once inventory answers, and the
   demo shows exactly that. Whether that risk is acceptable is a business
   decision. A shop might allow it for small orders only, for example.
3. **Keep the order's idempotency key.** Each order gets one key, used by
   every attempt: the retries during the original request and every
   reconciler attempt after it. If an attempt that looked like a failure
   had in fact reserved the stock, the reconciler gets that reservation
   back instead of making a second one (`TestReconcilerReusesTheOrdersKey`).
4. **The reconciler is a polite client.** It goes through the same retry,
   bulkhead and breaker as everything else. It works oldest first, and
   stops a round at the first order that finds inventory still
   unavailable, so a round costs one call, or none while the circuit is
   open. Its call after an outage is usually the breaker's trial call.
5. **The fallback has limits too.** At most `-pending-max` orders wait at
   once, and each waits at most `-pending-give-up`. Without those limits, a
   long outage turns into an unbounded backlog of promises nobody can keep.

### Reading the log

```
PHONE-X x1 -> 202 ord-2 PENDING: inventory unavailable (circuit open, next trial call in 1.841s). 1 order(s) pending (212ms)
reconciler: inventory still unavailable (circuit open, next trial call in 1.319s). 3 order(s) stay PENDING, next try in 1s
circuit OPEN -> HALF-OPEN: 2s is up, letting one trial call through to see if inventory is back
circuit HALF-OPEN -> CLOSED: trial call succeeded, inventory is back. Calls flow normally again
order ord-2 PENDING -> CONFIRMED: reserved res-2, 5.523s after it was accepted
order ord-3 PENDING -> CONFIRMED: reserved res-3, 5.303s after it was accepted
order ord-4 PENDING -> REJECTED: out of stock (inventory answered 5.107s after it was accepted)
order ord-5 PENDING -> FAILED: inventory did not come back within 10s
```

### What the demo shows

The demo on `06-fallback` runs orders with the fallback on :8090 (reconciling every 1s,
giving up after 10s), and a copy with `-fallback=false` on :8091:

| Step | Inventory | Without the fallback | With it |
|---|---|---|---|
| 1 | healthy | | `201 CONFIRMED` |
| 2 | every call fails | `503 circuit open` | `202 PENDING` for 3 orders, one of them asking for 9 of the 5 monitors |
| 3 | still down | | the reconciler tries every second and stops at the first refusal |
| 4 | recovers | | the trial call closes the circuit; 2 orders `CONFIRMED`, the 9 monitors `REJECTED: out of stock` |
| 5 | down for longer than 10s | | `202 PENDING`, then `FAILED: inventory did not come back within 10s` |

After steps 2, 4 and 5, the demo asks `GET /orders/{id}` for each order's
status.

### Kept simple on purpose

- **Pending orders live in memory.** A restart of orders loses them, and
  every promise with them. A real store-and-forward writes them to a
  database or a queue before answering `202`.
- **New orders can overtake pending ones.** Once inventory is back, a
  brand-new order may reserve the last unit before the reconciler gets to
  an older pending order for it. Strict first-come-first-served would send
  new orders to the back of the queue while any are pending.
- **The customer has to ask.** `GET /orders/{id}` tells them where their
  order stands. A real system would notify them by email or webhook when it
  settles.

## The hedged requests pattern

Timeouts and retries deal with calls that *fail*. Some calls do not fail:
they are just slow, now and then. With the demo's inventory, 4 requests in
5 take 25 ms and 1 in 5 takes a second. A timeout would cut the slow ones
off and turn them into failures. A retry would then wait for that timeout
first. Hedging does neither. If the first copy has not answered after a
short delay, it sends a second copy and takes whichever answers first.

```
copy 1 ──────────────────────────── (slow: 1s) ──── cancelled
          100ms │ no answer yet
copy 2          └── 25ms ── answer ──> order confirmed in about 130ms
```

```sh
go run ./cmd/orders -hedge-after 100ms -hedge-max 1   # a second copy after 100ms
go run ./cmd/orders -hedge-after 0                    # no hedging: the default
```

| Flag | Default | Meaning |
|---|---|---|
| `-hedge-after` | `0` (off) | Send another copy of a call with no answer after this long |
| `-hedge-max` | `1` | Extra copies at most. A further copy goes out every `-hedge-after` while none has answered |

### The decisions that matter

1. **Hedge late, not early.** Set `-hedge-after` near the dependency's
   usual p95. Then only the slowest few percent of calls are ever
   hedged, and the extra load is a few percent too. Hedging at the median
   would double half of all calls.
2. **Same key, so a hedge is safe on a write.** Both copies carry the
   order's idempotency key. If both reach inventory, the second gets the
   first one's reservation back. `TestHedgeOfAWriteReservesOnce` checks
   the worst case: the slow copy *had* reserved the stock before it got
   stuck. Without idempotency keys, hedging a `POST` would be a bug.
3. **The loser is cancelled.** When one copy answers, the others' context
   is cancelled. Inventory sees the caller leave and stops working
   (`abandoned after 921ms, caller hung up`). The breaker counts a
   cancelled copy neither as a success nor as a failure.
4. **Each copy pays its way.** Every copy goes through the bulkhead, the
   breaker and its own timeout. A hedge cannot get round the limits the
   other patterns set.
5. **A quick failure is not hedged.** If the first copy fails before
   `-hedge-after`, that goes straight back to the retry loop. Hedging is
   for slowness only. If one copy fails while another is still running,
   orders waits for the other.
6. **Hedging sits inside the retry loop.** To the retry loop, a hedged
   attempt is one attempt. If every copy fails, the retry loop decides
   what happens next, as before.

### Reading the log

```
order  9  201   1.03s  #####################  <- hedged, copy 1 of 2 won
          orders     | hedge: PHONE-X x1 no answer after 101ms, sending copy 2
          orders     | hedge: PHONE-X x1 copy 1 of 2 answered first, 1.024s after the first was sent; cancelling the rest
          inventory  | POST /reservations -> abandoned after 921ms, caller hung up
order 13  201   0.13s  ###  <- hedged, copy 2 of 2 won
          orders     | hedge: PHONE-X x1 no answer after 101ms, sending copy 2
          orders     | hedge: PHONE-X x1 copy 2 of 2 answered first, 131ms after the first was sent; cancelling the rest
          inventory  | POST /reservations -> abandoned after 131ms, caller hung up
```

Order 13 is hedging working: the first copy was slow, the second was not,
and the order took 131 ms instead of a second. Order 9 is hedging being
unlucky: both copies were slow, so the first one won after all.

### What the demo shows

The demo on `07-hedged-requests` gives inventory a long tail (`slow_rate 0.2`,
`slow_latency 1s`, with a 2s timeout so nothing times out), then sends 20
orders one at a time through orders without hedging (:8091) and with
`-hedge-after 100ms -hedge-max 2` (:8090). Each order gets a latency bar,
and each burst a summary. A typical run:

```
without hedging  => 3 of 20 orders took over 0.5s | median 0.03s, p95 1.03s, slowest 1.03s
                    20 inventory calls for 20 orders
with hedging     => 0 of 20 orders took over 0.5s | median 0.03s, p95 0.13s, slowest 0.14s
                    23 inventory calls for 20 orders (3 of them hedged)
```

The demo allows 2 extra copies so that each run shows the effect: with
only one, an order is still slow whenever both copies are (1 time in 25),
and 20 orders is too few to average that out. Over 100 orders with one
extra copy, 19 were hedged, 17 of those hedges won, and 2 orders were slow,
against about 20 without hedging. The cost was 119 inventory calls instead
of 100.

The last step makes inventory slow for *every* request (300 ms each).
Hedging cannot help: every copy is as slow as the first, so each order
takes just as long and costs 3 calls instead of 1. Hedging trims a tail.
It does not fix a slow service.

### Kept simple on purpose

- **A fixed delay.** Production hedging usually learns the delay, for
  example by tracking the dependency's p95 over the last minute. That keeps
  hedges rare whatever the dependency's normal speed is.
- **No hedging budget.** Nothing stops hedging from adding load when
  everything is slow, as the last demo step shows. A budget, such as "at
  most 5% extra calls", would switch hedging off on its own in that case.
- **Copies go to the same place.** With several inventory instances behind
  a load balancer, the second copy usually lands on a different, and
  probably not slow, instance. That is where hedging helps most.

## The deadline propagation pattern

Each earlier pattern has its own clock: a timeout per attempt, a backoff
between attempts, a delay before a hedge. Nothing adds them up. With the
defaults, one order can take 4 attempts x 500 ms plus backoff, about 2.35
s, whatever the customer was willing to wait. And inventory knows nothing
about any of it. It starts work that cannot possibly finish in time, and
keeps going until it notices the caller hung up.

Deadline propagation fixes both, in three parts:

1. **A deadline per order.** `-deadline` sets one budget for the whole
   order: every attempt, hedge and backoff wait. It is a context deadline,
   so each attempt automatically gets the sooner of its own timeout and
   what is left of the budget.
2. **No retry without time for it.** If the deadline would pass before
   the next backoff wait ends, the retry loop stops at once with
   `ErrNoTimeLeft` instead of sleeping into the deadline.
3. **Inventory is told.** Every call carries `X-Request-Timeout-Ms`: how
   many milliseconds the caller will still wait. Inventory refuses work it
   cannot finish in time, and stops work when that time is up.

```sh
go run ./cmd/orders -deadline 2s -propagate-deadline   # the defaults
go run ./cmd/orders -deadline 0 -propagate-deadline=false   # as before this branch
```

| Flag | Default | Meaning |
|---|---|---|
| `-deadline` | `2s` | Most time one order may take, across all attempts. `0` means no limit beyond the per-attempt timeout |
| `-propagate-deadline` | `true` | Send inventory the time left on every call |

### The decisions that matter

1. **Relative, not absolute.** The header says "250" (ms left), not "until
   12:00:01.250". An absolute time only works if both machines' clocks
   agree. A relative one loses only the time the request spends on the
   wire. gRPC's `grpc-timeout` works the same way.
2. **Inventory refuses what it cannot finish.** If the time allowed is
   less than its usual time for the work, inventory answers `504` at once,
   marked `X-Deadline-Exceeded`, and does nothing. Here "usual time" is the
   configured latency. A real service would use a measured value, such as
   its median latency.
3. **Inventory stops what nobody is waiting for.** Inventory bounds its own
   work by the deadline it was given. Until now it stopped only when it
   noticed the caller hang up. That signal works here because orders talks
   to inventory directly. It does not survive a proxy that keeps the
   connection open, a queue, or inventory calling a further service. A
   deadline survives all three, and can be passed on again.
4. **Out of time is not inventory's fault.** `ErrNoTimeLeft` and
   `ErrDeadline` are not retried (the next try would have even less time)
   and do not count against the breaker (inventory is fine, the budget was
   short). They do count as "inventory could not answer", so the fallback
   from `06-fallback` takes over and the order becomes pending.
5. **One clear answer.** When the order's own deadline is what ended it,
   the error says just that, `order deadline passed: all 800ms used up`,
   not whatever the last attempt happened to be doing when time ran out.

### What the demo shows

The demo on `08-deadline-propagation` runs orders with `-deadline 800ms` on :8090, and a copy with
`-deadline 0 -propagate-deadline=false` on :8091. Both time out each
attempt at 300 ms and try up to 4 times. After each order the demo adds up
how much time inventory spent on requests that reserved nothing.

| Step | Inventory | No deadline | 800 ms deadline, propagated |
|---|---|---|---|
| 1 | 100 ms per call | `201` | `201`. Inventory's log shows `caller allowed 299ms` |
| 2 | every call hangs | `504` after 1.35 s; 4 calls, 1.2 s of wasted inventory work | `504` at 0.80 s, `all 800ms used up`. The third attempt was sent with only the 155 ms left, and inventory stopped each call itself when its time was up |
| 3 | the work takes 400 ms, an attempt allows 300 | `504` after 1.45 s; inventory works 300 ms on each of 4 calls, for nothing | `504` in 1 ms: inventory refused up front, `the work takes about 400ms, the caller allows only 299ms`. No retries, no wasted work |

```
inventory | POST /reservations refused up front: the work takes about 400ms, the caller allows only 299ms
inventory | POST /reservations -> 504 Gateway Timeout (0s, caller allowed 299ms)
orders    | PHONE-X x1 -> 504 out of time after 1ms: not enough time left before the deadline: inventory refused: ...
```

### Kept simple on purpose

- **Only one hop.** Inventory calls nothing further, so the deadline stops
  there. In a longer chain, each service would pass on what is left of its
  own deadline, minus a little for its own work.
- **The usual time is configured, not measured.** Inventory decides "too
  short" from its configured latency. A real service would track its own
  latency, and might refuse only when the budget is below, say, its p50.
- **No minimum per attempt.** Orders will send a last attempt with only a
  few milliseconds left, and inventory then refuses it. A floor such as
  "do not start an attempt with less than 50 ms left" would save that call.

## The load shedding pattern

Every pattern so far lives in orders, the caller. A well-behaved caller
holds back: timeouts, a breaker, a bulkhead. But inventory cannot count on
every caller being well-behaved, or on there being only one caller. When
work arrives faster than it can be done for a while, inventory needs its
own defence.

Without one, inventory accepts everything into its queue. The queue only
grows, so soon every request waits longer than its caller will. The caller
gives up, retries, and joins the back of the queue again. Inventory stays
fully busy, but almost nothing it finishes reaches anyone in time. This is
called **congestion collapse**. Load shedding prevents it by refusing work
it has no room for, at once and cheaply, so the work it does accept is done
in time.

```sh
go run ./cmd/inventory -shed-queue 4 -shed-queue-low 0
curl -X PUT -d '{"max_queue":4,"max_queue_low":0}' localhost:9001/admin/shedding   # or at runtime
curl -X PUT -d '{"max_queue":0}'                   localhost:9001/admin/shedding   # off
```

| Setting | Flag | Meaning |
|---|---|---|
| `max_queue` | `-shed-queue` | Requests allowed to wait for a worker. A request that would make it longer gets `503` at once. `0` turns shedding off |
| `max_queue_low` | `-shed-queue-low` | The same, for `X-Priority: low`. `0` means low priority never waits: it gets a worker only if one is free right now |

### The decisions that matter

1. **Shed on arrival, before any work.** The check comes before the
   request joins the queue. A shed request costs a counter read and a short
   response, and no worker time at all.
2. **Shed by queue length, measured where it builds.** The signal is how
   many requests are waiting for a worker, which is exactly what grows in a
   collapse. A request is never shed while a worker is free.
3. **Say it was shedding.** The `503` carries `X-Load-Shed: true` and
   `Retry-After`. Orders turns that into `ErrShed`. It is retried, because
   inventory is healthy, only full, and the jittered backoff spreads the
   retries out. It does not count against the breaker, because a breaker
   would add a 5-second blackout on top of a server that is already
   protecting itself. It does trigger the fallback.
4. **Priorities.** Requests marked `X-Priority: low` get a shorter queue,
   so background work is shed before customer work. Orders passes on its
   own caller's `X-Priority`, like the deadline, and the fallback
   reconciler always sends `low`: nobody is waiting on the line for a
   pending order.
5. **It is not the rate limiter.** The rate limiter (`05-rate-limiter`)
   counts each *client's* requests against an allowance, whatever the
   server's state. Load shedding watches the *server's own* load, whoever
   is asking. A service often needs both: one for fairness, the other for
   survival.

### What the demo shows

The demo on `09-load-shedding` gives inventory 4 workers at 100 ms per request, room for 40 a
second. Orders runs with its own bulkhead off, so nothing on the caller's
side holds the load back. [`cmd/loadgen`](cmd/loadgen/main.go) then sends
80 orders a second for 4 seconds, twice the capacity, and reports what
happened to them second by second:

```
1. WITHOUT load shedding
    second   sent  confirmed   shed 503   late 504   other  median time
    1          79         16          0         63       0  1.29s
    2          80          0          0         80       0  1.36s
    3          80          0          0         80       0  1.33s
    4          80          0          0         80       0  1.36s
    total     320         16          0        304       0  1.34s
  inventory: 16 reserved | 0 shed on arrival | 1061 abandoned in the queue or half-done

2. WITH load shedding (max_queue 4)
    1          79         45         34          0       0  0.20s
    2          80         42         38          0       0  0.20s
    3          80         39         41          0       0  0.20s
    4          80         43         37          0       0  0.20s
    total     320        170        150          0       0  0.20s
  inventory: 170 reserved | 768 shed on arrival, costing no worker time | 0 abandoned
```

Without shedding, inventory confirms 16 orders in 4 seconds, all of them in
the first second, and spends the rest of the time on work nobody is waiting
for. With shedding it confirms about the 40 a second it has room for, every
second, in a fifth of the time. The rest get a quick, honest `503`.

Step 3 sends the same load with half of it marked `X-Priority: low`:
customer orders 161 confirmed of 172, background orders 5 of 148.

### Kept simple on purpose

- **A fixed queue limit.** Adaptive shedders watch how long requests have
  been *waiting* rather than how many are waiting. CoDel, for example,
  sheds once queueing delay stays above a target such as 5 ms. That adapts
  by itself when the work gets slower or faster.
- **Retry-After is fixed at 1 second, and orders ignores it.** Its retries
  follow their own backoff. A better client would wait at least as long as
  `Retry-After` asks.
- **Shed retries still cost something.** In step 2, 320 orders made 768
  shed attempts on top of 170 successful ones. Each is cheap, but the retry
  budget in `10-retry-budget` cuts them down.

## The retry budget pattern

The retry policy from `02-retry-pattern` works call by call: "up to 4
attempts". That is fine while a few calls fail. When *every* call fails, it
means 4 times the load, on a service that is already failing, from every
caller at once. This is a **retry storm**, and it can keep a service down
after the original cause has gone. The circuit breaker helps, but only once
failures come in a row, and it is all or nothing.

A retry budget works across calls instead. One budget is shared by every
call orders makes:

- each first attempt **deposits** 0.1 of a retry (`-retry-budget-ratio`);
- time deposits 2 retries a second as well (`-retry-budget-min`), so a
  client with little traffic can still retry now and then;
- each retry **withdraws** 1, and with less than 1 left the retry is not
  made: the call fails with its last error;
- the balance is capped (`-retry-budget-max`), so a long quiet spell
  cannot save up a storm.

The result: retries add at most about 10% to the load, however bad things
get. While failures are rare, the budget always has room, and nothing
changes.

```sh
go run ./cmd/orders -retry-budget-ratio 0.1 -retry-budget-min 2 -retry-budget-max 10   # the defaults
go run ./cmd/orders -retry-budget-ratio 0                                               # no budget
curl localhost:8090/healthz                                                             # "retry_budget":"7.3 of 10"
```

### The decisions that matter

1. **Shared, not per call.** The budget is one balance for all of orders'
   calls to inventory, because the question it answers is "how much extra
   load are we adding?", not "how hard should this one call try?".
2. **Proportional, not on or off.** The breaker stops everything once
   failures come in a row. The budget never stops first attempts; it only
   stops multiplying them. With 50% of calls failing (not enough in a row to
   open a breaker), retries would otherwise add 90% to the load; with the
   budget they add 10%.
3. **Keep the real error.** A retry the budget refuses fails with the error
   it would have retried, wrapped in `ErrNoRetryBudget`. The order's status
   (`502`, `503`, `504`) and the fallback work exactly as before.
4. **Checked last.** The budget is consulted only for a retry that is worth
   making and has time to run: after `Retryable`, the attempt limit and the
   deadline. A business answer or an expired deadline never spends any of it.

### What the demo shows

The demo on `10-retry-budget` runs two copies of orders that differ only in the budget, both
retrying up to 4 attempts, and counts how many calls reach inventory for
the same orders:

| Inventory | Without a budget | With a 10% budget |
|---|---|---|
| fails 5% of calls, 40 orders/s for 3s | all 120 confirmed, 128 calls | all 120 confirmed, 127 calls |
| fails every call, 40 orders/s for 3s | 120 failed, **480 calls** (4x), median 0.18s | 120 failed, **147 calls**, median 0.00s |
| overloaded with shedding on, 80 orders/s for 4s | 168 confirmed, **1688 calls** | 164 confirmed, **572 calls** |

When failures are rare, the budget is invisible. When everything fails, it
cuts the calls by more than two thirds, and the orders fail faster too,
because they no longer wait through retries that cannot help. Under
overload, about as many orders go through either way, because inventory's
capacity is the limit, but inventory has to refuse a third as many requests.

```
orders | retry budget: no retry for PAPERCLIP x1, 0.6 of 10 left (earning 10% of calls + 2/s)
```

### Kept simple on purpose

- **One budget for everything.** Calls of different kinds, or to different
  instances, share one balance. A larger service might keep one per
  dependency, or per endpoint.
- **Every retry costs the same.** A hedge (`07-hedged-requests`) is extra
  load too, but it does not draw on the budget here. gRPC's retry policy
  and Finagle both count hedges and retries against the same budget.

## The adaptive concurrency limit pattern

The bulkhead from `04-bulk-head` has a fixed size, and its advice was "size
it to the dependency". But the dependency's capacity is not a constant.
Instances are added and removed, a slow query gets fixed, a neighbour on
the same host gets noisy. Too big a bulkhead lets a queue build in
inventory, and calls time out in it. Too small, and orders turns away work
that inventory could do. No fixed number stays right for long.

An adaptive bulkhead finds its size, and keeps finding it, with **AIMD**,
the rule TCP uses for its congestion window:

- **Additive increase.** Each fast, successful call adds `1/limit`, about
  +1 for every limit's worth of calls. This only happens while at least
  half the limit is in use, so the limit does not creep up while idle.
- **Multiplicative decrease.** Each sign of congestion multiplies the limit
  by 0.9. The signs are a timeout, a shed answer (`09-load-shedding`), or a
  call slower than the latency target.

So the limit keeps probing upwards, and backs off sharply as soon as
inventory shows strain. It settles just around what inventory can serve
without queueing, and follows it when that changes.

```sh
go run ./cmd/orders -bulkhead-adaptive -bulkhead-min 1 -bulkhead-max 40 -bulkhead-target 150ms
curl localhost:8090/healthz   # "inventory_in_flight":"3 of 9": 9 is the current limit
```

| Flag | Default | Meaning |
|---|---|---|
| `-bulkhead-adaptive` | `false` | Let the bulkhead size itself. Without it, `-bulkhead-max` is a fixed size, as before |
| `-bulkhead-min` | `1` | The smallest the limit may go |
| `-bulkhead-max` | `10` | The largest the limit may go, and where it starts |
| `-bulkhead-target` | `200ms` | A successful call slower than this counts as congestion |

### The decisions that matter

1. **Latency is the early warning.** Timeouts and shed answers come once
   things are already bad. A call that is merely slower than usual means a
   queue is starting to form, so the limit backs off before anything
   fails. Set the target a little above the dependency's normal latency.
2. **Down fast, up slowly.** Backing off by 10% per slow call, and growing
   by 1 per limit's worth of calls, means a few bad calls pull the limit
   down sharply, and it takes many good ones to bring it back. Overshooting
   costs timeouts; undershooting only costs a little throughput.
3. **Only real signals count.** A caller who leaves or runs out of time says
   nothing about inventory, so the limit does not move. A business answer
   (out of stock) is a healthy, fast response, so it can count as one.
4. **One interface, two kinds.** `InventoryClient.Bulkhead` takes a
   `ConcurrencyLimit`, which the fixed `Bulkhead` and the
   `AdaptiveBulkhead` both satisfy. A refusal is `ErrBulkheadFull` either
   way, so everything downstream (the `503`, no retry, no breaker count)
   is unchanged.

### What the demo shows

`./demo.sh` gives inventory 4 workers at 100 ms per request (40 a second),
and doubles it to 8 workers 3 seconds into each run. Orders arrive at 80 a
second for 6 seconds, through three copies of orders that differ only in
their bulkhead. The best anyone could do is about 3 x 40 + 3 x 80 = 360:

| Bulkhead | Confirmed | Refused at once | Timed out | What went wrong |
|---|---|---|---|---|
| fixed 40 | 266 | 0 | 214 | Too big: a queue of 36 in inventory, and nearly everything timed out until inventory doubled |
| fixed 4 | 240 | 240 | 0 | Right at first, then too small: still 40 a second after inventory could do 80 |
| adaptive, 1 to 40 | **338** | 139 | 3 | Nothing much: it found 5, then 10 |

The demo samples the adaptive limit every half second:

```
   0.5s   9  #########
   1.0s   6  ######
   1.5s   5  #####
   3.0s   6  ######   <- 4 workers
   3.5s   9  #########   <- now 8 workers
   4.0s  10  ##########
   6.0s   9  #########
```

and its log says why it moves:

```
adaptive limit 40 -> 36: a call took 154ms, over the 150ms target
adaptive limit 7 -> 8: calls are fast (101ms) and the limit is in use
```

### Kept simple on purpose

- **AIMD, the simplest adaptive rule.** Netflix's `concurrency-limits`
  library offers gentler ones, such as Vegas and Gradient, which compare
  current latency with the lowest seen recently instead of a fixed target.
  Then no target needs to be configured at all.
- **The target is configured.** It has to be set from inventory's normal
  latency. If inventory gets permanently slower, the limit will sit at its
  minimum until someone raises the target.
- **One limit per orders process.** As with the fixed bulkhead, several
  instances of orders each find their own limit. Together they still add
  up to about the right total, because each one sees the same congestion.

## What is done, and what is left

1. ~~No timeout.~~ Done in `01-timeout-pattern`.
2. ~~One attempt.~~ Done in `02-retry-pattern`.
3. ~~No memory of failure.~~ Done in `03-circuit-breaker`.
4. ~~No limit on concurrency.~~ Done in `04-bulk-head`.
5. ~~No fallback.~~ Done in `06-fallback`.
6. ~~No limit on callers.~~ Done in `05-rate-limiter`.
7. ~~No answer to slow outliers.~~ Done in `07-hedged-requests`.
8. ~~No overall time limit.~~ Done in `08-deadline-propagation`.
9. ~~No defence inside inventory.~~ Done in `09-load-shedding`.
10. ~~Retries that multiply the load.~~ Done in `10-retry-budget`.
11. ~~A bulkhead size that is only right some of the time.~~ Done in this branch.

These choices from the baseline still hold:

- **Business errors are separate from failures.** `404` and `409` become
  `ErrUnknownSKU` and `ErrOutOfStock`. Anything else becomes an
  `*UpstreamError`, a transport error or `ErrTimeout`. Only that second
  group is retried, and only it counts against the circuit breaker.
- **Cancellation propagates.** Orders passes `r.Context()` downstream. When a
  caller hangs up or a timeout fires, the inventory handler stops as well.
  The fault injector reads the request body before it sleeps, because Go's
  server only notices a disconnect after the body has been read to EOF.
