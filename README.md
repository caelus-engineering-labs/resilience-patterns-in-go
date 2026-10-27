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
| `03-circuit-breaker` | Stop calling inventory for a while once it keeps failing (**this branch**) |

## Layout

| Path | What it is |
|---|---|
| [internal/inventory/store.go](internal/inventory/store.go) | In-memory stock and reservations |
| [internal/inventory/faults.go](internal/inventory/faults.go) | Fault injector: latency, jitter, failure rate, changeable while running |
| [internal/inventory/server.go](internal/inventory/server.go) | Inventory HTTP API, admin endpoint, one access-log line per request |
| [internal/orders/client.go](internal/orders/client.go) | `InventoryClient`, where every resilience pattern is added. The timeout is in `reserveOnce`; `Reserve` wraps it in the breaker, then the retry loop |
| [internal/orders/retry.go](internal/orders/retry.go) | `RetryPolicy` and `Retryable`: the retry pattern itself |
| [internal/orders/breaker.go](internal/orders/breaker.go) | `Breaker`: the circuit breaker, about 150 lines with comments |
| [internal/orders/server.go](internal/orders/server.go) | Orders HTTP API that maps inventory answers to HTTP statuses |
| [cmd/inventory](cmd/inventory/main.go), [cmd/orders](cmd/orders/main.go) | Binaries |
| [demo.sh](demo.sh) | Starts inventory and two copies of orders (with and without a breaker), takes inventory down and brings it back, prints one line per order plus what each service logged |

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

Stock starts at `LAPTOP-14: 50`, `PHONE-X: 100`, `MONITOR-27: 5`, and resets
when inventory restarts.

## API

**orders**

| Request | Responses |
|---|---|
| `POST /orders` `{"sku","qty"}` | `201` order, `400` bad input, `404` unknown SKU, `409` out of stock, `502` inventory failed, `503` circuit open (inventory not called), `504` inventory too slow |
| `GET /healthz` | `200` `{"status":"ok","inventory_circuit":"closed"}` (or `open`, `half-open`, `disabled`) |

**inventory**

| Request | Responses |
|---|---|
| `POST /reservations` `{"sku","qty"}`, optional `Idempotency-Key` header | `201` reservation, `400`, `404`, `409`, `422` key reused for a different request, `503` injected failure |
| `GET /stock/{sku}` | `200` `{"sku","available"}`, `404` |
| `GET /admin/faults` | current fault config |
| `PUT /admin/faults` | replace it |
| `GET /healthz` | `200` |

Faults apply only to `/reservations` and `/stock`, so health and admin
routes keep working however broken the service is.

## Breaking inventory

Startup flags set the initial faults: `-latency 20ms -jitter 10ms -fail-rate 0 -fail-after-rate 0`.
Change them while it runs:

```sh
curl -X PUT -d '{"fail_rate":0.5}'                 localhost:9001/admin/faults  # half of all calls get a 503
curl -X PUT -d '{"fail_after_rate":0.5}'           localhost:9001/admin/faults  # half do the work, then get a 503
curl -X PUT -d '{"latency":"2s","jitter":"1s"}'    localhost:9001/admin/faults  # slow
curl -X PUT -d '{}'                                localhost:9001/admin/faults  # healthy again
```

`fail_rate` fails before any work is done. `fail_after_rate` reserves the
stock and then answers 503, which is what a lost response or a dropped
connection looks like to the caller. The caller cannot tell the two apart.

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

`./demo.sh` runs orders with `-breaker-failures 5 -breaker-open-for 3s` on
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

In the demo, each order line also shows the circuit state *after* that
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

## What is still missing

1. ~~No timeout.~~ Done in `01-timeout-pattern`.
2. ~~One attempt.~~ Done in `02-retry-pattern`.
3. ~~No memory of failure.~~ Done in this branch.
4. **No limit on concurrency.** Timeouts cap how long each call can take,
   but not how many slow calls pile up in orders at once.
5. **No fallback.** The only answer when inventory fails is `502` or `504`.

These choices from the baseline still hold:

- **Business errors are separate from failures.** `404` and `409` become
  `ErrUnknownSKU` and `ErrOutOfStock`. Anything else becomes an
  `*UpstreamError`, a transport error or `ErrTimeout`. Only that second
  group is retried, and only it counts against the circuit breaker.
- **Cancellation propagates.** Orders passes `r.Context()` downstream. When a
  caller hangs up or a timeout fires, the inventory handler stops as well.
  The fault injector reads the request body before it sleeps, because Go's
  server only notices a disconnect after the body has been read to EOF.
