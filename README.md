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

## Layout

| Path | What it is |
|---|---|
| [internal/inventory/store.go](internal/inventory/store.go) | In-memory stock and reservations |
| [internal/inventory/faults.go](internal/inventory/faults.go) | Fault injector: latency, jitter, failure rate, changeable while running |
| [internal/inventory/server.go](internal/inventory/server.go) | Inventory HTTP API, admin endpoint, one access-log line per request |
| [internal/orders/client.go](internal/orders/client.go) | `InventoryClient`, where every resilience pattern will be added |
| [internal/orders/server.go](internal/orders/server.go) | Orders HTTP API that maps inventory answers to HTTP statuses |
| [cmd/inventory](cmd/inventory/main.go), [cmd/orders](cmd/orders/main.go) | Binaries |
| [demo.sh](demo.sh) | Starts both services, places orders, then breaks inventory |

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
| `POST /orders` `{"sku","qty"}` | `201` order, `400` bad input, `404` unknown SKU, `409` out of stock, `502` inventory failed |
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

## What the baseline gets wrong

The baseline is naive on purpose. Each item below is a gap a later pattern
closes:

1. **No timeout.** `orders` uses `&http.Client{}`. If inventory takes 30s,
   the order takes 30s, or waits until the caller gives up.
2. **One attempt.** A single transient 503 fails the order, even when a
   second try would have worked.
3. **No memory of failure.** When inventory is down, every order still makes
   a call and waits for it to fail.
4. **No limit on concurrency.** A slow inventory leaves goroutines and
   connections piling up in orders.
5. **No fallback.** The only answer when inventory fails is `502`.

What it does get right, because the later patterns depend on it:

- **Business errors are separate from failures.** `404` and `409` become
  `ErrUnknownSKU` and `ErrOutOfStock`. Anything else becomes an
  `*UpstreamError` or a transport error. Only the second group should ever
  be retried or counted against a circuit breaker.
- **Cancellation propagates.** Orders passes `r.Context()` downstream. When a
  caller hangs up, the inventory handler stops as well, which shows up in the
  access log as `POST /reservations -> ---`.
  The fault injector reads the request body before it sleeps, because Go's
  server only notices a disconnect after the body has been read to EOF.
