# Architecture

This document describes the design of the load balancer. It is the source of truth for design
decisions: update it when the design changes.

## 1. Scope (v1)

An HTTP (L7) reverse proxy that:

- listens on one port and forwards to a fixed list of backends read from a JSON config file;
- balances with round-robin;
- runs active health checks, skipping unhealthy backends and returning them to rotation once healthy;
- shuts down gracefully, letting in-flight requests finish;
- sets `X-Forwarded-For` and `X-Forwarded-Host`.

**Not in v1:** TLS, TCP (L4) routing, sticky sessions, config reload, metrics, retrying a failed
request on another backend, and connection upgrades (WebSocket, h2c). The designs for retries and
upgrades are kept in §10, so a later version can pick them up.

Constraints: standard library only, a pluggable balancing strategy (least-connections and weighted
come next, TCP later), and everything testable with `net/http/httptest`.

## 2. Package layout

Module path: `github.com/mikefodor/LoadBalancer`.

| Path | Responsibility |
|---|---|
| `cmd/lb/main.go` | `main` calls `run(ctx, args, onListening func(net.Addr)) error`, which loads config, wires components, runs the startup probe round, opens the listener, reports its address through `onListening` (nil in production; tests use it to learn the port) and owns shutdown ordering. The only flag is `-config <path>`, which is required; extra arguments are an error, and `-h` prints usage and exits 0. The logger is a `log/slog` text handler to stderr at info level, passed explicitly to every component (no `slog.SetDefault`). `main` prints a returned error as `lb: <err>` and exits 1. |
| `internal/config` | Load and validate the JSON config; `Duration` type. |
| `internal/backend` | `Backend` (URL plus health flag) and `Pool`. |
| `internal/balancer` | `Balancer` interface and `RoundRobin`. |
| `internal/health` | Active health `Checker`: startup round, then periodic probes. |
| `internal/proxy` | The `http.Handler`: pick, forward, map errors. |
| `internal/server` | HTTP serving: `Run(ctx, ln, h, opts)` serves `h` on `ln` until ctx is canceled, then drains. |
| `internal/testutil` | Test helpers, such as `WaitFor`. |
| `cmd/demo-backend` | Dev-only tool, not part of the load balancer: an HTTP server whose every path answers 200 with its `-name`, logging each request. Used by `scripts/smoke.sh` (§9). |

The packages live in `internal/` because no other Go project needs to import our code as a library.
That is a Go visibility rule only. It does not change who can send traffic to the load balancer: any
client (curl, a load generator, another service) sends plain HTTP to the `listen` address.

`server.Run` takes a `net.Listener` (an already-open listening socket) instead of an address string.
In production, `run` creates it with `net.Listen("tcp", cfg.Listen)`. Tests open one on
`127.0.0.1:0`, so the OS picks a free port and parallel tests never collide.

`server` knows nothing about health checking. `run` in `cmd/lb` owns the ordering between the two
(see §8), so a future TCP front end can reuse the same ordering without depending on `server`.

```mermaid
flowchart LR
    main[cmd/lb run] --> config
    main --> server
    main --> health
    main --> proxy
    proxy --> backend
    proxy --> balancer
    balancer --> backend
    health --> backend
```

## 3. Key types and interfaces

```go
// package backend
type Backend struct {
    URL     *url.URL
    healthy atomic.Bool // written by Checker.Init before serving starts, then only by this backend's health goroutine
    // weighted adds: Weight int
}

func (b *Backend) Healthy() bool
func (b *Backend) SetHealthy(v bool)

// Pool is immutable after construction (no config reload in v1).
type Pool struct{ all []*Backend }

// Healthy returns a fresh slice of the healthy backends.
func (p *Pool) Healthy() []*Backend
func (p *Pool) All() []*Backend

// package balancer
type Balancer interface {
    // Pick returns one element of candidates, and a done func the caller must call
    // exactly once when the work sent to that backend has finished (success, error
    // or panic). candidates is never empty. Implementations must be safe for
    // concurrent use.
    Pick(candidates []*backend.Backend) (b *backend.Backend, done func())
}

// RoundRobin: candidates[(n.Add(1)-1) % len(candidates)]; done is a no-op.
type RoundRobin struct{ n atomic.Uint64 }
```

### Why `Pick` returns `done`

Least-connections has to choose a backend and count the new request against it in one step.
Otherwise a burst of concurrent requests all see the same lowest count and pile onto one backend.
Returning `done` lets the strategy choose and increment under its own lock, and decrement when
the caller is finished. The connection count then lives in the strategy, not on `Backend`, so a
future TCP proxy gets the same accounting without duplicating it. Strategies that don't track work,
like round-robin, return a no-op.

### Trade-off: who filters out unhealthy backends?

| Option | Pros | Cons |
|---|---|---|
| **A. Pool filters; the strategy picks from what it's given** (chosen) | Health logic lives in one place. Strategies are easy to table-test. A later retry feature can exclude already-tried backends in the same place (§10). | Round-robin over a filtered list shifts slightly when the healthy set changes. |
| B. Each strategy owns the list and checks health itself | Each strategy can keep stable internal indexes. | Every strategy duplicates the health logic. |

`Pick` deliberately takes no `*http.Request`, so the same strategies can serve TCP routing later.
A request-aware strategy (hashing, sticky sessions) would be a separate, optional interface.

### Trade-off: how the pool reads health

`Pool.Healthy` filters on every request (n atomic loads plus one small allocation), instead of
reading a snapshot `atomic.Pointer[[]*Backend]` that the checker rebuilds on each transition. With a
handful of backends the cost is negligible, and the snapshot and the flags can never disagree.
Revisit if profiling says otherwise.

## 4. Configuration

