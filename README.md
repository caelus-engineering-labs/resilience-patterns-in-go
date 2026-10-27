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
| `01-timeout-pattern` | A deadline on every call to inventory (**this branch**) |
| `02-retry-pattern` | Retries with exponential backoff and jitter, made safe by idempotency keys |

## Layout

| Path | What it is |
|---|---|
| [internal/inventory/store.go](internal/inventory/store.go) | In-memory stock and reservations |
| [internal/inventory/faults.go](internal/inventory/faults.go) | Fault injector: latency, jitter, failure rate, changeable while running |
| [internal/inventory/server.go](internal/inventory/server.go) | Inventory HTTP API, admin endpoint, one access-log line per request |
| [internal/orders/client.go](internal/orders/client.go) | `InventoryClient`, where every resilience pattern is added. The timeout is in `reserveOnce` |
| [internal/orders/server.go](internal/orders/server.go) | Orders HTTP API that maps inventory answers to HTTP statuses |
| [cmd/inventory](cmd/inventory/main.go), [cmd/orders](cmd/orders/main.go) | Binaries |
| [demo.sh](demo.sh) | Starts inventory and orders with and without a timeout, makes inventory slow in a few ways, prints one line per order plus what each service logged |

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
| `POST /orders` `{"sku","qty"}` | `201` order, `400` bad input, `404` unknown SKU, `409` out of stock, `502` inventory failed, `504` inventory too slow |
| `GET /healthz` | `200` |

**inventory**

| Request | Responses |
|---|---|
| `POST /reservations` `{"sku","qty"}` | `201` reservation, `400`, `404`, `409`, `503` injected failure |
| `GET /stock/{sku}` | `200` `{"sku","available"}`, `404` |
| `GET /admin/faults` | current fault config |
| `PUT /admin/faults` | replace it |
| `GET /healthz` | `200` |

Faults apply only to `/reservations` and `/stock`, so health and admin
routes keep working however broken the service is.

## Breaking inventory

Startup flags set the initial faults: `-latency 20ms -jitter 10ms -fail-rate 0`.
Change them while it runs:

```sh
curl -X PUT -d '{"fail_rate":0.5}'                 localhost:9001/admin/faults  # half of all calls get a 503
curl -X PUT -d '{"latency":"2s","jitter":"1s"}'    localhost:9001/admin/faults  # slow
curl -X PUT -d '{}'                                localhost:9001/admin/faults  # healthy again
```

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

### What the demo shows

`./demo.sh` runs a second copy of orders with `-timeout 0` on :8091 for
comparison. Each order prints one line (which orders, what was ordered, the
status, how long it took) followed by what each service logged for it:

```
== 2. Inventory hangs: every call takes 30s ==

  orders, no timeout      LAPTOP-14 x1  ->  ---   3.00s  still waiting, curl gave up
      orders (no timeout) | LAPTOP-14 x1 -> caller hung up after 3.003s, nobody to answer
      inventory           | POST /reservations -> abandoned after 3s, caller hung up
  orders, 500ms timeout   LAPTOP-14 x1  ->  504   0.51s  inventory timed out: no answer within 500ms
      inventory           | POST /reservations -> abandoned after 501ms, caller hung up
      orders              | LAPTOP-14 x1 -> 504 gave up after 502ms: inventory timed out: no answer within 500ms
  stock of LAPTOP-14: 49 before, 49 after. The abandoned calls reserved nothing.
```

The four scenarios:

| Scenario | Inventory | Result |
|---|---|---|
| 1. Healthy | 20-30 ms | `201`, the timeout changes nothing |
| 2. Hangs | 30 s | without a timeout: still waiting when curl quits at 3 s. With one: `504` at 500 ms, and inventory stops too |
| 3. Sometimes slow | 50 ms + up to 700 ms | most orders `201`, the slow ones `504`, and no answer takes much more than 500 ms |
| 4. Fails fast | `503` at once | `502` at once: a timeout does nothing for errors |

### A timeout is an unknown outcome

When orders stops waiting, it does not know whether inventory reserved the
stock. In this lab the injected latency comes *before* the work, so a
timed-out call never reserves anything. In a real system the work might
finish a moment after the caller gave up. That matters as soon as you
retry after a timeout, which is the next branch.

### Not covered here

The server-side timeouts on `http.Server` (`ReadHeaderTimeout`,
`ReadTimeout`, `WriteTimeout`, `IdleTimeout`) protect a service from slow
*clients*. They are worth setting in production, but this lab is about
calling a slow dependency, so they are left out.

## What is still missing

1. ~~No timeout.~~ Done in this branch.
2. **One attempt.** A single transient 503 or timeout fails the order, even
   when a second try would have worked.
3. **No memory of failure.** When inventory is down or stuck, every order
   still makes a call and waits for it to fail or time out.
4. **No limit on concurrency.** Timeouts cap how long each call can take,
   but not how many slow calls pile up in orders at once.
5. **No fallback.** The only answer when inventory fails is `502` or `504`.

These choices from the baseline still hold:

- **Business errors are separate from failures.** `404` and `409` become
  `ErrUnknownSKU` and `ErrOutOfStock`. Anything else becomes an
  `*UpstreamError`, a transport error or `ErrTimeout`. Only that second
  group should ever be retried or counted against a circuit breaker.
- **Cancellation propagates.** Orders passes `r.Context()` downstream. When a
  caller hangs up or a timeout fires, the inventory handler stops as well.
  The fault injector reads the request body before it sleeps, because Go's
  server only notices a disconnect after the body has been read to EOF.