JSON, decoded with `encoding/json` and `DisallowUnknownFields`, so a misspelled key fails at startup
instead of being silently ignored. `encoding/json` alone still lets some mistakes through, so a
strict pass over the JSON runs first and also rejects:

- a key that matches a field only when case is ignored (`"LISTEN"`); `encoding/json` would accept it;
- the same key twice in one object; `encoding/json` would keep the last one;
- `null` for any field. Leave a key out to get its default.

```json
{
  "listen": ":8080",
  "backends": [
    {"url": "http://10.0.0.1:9000"},
    {"url": "http://10.0.0.2:9000"}
  ],
  "health_check": {
    "path": "/healthz",
    "interval": "5s",
    "timeout": "1s",
    "rise": 2,
    "fall": 3
  },
  "timeouts": {
    "dial": "500ms",
    "response_header": "30s",
    "read_header": "10s",
    "idle": "60s",
    "backend_idle": "4s"
  },
  "shutdown_timeout": "30s"
}
```

- `encoding/json` cannot decode `"5s"` into a `time.Duration`, so `config.Duration` wraps it with an
  `UnmarshalJSON` that calls `time.ParseDuration`.
- Each backend is an object rather than a bare string, so `weight` can be added later without a
  format change.
- **Required:** `listen`, at least one backend, and `health_check.path`. `listen` must be `host:port`
  or `:port` with a numeric port from 0 to 65535 (0 lets the OS pick a free port, which tests use).
  The path has no default:
  guessing `/` is how a backend that answers `/` with a redirect or a 401 never becomes healthy.
  It must start with `/` and may not contain `?` or `#`: `JoinPath` would escape them (`?` becomes
  `%3F`), so `/healthz?full=1` would silently probe the wrong URL.
- `timeouts.backend_idle` must stay below the shortest keep-alive timeout of any backend (§5
  Transport).
- **Backend URLs** must have scheme `http` and a host, a port from 1 to 65535 if one is given, no
  user name or password, no path (other than empty or `/`), no query and no fragment, and no
  duplicates. Rejecting paths keeps request and probe URL building unambiguous. Credentials are
  rejected because the proxy would not send them. The error never repeats a URL that contains them.
- **Duplicates** are compared on a normalized `http://host:port`: an empty path equals `/`, a
  missing port means 80, the port is compared as a number (`080` is `80`), an IP address is
  compared in its canonical form (`[0:0::1]` is `[::1]`, and `[::ffff:10.0.0.1]` is `10.0.0.1`),
  and a host name is case-insensitive. So `http://h` and `http://H:80/` are one endpoint, and listing both is an error rather than giving it a double share of traffic. Names
  that resolve to the same address are not detected (that would need DNS at startup). Any future
  way of adding backends (an admin API, config reload) must reject duplicates with the same key.
- **Other rules:** durations > 0, `rise` ≥ 1, `fall` ≥ 1, `health_check.timeout` <
  `health_check.interval`.
- Every other field has a default: the values shown above. A default fills in only a key that is
  absent; a key that is present is taken as written and validated, so `"rise": 0` or
  `"timeout": "0s"` is an error, never silently replaced by the default. The rules above run after
  defaults are applied, so `"interval": "500ms"` alone fails against the default 1s `timeout`.
- **Errors name the field** with its JSON path (`backends[1].url`, `health_check.path`), and every
  validation problem is reported at once. `encoding/json` reports an unknown key without its
  parent path and an `UnmarshalJSON` error without any field, so the strict pass, which walks the
  JSON along the shape of `Config`, reports the path for those too. Syntax errors give a line and
  column.

## 5. Request flow

Each request is forwarded to exactly one backend. v1 does not retry a failed request on another
backend.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as http.Server
    participant H as proxy.Handler
    participant P as Pool
    participant B as Balancer
    participant RP as ReverseProxy (per backend)
    participant BE as Backend server

    C->>S: HTTP request on listen port
    S->>H: ServeHTTP(w, r)
    Note over H: drop any Upgrade header (no upgrades in v1)
    H->>P: Healthy()
    alt no healthy backends
        H-->>C: 503
    else
        H->>B: Pick(candidates)
        B-->>H: backend b, done
        H->>RP: ServeHTTP(w, r)
        RP->>BE: forwarded request (Rewrite sets URL, Host, XFF, XFH)
        alt response received
            BE-->>RP: response
            RP-->>C: streamed response
        else round trip fails
            RP-->>C: ErrorHandler writes 502 / 504 (nothing if the client is gone)
        end
        Note over H: done() runs exactly once, via defer, on every path
    end
```

`proxy.Handler` calls `defer done()` before handing the request to ReverseProxy, so `done` runs
even when ReverseProxy panics with `http.ErrAbortHandler` on a response cut off mid-stream.

### Forwarding

`proxy.Handler` holds one `*httputil.ReverseProxy` per backend, built at startup, all sharing one
`http.Transport`. Each uses `Rewrite`, not the older `Director`:

```go
Rewrite: func(pr *httputil.ProxyRequest) {
    pr.SetURL(b.URL) // also sets the outbound Host to the backend's host
    // Rewrite strips incoming X-Forwarded-* from the outbound request before this runs.
    // Copy the client's chain back so SetXForwarded appends to it instead of replacing it.
    pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
    pr.SetXForwarded() // appends client IP; X-Forwarded-Host = In.Host; X-Forwarded-Proto
}
```

- `Rewrite` was chosen because it strips hop-by-hop headers before user code runs, so a client can't
  use `Connection: X-Forwarded-For` to delete headers we set.
- **Append** means backends must not trust the leftmost `X-Forwarded-For` entry; only the rightmost
  one (added by us) is reliable.
- **Host header:** backends receive their own host (`SetURL`'s behavior, and nginx's default). The
  client's original host arrives in `X-Forwarded-Host`.

### Connection upgrades are ignored in v1

ReverseProxy proxies protocol upgrades (WebSocket, h2c) by default: it hijacks the client
connection and pipes bytes both ways. v1 turns that off. Before forwarding, `proxy.Handler` makes a
shallow copy of the request with cloned headers and deletes `Upgrade` from the copy. ReverseProxy
decides whether a request is an upgrade from that header, so it then forwards a plain request.

- This is allowed by HTTP: a server may ignore `Upgrade` and answer normally (RFC 9110 §7.8).
  Plain clients are unaffected; for example, curl's `--http2` upgrade attempt on an `http://` URL
  falls back to HTTP/1.1. A WebSocket client gets the backend's ordinary response to a plain
  request (typically 400 or 426), and its handshake fails.
- Ignoring the header was chosen over rejecting upgrade requests with an error. Rejecting would
  break clients like curl that offer an upgrade but don't need it.
- If a backend answers `101 Switching Protocols` anyway, ReverseProxy sees that no upgrade was
  requested and calls `ErrorHandler`, so the client gets a 502.
- The payoff: ReverseProxy never hijacks a connection in v1. `ErrorHandler` therefore only runs
  before anything has been written to the client, so it can write the error response directly
  without a response-writer wrapper, and graceful shutdown drains every connection (§8).

### Transport

The transport is built from scratch, not cloned from `http.DefaultTransport`, so every setting is
deliberate:

| Field | Value | Why |
|---|---|---|
| `Proxy` | `nil` | Ignore `HTTP_PROXY` from the environment, so traffic goes straight to the backends. With a proxy, dial errors would also report as `Op == "proxyconnect"`, which breaks error classification (and a later retry feature). |
| `DialContext` | `net.Dialer{Timeout: timeouts.dial, KeepAlive: 30s}`, overridable through `proxy.Options.DialContext` | Bounded connect time; dead peers are detected. The override exists so tests can inject a dialer that returns synthetic dial errors (§9). |
| `MaxIdleConnsPerHost` | 64 | The default of 2 closes most connections after one use under concurrency. |
| `MaxIdleConns` | 0 (no total cap) | The per-backend cap is the limit that matters. |
| `IdleConnTimeout` | `timeouts.backend_idle`, default 4s | Expire idle connections. Must stay below the **shortest** keep-alive timeout of any backend (Node.js and Apache default to 5s, nginx to 75s), with some margin, so we always close an idle connection before the backend does. If the backend closes first, a request can be written onto a connection it is closing at that moment, and a non-replayable request (e.g. POST) fails with a spurious 502. Raise it only when every backend is known to keep idle connections longer; a lower value only costs an extra dial after a quiet period. |
| `ResponseHeaderTimeout` | `timeouts.response_header` | Bound the wait for a backend that accepted but doesn't answer. |
| `ExpectContinueTimeout` | 1s | Don't stall on backends that ignore `Expect: 100-continue`. |
| `DisableCompression` | `true` | Otherwise the transport adds `Accept-Encoding: gzip` and decompresses responses for nothing. |
| `ForceAttemptHTTP2` | `false` | HTTP/1.1 to backends (no TLS in v1). |

The health checker uses its own transport with the same `Proxy: nil` rule (§6).

### Error mapping

ReverseProxy calls `ErrorHandler` when the round trip to the backend fails. In v1 that is always
before anything has been written to the client: errors after the response has started abort the
connection instead (§7), and there are no upgrades. `ErrorHandler` checks, in this order:

1. The client went away (`r.Context().Err() != nil`): write nothing, log at debug.
2. Dial failure (`errors.As` to `*net.OpError` with `Op == "dial"`), refused or timed out: **502**.
   The backend is unreachable, which is a bad gateway, not a slow one.
3. Timeout after the connection was made (`net.Error` with `Timeout()`, which includes
   `ResponseHeaderTimeout`, or `context.DeadlineExceeded`): **504**.
4. Anything else: **502**.

No healthy backend at all: **503**, written by `proxy.Handler` before any backend is picked.

A 1xx response (e.g. 103 Early Hints) that ReverseProxy forwarded before the failure does not
count as a started response, so `ErrorHandler` can still write the 502 or 504.

## 6. Backend state and health checks under concurrency

```mermaid
stateDiagram-v2
    [*] --> StartupProbe
    StartupProbe --> Healthy: first probe passes
    StartupProbe --> Unhealthy: first probe fails
    Unhealthy --> Healthy: rise consecutive passes
    Healthy --> Unhealthy: fall consecutive failures
```

### Startup round

Before the listener opens, `run` calls `Checker.Init(ctx)`. It probes every backend once, in
parallel, and returns when all probes have finished. Each probe is bounded by
`health_check.timeout`, so this takes at most one probe timeout. A backend that passes starts
**healthy**, skipping `rise` for this first round only. A backend that fails starts **unhealthy**
and must then pass `rise` consecutive probes.

- This keeps the guarantee that no traffic goes to a backend that hasn't passed a probe, without
  making every restart serve `(rise − 1) × interval` of 503s.
- The listener opening means only "startup round finished", not "able to serve": it opens even when
  no backend passed. A real readiness endpoint is out of scope for v1.
- If no backend passes, the listener still opens and requests get 503 until one does (no fail-open;
  see §7). This is logged at warn level.

### Periodic probes

- `Checker.Run(ctx)` starts one goroutine per backend. Each waits one `interval`, then probes on a
  ticker, continuing from the state `Init` set.
- A probe is `GET` to the backend URL joined with `path` (`url.URL.JoinPath`, not string
  concatenation), with a per-probe context timeout. A 2xx status is a pass. Anything else is a
  failure, including errors, timeouts and 3xx.
- Logging: each state transition is logged at warn, with the status code or error that caused it.
  Repeated failures of a backend that is already unhealthy are logged at debug, so a down backend
  doesn't produce a warn line every interval.
- The probe client does **not** follow redirects (`CheckRedirect` returns
  `http.ErrUseLastResponse`). A redirect may point at a different host and says nothing about this
  backend's health. The body is drained (bounded) and closed.
- Probes use their **own** `http.Client` and transport (`Proxy: nil`), separate from the proxy
  transport, so a probe never queues behind user traffic for a connection.
- The probe transport sets **`DisableKeepAlives: true`**, so every probe opens a new connection. A
  probe that reused a connection could pass while the backend can no longer accept new ones (accept
  loop dead, backlog full), and new connections are what proxying needs. The cost is one dial per
  interval per backend.
- The probe is a function field on `Checker` (`probe func(ctx, *Backend) error`), defaulting to the
  HTTP probe. Tests replace it to drive the rise/fall state machine (§9).
- The per-probe timeout is applied by the `Checker` around every `probe` call, not inside the HTTP
  probe, so fake probes in tests are bounded the same way. The probe client has no
  `Client.Timeout`; the context carries the deadline. The body drain is bounded at 64 KiB.
- Because a probe returns only an `error`, the recovery warn line reports the number of consecutive
  passes that caused it; the line for going down carries the error (for a non-2xx answer,
  `unexpected status N`). A probe cut short by `Run`'s ctx being canceled is neither counted nor
  logged.

### Concurrency

- The pass and fail counters live only inside that backend's goroutine and are never shared.
- **The only shared mutable state is `Backend.healthy`**, an `atomic.Bool` with exactly one writer
  (`Init` before serving starts, then that backend's goroutine) and many readers (request
  goroutines). Transitions are logged with `log/slog`.
- `RoundRobin` is lock-free: one `atomic.Uint64` add per pick.
- Races are accepted. A request can pick a backend in the instant before it turns unhealthy; that
  request gets a 502 or 504. The design does not attempt strict linearizability between health state
  and routing.
- `Checker.Run(ctx)` blocks until ctx is canceled and all probe goroutines have exited
  (`sync.WaitGroup`), so tests can prove there are no leaked goroutines.

## 7. Failure modes

| Condition | Behavior | Client sees |
|---|---|---|
| No healthy backends (at startup, or all down) | No forwarding attempt. No fail-open: we never route to backends we believe are down. | 503 |
| Backend refuses the connection | No retry in v1 | 502 |
| Backend stops answering (dial times out) | No retry in v1. Until health checks mark it down (up to `fall × interval`, 15s by default), every request routed to it waits one `dial` timeout (500ms by default) and fails. With N backends, that is about 1 in N requests during that window. | 502 after 500ms |
| Backend accepts but sends no headers within `response_header` | No retry | 504 |
| Backend returns a 5xx | Passed through unchanged; only the health check judges health. A backend that fails every real request while its health endpoint stays green stays in rotation (see §10). | The backend's 5xx |
| Backend dies mid-response | ReverseProxy aborts with `http.ErrAbortHandler`, and `http.Server` drops the connection | Truncated response or reset connection |
| Client disconnects | Request context canceled, which cancels the outbound request | Nothing |
| Client asks to upgrade (WebSocket, h2c) | `Upgrade` header dropped; the backend sees a plain request (§5) | The backend's normal response; a WebSocket handshake fails |
| Backend answers 101 without being asked to upgrade | ReverseProxy rejects the switch and calls `ErrorHandler` | 502 |
| Health endpoint redirects (3xx) or requires auth (401) | Counted as a failure; the status is logged | 503 if it applies to every backend |
| Health endpoint flaps | The `rise` and `fall` thresholds damp it | Stable routing |
| Health probe hangs | Per-probe timeout counts as a failure | Nothing |
| Invalid config | Exit non-zero before listening, with an error naming the field | Nothing |
| Listen port in use | Exit non-zero | Nothing |
| Shutdown exceeds `shutdown_timeout` | `srv.Close()` forcibly closes the remaining connections; exit non-zero | Reset connection |
| Request headers finish during the drain, on a connection accepted before the signal | Served through the proxy (§8) | The response, with `Connection: close`; then the connection closes |
| Connection silent (no byte sent) at drain start, e.g. a browser preconnect | Closed at drain start; never holds the drain (§8) | Closed connection, no response |
| Client's first bytes arrive just as the drain starts, before `net/http`'s blocked read has returned them | Counted as silent and closed; the request is not processed. The window is that read's wake-up latency. | Reset connection, no response |
| Request sent on an idle keep-alive connection at drain start, including the race where the connection goes Idle -> Active just as lb closes it | Closed: a connection stays `StateIdle` until the next request's headers are complete, so lb can't tell. Known limitation; fixing it means replacing `net/http`'s connection handling. | Closed connection, no response. Clients that retry idempotent methods (GET, HEAD, OPTIONS, TRACE) or requests with an `Idempotency-Key` on a reused connection recover, as Go's `http.Transport` does; a plain POST is not retried. |
| Connections in the kernel backlog that lb had not accepted when the drain starts | Reset when the listener closes (unchanged) | Reset connection |

### Known gaps: resource limits

v1 deliberately leaves these unbounded. Bounding them without cutting off streaming needs
idle-progress deadlines (pushing `http.ResponseController` read and write deadlines forward as
bytes flow), which is real work and is deferred.

- **Request bodies from clients:** only `ReadHeaderTimeout` applies. A client that sends its body
  slowly holds a goroutine and a backend connection indefinitely.
- **Responses to clients:** there is no `WriteTimeout`, so a client that reads slowly does the same.
- **Response bodies from backends:** no timeout applies once response headers arrive. A backend
  that stalls mid-body holds the request open.
- **Concurrency:** there is no limit on concurrent requests and no `MaxConnsPerHost`.

The effect: slow clients or stalled backends can exhaust goroutines, file descriptors or backend
connections. Revisit before exposing the load balancer to untrusted clients.

## 8. Startup and graceful shutdown

`run` in `cmd/lb` owns the ordering of both:

```mermaid
sequenceDiagram
    participant OS
    participant M as cmd/lb run
    participant HC as health.Checker
    participant S as server.Run
    participant HS as http.Server

    M->>M: signal.Notify(SIGINT, SIGTERM); go signal goroutine
    M->>HC: Init(ctx): startup probe round
    alt ctx canceled during Init
        M->>OS: return nil without listening (exit 0)
    end
    M->>M: net.Listen(listen)
    Note over M: log "listening" addr=…; onListening(addr) if non-nil
    M->>HC: go Run(checkerCtx), checkerCtx = WithCancel(WithoutCancel(ctx))
    M->>S: Run(ctx, listener, proxy handler, opts) (blocks)
    OS->>M: SIGINT / SIGTERM
    Note over M: signal goroutine cancels ctx and keeps catching:<br/>a second SIGINT/SIGTERM exits 130/143
    Note over S: 1. log "shutdown started",<br/>deadline = now + shutdown_timeout (WithoutCancel(ctx))
    S->>HS: 2. draining = true (handler adds Connection: close),<br/>close listener, wait for Serve to return
    Note over S: 3. no SetKeepAlivesEnabled(false), no Shutdown yet
    S->>HS: 4. close Idle conns and New conns with no byte read
    loop 5. every 5ms until no New/Active conn or deadline
        Note over S,HS: partial-header requests finish and are served,<br/>conns reaching Idle are closed
    end
    S->>HS: 6. Shutdown(same deadline)
    alt deadline not passed
        S->>M: log "drained", nil
    else deadline passed (in step 5 or by the time Shutdown returns)
        S->>HS: Close()
        S->>M: log "shutdown timed out, forcing close", error wrapping DeadlineExceeded
    end
    M->>HC: cancel checkerCtx, wait for Run to return
    alt second SIGINT / SIGTERM before run returns
        OS->>M: signal
        M->>OS: log "second signal, exiting"; os.Exit(130 / 143)
    end
    M->>M: signal.Stop; stop the signal goroutine and wait for it
    M->>OS: exit 0 or 1
```

- One `signal.Notify` registration covers all of `run`. The first SIGINT or SIGTERM cancels ctx;
  the next one (either, in any order) logs `second signal, exiting` and exits 130 (SIGINT) or 143
  (SIGTERM) at once, without waiting for the drain. A cancel by the caller is not a signal. There
  is no gap in which a second signal is dropped, because the registration is never undone while
  `run` works. `signal.Stop` and `signal.Reset` are not enough: they restore the inherited
  disposition, which is "ignore" for SIGINT in a background job of a non-interactive shell, and
  `signal.Ignored` then reports false; `os/signal` cannot force the default. 130/143 match 128+n,
  but a parent that checks `WIFSIGNALED` sees a normal exit. `os.Exit` skips deferred cleanup,
  which is intended for a forced stop.
- On every return path `run` calls `signal.Stop`, stops the signal goroutine and waits for it, so
  nothing that can call `os.Exit` or receive a signal outlives `run`.
- A signal during the startup round makes `Checker.Init` return early; `run` then returns nil
  without opening the listener.
- The shutdown deadline is derived from `context.WithoutCancel(ctx)`. Deriving it from the
  already-canceled signal context would make `Shutdown` return at once without draining anything.
- The health checker has its own context, `context.WithCancel(context.WithoutCancel(ctx))`, canceled
  only **after** the drain, so requests during the drain are still routed by current health. `run`
  then waits for `Checker.Run` to return before returning itself, on every path.
- Every timeout reaching `proxy`, `server` and `health` is mapped from the validated config, which
  guarantees each is > 0. Go reads a zero timeout as "no timeout", so no zero may reach them;
  `proxy.New` applies no defaults of its own.
- **Why not call `Shutdown` at once:** once `http.Server.Shutdown` has started, `net/http`'s
  serve loop reads a request, sees it is shutting down and closes the connection without a
  response. A client whose headers finish after the signal would get 0 bytes, so `server.Run`
  drains in its own steps and calls `Shutdown` last.
- **The 5 s trap:** `SetKeepAlivesEnabled(false)` and `Shutdown` both call `closeIdleConns()`,
  which treats a `StateNew` connection older than 5 s as idle and closes it (Go issue 22682). With
  `read_header` at 10 s, a client that began sending headers 5-10 s before the signal would be
  reset. So lb never calls `SetKeepAlivesEnabled(false)`, and calls `Shutdown` only after its own
  wait has ended.
- **Tracking (from startup):** the listener is wrapped so every accepted connection records, in an
  atomic flag, whether any byte has been read from it. `http.Server.ConnState` records each
  connection's current state. A silent connection and a partial-header one are both `StateNew`; the
  first-byte flag tells them apart. Connection age is never used.
- **Handler wrapper:** once the drain has started, it sets `Connection: close` on every response
  before calling the proxy handler, so `net/http` closes the connection after the response. It
  replaces `SetKeepAlivesEnabled(false)`.
- **Drain steps** on ctx cancel:
  1. Log `shutdown started` and compute one deadline, now + `shutdown_timeout`. Every later step
     uses it; nothing extends it. `drained elapsed` is measured from here.
  2. Mark the drain started, close the listener and wait for `Serve` to return. After that, every
     accepted connection has had its `StateNew` hook, so step 4 can't miss one. `Serve`'s error
     after our own close is expected and not returned; a real `Accept` failure racing with it is
     dropped, since lb is stopping anyway. A `Serve` error before cancel is returned as before.
  3. Don't call `SetKeepAlivesEnabled(false)` or `Shutdown` yet (the 5 s trap).
  4. Close every connection that is `StateIdle`, or `StateNew` with no byte read. A silent
     connection, such as a browser preconnect, never holds the drain.
  5. Poll every 5 ms until no connection is `StateNew` or `StateActive`, or the deadline passes. A
     connection that reaches `StateIdle` meanwhile is closed from the `ConnState` hook. A
     partial-header connection is waited for, so its request is served with `Connection: close`;
     a stalled one holds the drain until `read_header` or the deadline, whichever comes first.
  6. Call `Shutdown` with the same deadline. If the deadline has passed, during step 5 or by the
     time `Shutdown` returns, log `shutdown timed out, forcing close`, call `Close()` and return an
     error wrapping `context.DeadlineExceeded`, even if `Shutdown` returned nil: with an expired
     context it may still have closed an old partial-header connection as idle. Otherwise log
     `drained` and return nil. `drained` means every connection finished before the deadline.
- Requests sent on an idle keep-alive connection at drain start are dropped, and so are bytes
  racing with step 4; see §7. Because v1 never hijacks connections (no upgrades, §5), the tracker
  sees every connection.
- `http.Server` sets `ReadHeaderTimeout` (slow-header protection) and `IdleTimeout`. There is
  deliberately no overall `WriteTimeout`, because it would cut off long or streaming responses.
- `server.Options` carries a `Logger` (nil means `slog.Default()`). `server.Run` logs "shutdown
  started", then "drained" (info) or "shutdown timed out, forcing close" (warn), and bridges
  `http.Server.ErrorLog` to the same logger. "Listening on" is logged by `cmd/lb`, not `server`.

## 9. Testing strategy

Everything runs under `go test -race`. Nothing uses `time.Sleep` to wait for state.

- Code that needs real sockets uses `httptest` servers and loopback listeners. It waits for
  asynchronous state with `testutil.WaitFor(t, cond func() bool, timeout)`, which polls and fails
  the test on timeout.
- Time-driven logic that doesn't need sockets runs under `testing/synctest`, with a fake clock. It
  can't drive real network I/O, so it is paired with fakes.

| Package | What is tested |
|---|---|
| `config` | Table tests: valid file, defaults applied, unknown field, missing `health_check.path`, health path without a leading `/` or with `?` or `#`, backend URL with a path, query or fragment, bad duration, each validation rule. |
| `backend` | `Pool.Healthy` filtering. |
| `balancer` | Table tests for rotation order. N goroutines calling `Pick` concurrently produce an even distribution (±1). `done` is safe to call. |
| `health` | **State machine** under `synctest.Test` with a fake `probe` func the test controls: startup pass leads to healthy, startup fail leads to unhealthy, then `rise` and `fall` transitions as fake time advances. `Run` returns after cancel. **Single HTTP probe** against `httptest`: 2xx passes; 5xx, 3xx (not followed), timeout and connection refused fail; the probe URL is joined correctly. **`Init` timing** under `synctest`, with a fake probe that blocks until its context is canceled: `Init` returns after exactly one probe timeout and leaves the backend unhealthy. |
| `proxy` | The fake backend sends each received request to a channel. Assert XFF appended to an existing chain, XFH equals the original Host, the backend receives its own host as Host, and path and query pass through. Round-robin across two backends; `done` is called exactly once per request, including on panic. **Error classification** uses an injected dialer that returns a synthetic `*net.OpError{Op: "dial"}`: refused and dial timeout both map to 502, with no second backend contacted. One end-to-end test uses a real started-then-closed `httptest.Server` for "connection refused"; there is a rare chance another test grabs the same port. All unhealthy gives 503. The 504 backend blocks until `r.Context().Done()`, so `httptest.Server.Close` (which waits for handlers) doesn't hang. A canceled client gets nothing written. A 103 followed by a failure still produces a 502. **Upgrades:** a request with `Connection: Upgrade` and `Upgrade: websocket` reaches the backend without the `Upgrade` header and no connection is hijacked; a backend that answers 101 anyway produces a 502. |
| `server` | A backend blocks on a channel. Start a request, cancel ctx, assert new connections are refused, unblock, assert the in-flight request got 200 and `Run` returned nil. A second case asserts a forced close and an error after `shutdown_timeout`. **Late requests:** partial headers finished after cancel get a 200 with `Connection: close` and then EOF, also on a connection older than 5 s (about 7 s of deliberate delay) and through an `httputil.ReverseProxy` whose backend sends `Connection: keep-alive`. A silent connection and an idle keep-alive connection are closed and `Run` returns in under 1 s. A keep-alive request in flight at cancel that finishes while a stalled partial-header connection still holds the drain has its connection closed within 1 s, before `Run` returns. A stalled partial connection plus a slow handler share one deadline: the error wraps `DeadlineExceeded` within 1.5 × `shutdown_timeout`. Tests synchronize through an unexported `hooks` field in `server.Options` (`onConnState`, `onFirstRead`, `onDrainReady`), set per `Run` call. Unlike `cmd/lb`'s package-level `runChecker`, it can't leak between tests, and `cmd/lb` can't set it. |
| `cmd/lb` | `run` with a temp config listening on `127.0.0.1:0`; the test learns the real address through `onListening`. Assert the startup round finishes before the port accepts, and the checker stops after the server drains. The checker keeps probing during the drain, and `run` waits for it: a package-level test hook, `runChecker` (defaulting to `(*health.Checker).Run`), lets the test hold the checker goroutine open after `Run` returns and assert `run` has not returned. **Mapping:** every config field reaches its options struct, and every mapped `time.Duration` is > 0 for both a defaults-only and a full config. **Errors:** invalid config (naming the field), bad flags, port in use, shutdown timeout; none of them calls `onListening`. **End-to-end:** two healthy `httptest` backends get alternating 200s; all unhealthy gives 503. **Child process** (the test binary re-runs itself as `lb`, Unix only): invalid config exits 1, SIGINT and SIGTERM exit 0, and a second signal during a long drain exits 130/143 (SIGINT/SIGTERM) at once, in every order and also with SIGINT inherited as ignored (`/bin/sh -c "trap '' INT; exec …"`). **Signal goroutine:** a `watchSignals` test hook holds the goroutine open to assert that `run` waits for it, and a SIGTERM sent to the test process after `run` returns does not reach `run`'s channel. |
| `cmd/demo-backend` | Answers 200 with its name on every path and logs the request; `run` returns nil and stops accepting after cancel. |

**Smoke test** (`scripts/smoke.sh check`, [docs/smoke-test.md](docs/smoke-test.md)): builds `lb` and `cmd/demo-backend`, runs them on real ports and checks round-robin, failover after a backend stops, 503 with all backends down, and a clean SIGINT shutdown. It complements the Go tests, which use `httptest`, and is run by hand, not in CI.

## 10. Extension points (not in v1)

- **Least-connections:** a new `Balancer` that keeps a count per `*Backend` under a mutex. `Pick`
  chooses the lowest count and increments it in the same critical section; `done` decrements it.
- **Weighted:** add `weight` to backend config and `Backend`, plus a new `Balancer` using smooth
  weighted round-robin. That algorithm keeps a running score per candidate across picks, so it
  needs a mutex and state keyed by `*Backend` (dropping entries for backends no longer offered).
  Unlike round-robin it is not lock-free.
- **Outlier detection:** eject a backend whose real traffic fails (e.g. consecutive 5xx or dial
  errors) even while its health endpoint is green. To keep a single writer for `Backend.healthy`,
  the proxy would report failures over a channel to that backend's health goroutine. The proxy
  sends without blocking and drops the report when the channel is full, so a slow health goroutine
  can never stall the request path.
- **TCP routing:** reuse `backend`, `balancer` and `health`; add `internal/tcpproxy` with its own
  listener loop. `Balancer.Pick` has no HTTP types, and `done` maps onto connection close.
- **TCP health checks:** promote the `probe` func field to an exported `Prober` interface, with HTTP
  and TCP-connect implementations, and let `cmd/lb` choose one from config.

### Retry on another backend (designed, deferred from v1)

The design was reviewed and is ready to build. The main benefit: a request routed to a backend that
just went silent goes to another backend instead of returning 502.

- **When to retry:** only when all of these hold.
  - The error is a dial failure (`*net.OpError` with `Op == "dial"`, refused or dial timeout), so
    the backend never saw the request.
  - The method is idempotent per RFC 9110 (GET, HEAD, OPTIONS, TRACE, PUT, DELETE). A dial failure
    already means the backend never saw the request, so this is a second line of defense: if an
    error were ever misclassified, retrying would still be harmless.
  - The request has no body (`r.Body == http.NoBody`).
  - Attempts so far are below a new `max_attempts` config field (≥ 1, default 3), and an untried
    healthy backend remains.
- **Pool:** `Healthy(exclude ...*Backend)` skips backends already tried for this request.
- **Mechanism (chosen over a custom `RoundTripper`, which would fight ReverseProxy because the URL
  is already rewritten):** a per-attempt error recorder. Each attempt runs with a fresh error slot
  in its request context (`r.WithContext`), and `ErrorHandler` stores the error there instead of
  writing a response. The handler loop then decides whether to retry or map the error (§5).
  Reusing one slot would let attempt 1's error survive a successful attempt 2 and produce a second
  response.
- **`done`:** each attempt runs in its own closure with `defer done()`. A plain `defer` in the loop
  would hold every attempt's `done` until the handler returned.
- **1xx responses:** only a status of 200 or more may count as "response started". A 1xx forwarded
  before a failed attempt must not stop the handler from writing the final 502 or 504.
- **Status when no untried backend remains:** 503 on the first attempt, otherwise 502 with the
  last error.
- **Tests:** a GET retries and succeeds on the next backend; POST, and requests with a body, get 502
  without retry; PUT and DELETE without a body are retried; a stale error from attempt 1 never
  produces a second response after attempt 2 succeeds.
- If upgrades are supported by the time retry is built, the retry loop must also use the
  response-writer wrapper described below, so it never retries or writes after a hijack.

### Connection upgrades (designed, deferred from v1)

Enabling WebSocket and h2c means no longer deleting the `Upgrade` header (§5), so ReverseProxy
hijacks the client connection and pipes bytes both ways. Two things change:

- **A response-writer wrapper.** ReverseProxy still calls `ErrorHandler` after it has hijacked the
  connection (for example when writing the 101 response fails), so `ErrorHandler` must know
  whether a hijack happened and write nothing in that case. The wrapper:
  - implements `Hijack` itself and records the hijack there. ReverseProxy hijacks and flushes
    through `http.NewResponseController`, which uses the wrapper's own method if it has one and
    otherwise follows `Unwrap()` to the real writer, so a wrapper with only `Unwrap` would let the
    hijack bypass the record;
  - implements `Unwrap()`, so flushing (streaming, SSE) and other optional interfaces reach the real
    writer. A wrapper with neither method would break upgrades and buffer streams;
  - marks the response started only for a status of 200 or more (see the 1xx rule above).
- **Shutdown.** `http.Server.Shutdown` doesn't track hijacked connections, so upgraded connections
  are not drained and close when the process exits. To close them deliberately, track them and
  close them from a `RegisterOnShutdown` hook.
- **Tests:** a WebSocket upgrade through the wrapper is recorded as hijacked, and a failure after it
  writes nothing; an SSE backend's events reach the client as they are flushed, not buffered.

## 11. Decision log

| Decision | Choice | Why |
|---|---|---|
| Config format | JSON | Standard library only; strict decoding catches typos. |
| Config defaults | Fill only absent keys; an explicit zero is validated and rejected | A written `0` usually means something (e.g. "no timeout"); replacing it with a default would hide the mistake. |
| Duplicate backends | Rejected at load, compared on normalized `http://host:port` | `http://h` and `http://h:80` are one endpoint; listing both would double its traffic share. |
| Retry policy | No retry in v1; every request goes to exactly one backend | Keeps v1 small. The reviewed design is kept in §10 for a later version. |
| Connection upgrades | Not supported in v1: the `Upgrade` header is dropped, so backends see a plain request | Allowed by HTTP and harmless for clients that don't need the upgrade; ReverseProxy never hijacks, so no response-writer wrapper is needed and the shutdown tracker sees every connection. The design is kept in §10. |
| Backend idle timeout | `timeouts.backend_idle`, default 4s, configurable | Must be below the shortest backend keep-alive so we always close idle connections first; 4s is below the common 5s defaults. |
| Health model | `rise`/`fall` thresholds; a startup probe round sets the initial state | Damps flapping; never routes to a backend that hasn't passed a probe; restarts don't cause a 503 window. |
| All backends unhealthy | 503, no fail-open | Don't route to backends we believe are down; a misconfigured health check is loud on the first deploy. |
| Health check path | Required, no redirects followed | A guessed `/` or a followed redirect produces false results. |
| `X-Forwarded-For` | Append to the client's chain | Correct behind another proxy; backends trust only the rightmost entry. |
| Host header to backends | The backend's own host | Matches `SetURL` and nginx's default; the original host is in `X-Forwarded-Host`. |
| Health filtering | In `Pool`, not in strategies | One place for health; strategies stay simple and reusable for TCP. |
| `Balancer.Pick` | Returns `(backend, done)` | Least-connections can choose and count atomically; the accounting is reusable for TCP. |
| Error handling | `ErrorHandler` writes the status directly (§5) | Without retries or upgrades it only runs before anything was written, so no error recorder or wrapper is needed. |
| Header rewriting | `ReverseProxy.Rewrite` | Strips hop-by-hop and spoofable forwarded headers before our code runs. |
| Transport | Built from scratch with every field set (§5) | Go's defaults reuse connections badly and honor `HTTP_PROXY`, which hides dial errors. |
| Dial failure status | 502, including dial timeout | Unreachable is a bad gateway; 504 is kept for a backend that accepted but didn't answer. |
| Dial timeout default | 500ms | Backends are on the same network. Without retries, a silent backend costs each request routed to it 500ms and a 502 until it is ejected (≤ 15s by default). Revisit if it causes false failures. |
| Probe abstraction | Unexported `probe` func field on `Checker`; backends stay URLs | Enough for testing the state machine; an exported `Prober` and a non-URL address wait for TCP. |
| Resource limits | Known gaps, documented in §7, not bounded in v1 | Doing it without cutting off streaming needs idle-progress deadlines; deferred. |
| Shutdown ordering | Owned by `cmd/lb run`: drain HTTP, then stop health checks | `server` stays independent of `health`; reusable for a TCP front end. |
| Zero timeouts | Every timeout is mapped from the validated config (each > 0) and tested; `proxy.New` applies no defaults | A second source of defaults in `proxy.New` could drift from `config`'s. |
| Command line and logging | Required `-config <path>`; `-h` exits 0; slog text handler to stderr at info level, passed explicitly | Standard library only; explicit loggers keep components testable and avoid global state. |
| Signal during startup | `run` returns nil without listening | The operator asked to stop; that is not a failure. |
| `runChecker` test hook | Package-level variable in `cmd/lb`, defaulting to `(*health.Checker).Run` | A goroutine-stack scan caught a missing wait for the checker in only 40–64% of runs; the hook makes the failure reliable. |
| Second signal during drain | Keep catching SIGINT/SIGTERM for all of `run`; the second one logs and exits 130 (SIGINT) / 143 (SIGTERM) via `os.Exit` | `signal.Stop`/`Reset` restore the inherited disposition, so lb started with SIGINT ignored (a background job of a script) waited out `shutdown_timeout`. Rejected: re-raising with an exit fallback (two paths, fallback hard to test) and documenting the limit. Cost: a parent sees exit 130, not death by SIGINT. |
| Late requests during drain | lb drains in its own steps (§8): it closes the listener, idle connections and silent connections (no byte read), waits for partial-header and active ones, sets `Connection: close` through a handler wrapper, and calls `Shutdown` last with the same deadline | `Shutdown` drops a request whose headers finish after it starts, and `SetKeepAlivesEnabled(false)`/`Shutdown` reset `StateNew` connections older than 5 s. Rejected: answering 503 (same machinery, refuses work lb could do); documenting only (keeps 0-byte responses); `net/http`'s 5 s rule or a grace period for silent connections (delays every drain); `SetKeepAlivesEnabled(false)` at drain start (ships a known case of this bug). Known limitation: a request on an idle keep-alive connection (§7). |
| Smoke-test backends on Ctrl-C | `smoke.sh` starts each demo backend in its own process group (`set -m` around the launch), so Ctrl-C reaches only lb | Ctrl-C signals the whole foreground group, and ignoring SIGINT does not shield the backends because Go re-enables it. Without this, a request that finished during lb's drain got a 502. Rejected: a `demo-backend` keep-serving flag (more code and tests, tied to `shutdown_timeout`, slows Ctrl-C on a hand-run backend) and documenting the 502 only. Cost: a script killed without cleanup (e.g. `kill -9`) can leave the backends on their ports; documented in `docs/smoke-test.md`. |
