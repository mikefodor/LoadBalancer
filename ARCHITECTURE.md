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

**Not in v1:** TLS, TCP (L4) routing, sticky sessions, config reload, metrics.

Constraints: standard library only, a pluggable balancing strategy (least-connections and weighted
come next, TCP later), and everything testable with `net/http/httptest`.

## 2. Package layout

Module path: `github.com/mikefodor/LoadBalancer`.

| Path | Responsibility |
|---|---|
| `cmd/lb/main.go` | `main` calls `run(ctx, args, onListening func(net.Addr)) error`, which loads config, wires components, runs the startup probe round, opens the listener, reports its address through `onListening` (nil in production; tests use it to learn the port) and owns shutdown ordering. |
| `internal/config` | Load and validate the JSON config; `Duration` type. |
| `internal/backend` | `Backend` (URL plus health flag) and `Pool`. |
| `internal/balancer` | `Balancer` interface and `RoundRobin`. |
| `internal/health` | Active health `Checker`: startup round, then periodic probes. |
| `internal/proxy` | The `http.Handler`: pick, forward, retry, map errors. |
| `internal/server` | HTTP serving: `Run(ctx, ln, h, opts)` serves `h` on `ln` until ctx is canceled, then drains. |
| `internal/testutil` | Test helpers, such as `WaitFor`. |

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

// Healthy returns a fresh slice of healthy backends, minus any in exclude.
func (p *Pool) Healthy(exclude ...*Backend) []*Backend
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
| **A. Pool filters; the strategy picks from what it's given** (chosen) | Health logic lives in one place. Strategies are easy to table-test. Excluding already-tried backends on retry is free. | Round-robin over a filtered list shifts slightly when the healthy set changes. |
| B. Each strategy owns the list and checks health itself | Each strategy can keep stable internal indexes. | Every strategy duplicates the health and exclude logic. |

`Pick` deliberately takes no `*http.Request`, so the same strategies can serve TCP routing later.
A request-aware strategy (hashing, sticky sessions) would be a separate, optional interface.

### Trade-off: how the pool reads health

`Pool.Healthy` filters on every request (n atomic loads plus one small allocation), instead of
reading a snapshot `atomic.Pointer[[]*Backend]` that the checker rebuilds on each transition. With a
handful of backends the cost is negligible, and the snapshot and the flags can never disagree.
Revisit if profiling says otherwise.

## 4. Configuration

JSON, decoded with `encoding/json` and `DisallowUnknownFields`, so a misspelled key fails at startup
instead of being silently ignored.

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
  "max_attempts": 3,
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
- **Required:** `listen`, at least one backend, and `health_check.path`. The path has no default:
  guessing `/` is how a backend that answers `/` with a redirect or a 401 never becomes healthy.
  It must start with `/` and may not contain `?` or `#`: `JoinPath` would escape them (`?` becomes
  `%3F`), so `/healthz?full=1` would silently probe the wrong URL.
- `timeouts.backend_idle` must stay below the shortest keep-alive timeout of any backend (§5
  Transport).
- **Backend URLs** must have scheme `http` and a host, with no path (other than empty or `/`), no
  query and no fragment, and no duplicates. Rejecting paths keeps request and probe URL building
  unambiguous.
- **Other rules:** durations > 0, `rise` ≥ 1, `fall` ≥ 1, `health_check.timeout` <
  `health_check.interval`, `max_attempts` ≥ 1.
- Every other field has a default: the values shown above.

## 5. Request flow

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
    loop up to max_attempts
        H->>P: Healthy(tried...)
        alt no candidates
            H-->>C: 503 (first attempt) / 502 (after failed attempts)
        end
        H->>B: Pick(candidates)
        B-->>H: backend b, done
        H->>RP: ServeHTTP(w, r) with a fresh error slot
        RP->>BE: forwarded request (Rewrite sets URL, Host, XFF, XFH)
        alt response received
            BE-->>RP: response
            RP-->>C: streamed response
        else dial failure and request is retry-safe
            RP-->>H: error recorded, nothing written
            Note over H: add b to tried, next attempt
        else other error
            RP-->>H: error recorded
            H-->>C: 502 / 504 (only if nothing was written yet)
        end
        Note over H: done() runs exactly once per attempt, via defer, on every path
    end
```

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

### Transport

The transport is built from scratch, not cloned from `http.DefaultTransport`, so every setting is
deliberate:

| Field | Value | Why |
|---|---|---|
| `Proxy` | `nil` | Ignore `HTTP_PROXY` from the environment. With a proxy, dial errors report as `Op == "proxyconnect"`, which would silently disable retry. |
| `DialContext` | `net.Dialer{Timeout: timeouts.dial, KeepAlive: 30s}`, overridable through `proxy.Options.DialContext` | Bounded connect time; dead peers are detected. The override exists so tests can inject a dialer that returns synthetic dial errors (§9). |
| `MaxIdleConnsPerHost` | 64 | The default of 2 closes most connections after one use under concurrency. |
| `MaxIdleConns` | 0 (no total cap) | The per-backend cap is the limit that matters. |
| `IdleConnTimeout` | `timeouts.backend_idle`, default 4s | Expire idle connections. Must stay below the **shortest** keep-alive timeout of any backend (Node.js and Apache default to 5s, nginx to 75s), with some margin, so we always close an idle connection before the backend does. If the backend closes first, a request can be written onto a connection it is closing at that moment, and a non-replayable request (e.g. POST) fails with a spurious 502. Raise it only when every backend is known to keep idle connections longer; a lower value only costs an extra dial after a quiet period. |
| `ResponseHeaderTimeout` | `timeouts.response_header` | Bound the wait for a backend that accepted but doesn't answer. |
| `ExpectContinueTimeout` | 1s | Don't stall on backends that ignore `Expect: 100-continue`. |
| `DisableCompression` | `true` | Otherwise the transport adds `Accept-Encoding: gzip` and decompresses responses for nothing. |
| `ForceAttemptHTTP2` | `false` | HTTP/1.1 to backends (no TLS in v1). |

The health checker uses its own transport with the same `Proxy: nil` rule (§6).

### Retry

v1 retries only when it is provably safe:

- the error is a dial failure (`errors.As` to `*net.OpError` with `Op == "dial"`: connection refused
  or dial timeout), so the backend never saw the request;
- the method is idempotent per RFC 9110 (GET, HEAD, OPTIONS, TRACE, PUT, DELETE). A dial failure
  already means the backend never saw the request, so the method check is a second line of
  defense: if an error were ever misclassified as a dial failure, retrying would still be harmless;
- the request has no body (`r.Body == http.NoBody`);
- attempts so far < `max_attempts`, and an untried healthy backend remains.

Each attempt runs in its own closure with `defer done()`, so `done` runs even when ReverseProxy
panics with `http.ErrAbortHandler` on a response cut off mid-stream. A plain `defer` in the loop
would hold every attempt's `done` until the handler returned.

#### Trade-off: how to retry with `httputil.ReverseProxy`

| Option | Pros | Cons |
|---|---|---|
| **A. Per-attempt error recorder** (chosen) | ReverseProxy stays stock. The decision logic lives in a plain loop that is easy to test. | Needs a small context-carried slot and a response-writer wrapper. |
| B. Custom `RoundTripper` that swaps the backend mid-flight | Retry is invisible to the handler. | The URL and headers were already rewritten for the first backend, so it fights ReverseProxy and hides the decision. |

With A:

- **A fresh error slot per attempt.** Each attempt runs with a new slot in its request context
  (`r.WithContext`). ReverseProxy's `ErrorHandler` stores its error there instead of writing a 502.
  Reusing one slot would let attempt 1's error survive a successful attempt 2, and the loop would
  then write a second response.
- **A response-writer wrapper** records whether the response was started or the connection was
  hijacked (WebSocket and other upgrades). ReverseProxy still calls `ErrorHandler` after it has
  taken over the connection, for example when writing the 101 response fails. In that case the
  handler must write nothing. Three details matter:
  - **It implements `Hijack` itself** and records the hijack there. ReverseProxy hijacks and flushes
    through `http.NewResponseController`, which uses the wrapper's own method if it has one and
    otherwise follows `Unwrap()` to the real writer. A wrapper with only `Unwrap` would let the
    hijack bypass the record.
  - **It implements `Unwrap()`**, so flushing (streaming, SSE) and other optional interfaces reach
    the real writer. A wrapper with neither method would break upgrades and buffer streams.
  - **Only a status of 200 or more marks the response as started.** ReverseProxy forwards 1xx
    responses (e.g. 103 Early Hints) through `WriteHeader`. If a 1xx counted, an attempt that then
    failed would write nothing, and `net/http` would send an empty 200.
- When the round trip fails, `ErrorHandler` runs before anything has been written to the client, so
  a dial failure can always be retried safely.

### Error mapping (after retries are exhausted or not allowed)

Checked in this order:

1. The client went away (`r.Context().Err() != nil`): write nothing, log at debug.
2. The response was already started or the connection hijacked: write nothing, log the error.
3. Dial failure, refused or timed out: **502**. The backend is unreachable, which is a bad gateway,
   not a slow one.
4. Timeout after the connection was made (`net.Error` with `Timeout()`, which includes
   `ResponseHeaderTimeout`, or `context.DeadlineExceeded`): **504**.
5. Anything else: **502**.

No healthy backend at all on the first attempt: **503**.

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

### Concurrency

- The pass and fail counters live only inside that backend's goroutine and are never shared.
- **The only shared mutable state is `Backend.healthy`**, an `atomic.Bool` with exactly one writer
  (`Init` before serving starts, then that backend's goroutine) and many readers (request
  goroutines). Transitions are logged with `log/slog`.
- `RoundRobin` is lock-free: one `atomic.Uint64` add per pick.
- Races are accepted. A request can pick a backend in the instant before it turns unhealthy.
  Dial-failure retry covers the common case (the backend is gone); other cases return 502. The
  design does not attempt strict linearizability between health state and routing.
- `Checker.Run(ctx)` blocks until ctx is canceled and all probe goroutines have exited
  (`sync.WaitGroup`), so tests can prove there are no leaked goroutines.

## 7. Failure modes

| Condition | Behavior | Client sees |
|---|---|---|
| No healthy backends (at startup, or all down) | No forwarding attempt. No fail-open: we never route to backends we believe are down. | 503 |
| Backend refuses the connection or the dial times out | Retry on another healthy backend if retry-safe. Until health checks mark a silent backend down (up to `fall × interval`, 15s by default), each request routed to it loses one `dial` timeout (500ms by default) before the retry goes elsewhere. Up to `max_attempts × dial` (1.5s) only if several backends are silent at once. | Response from another backend, else 502 |
| Backend accepts but sends no headers within `response_header` | No retry (the backend may have acted) | 504 |
| Backend returns a 5xx | Passed through unchanged; only the health check judges health. A backend that fails every real request while its health endpoint stays green stays in rotation (see §10). | The backend's 5xx |
| Backend dies mid-response | ReverseProxy aborts with `http.ErrAbortHandler`, and `http.Server` drops the connection | Truncated response or reset connection |
| Client disconnects | Request context canceled, which cancels the outbound request | Nothing |
| Health endpoint redirects (3xx) or requires auth (401) | Counted as a failure; the status is logged | 503 if it applies to every backend |
| Health endpoint flaps | The `rise` and `fall` thresholds damp it | Stable routing |
| Health probe hangs | Per-probe timeout counts as a failure | Nothing |
| Upgraded connection (e.g. WebSocket) during shutdown | Not drained: `http.Server.Shutdown` doesn't track hijacked connections. They close when the process exits. | Connection closed |
| Invalid config | Exit non-zero before listening, with an error naming the field | Nothing |
| Listen port in use | Exit non-zero | Nothing |
| Shutdown exceeds `shutdown_timeout` | `srv.Close()` forcibly closes the remaining connections; exit non-zero | Reset connection |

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

    M->>HC: Init(ctx): startup probe round
    M->>M: net.Listen(listen)
    M->>HC: go Run(checkerCtx)
    M->>S: go Run(ctx, listener, proxy handler, opts)
    OS->>M: SIGINT / SIGTERM
    Note over M: ctx canceled; stop() so a second signal kills immediately
    S->>HS: Shutdown(WithTimeout(WithoutCancel(ctx), shutdown_timeout))
    Note over HS: close listener, close idle conns,<br/>wait for active requests
    alt drained in time
        HS-->>S: nil
    else timeout
        HS-->>S: context.DeadlineExceeded
        S->>HS: Close()
    end
    S-->>M: nil or error
    M->>HC: cancel checkerCtx, wait for Run to return
    M->>OS: exit 0 or 1
```

- The signal context comes from `signal.NotifyContext`. After the first signal, `run` calls its
  `stop()`, which restores default signal handling, so a second Ctrl-C exits immediately instead of
  waiting out the drain.
- The shutdown deadline is derived from `context.WithoutCancel(ctx)`. Deriving it from the
  already-canceled signal context would make `Shutdown` return at once without draining anything.
- The health checker has its own context, canceled only **after** the drain, so retries during the
  drain still see current health.
- `http.Server` sets `ReadHeaderTimeout` (slow-header protection) and `IdleTimeout`. There is
  deliberately no overall `WriteTimeout`, because it would cut off long or streaming responses.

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
| `backend` | `Pool.Healthy` filtering, with and without exclusions. |
| `balancer` | Table tests for rotation order. N goroutines calling `Pick` concurrently produce an even distribution (±1). `done` is safe to call. |
| `health` | **State machine** under `synctest.Test` with a fake `probe` func the test controls: startup pass leads to healthy, startup fail leads to unhealthy, then `rise` and `fall` transitions as fake time advances. `Run` returns after cancel. **Single HTTP probe** against `httptest`: 2xx passes; 5xx, 3xx (not followed), timeout and connection refused fail; the probe URL is joined correctly. **`Init` timing** under `synctest`, with a fake probe that blocks until its context is canceled: `Init` returns after exactly one probe timeout and leaves the backend unhealthy. |
| `proxy` | The fake backend sends each received request to a channel. Assert XFF appended to an existing chain, XFH equals the original Host, the backend receives its own host as Host, and path and query pass through. Round-robin across two backends; `done` is called once per attempt, including on panic. **Error classification** uses an injected dialer that returns a synthetic `*net.OpError{Op: "dial"}`: GET retries and succeeds on the next backend; POST gets 502 without retry; a dial timeout maps to 502. One end-to-end test uses a real started-then-closed `httptest.Server` for "connection refused"; there is a rare chance another test grabs the same port. All unhealthy gives 503. The 504 backend blocks until `r.Context().Done()`, so `httptest.Server.Close` (which waits for handlers) doesn't hang. A stale error from attempt 1 never produces a second response after attempt 2 succeeds. **Wrapper:** a WebSocket upgrade through the wrapper is recorded as hijacked, and a failure after it writes nothing; an SSE backend's events reach the client as they are flushed, not buffered; a 103 followed by a dial failure still produces a 502, not an empty 200. PUT and DELETE without a body are retried; POST is not. |
| `server` | A backend blocks on a channel. Start a request, cancel ctx, assert new connections are refused, unblock, assert the in-flight request got 200 and `Run` returned nil. A second case asserts a forced close and an error after `shutdown_timeout`. |
| `cmd/lb` | `run` with a temp config listening on `127.0.0.1:0`; the test learns the real address through `onListening`. Assert the startup round finishes before the port accepts, and the checker stops after the server drains. |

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

## 11. Decision log

| Decision | Choice | Why |
|---|---|---|
| Config format | JSON | Standard library only; strict decoding catches typos. |
| Retry policy | Retry on another backend only after a dial failure, for bodyless requests with an RFC 9110 idempotent method (GET, HEAD, OPTIONS, TRACE, PUT, DELETE) | Never risks duplicate side effects; the method check keeps retry harmless even if an error is misclassified. |
| Backend idle timeout | `timeouts.backend_idle`, default 4s, configurable | Must be below the shortest backend keep-alive so we always close idle connections first; 4s is below the common 5s defaults. |
| Health model | `rise`/`fall` thresholds; a startup probe round sets the initial state | Damps flapping; never routes to a backend that hasn't passed a probe; restarts don't cause a 503 window. |
| All backends unhealthy | 503, no fail-open | Don't route to backends we believe are down; a misconfigured health check is loud on the first deploy. |
| Health check path | Required, no redirects followed | A guessed `/` or a followed redirect produces false results. |
| `X-Forwarded-For` | Append to the client's chain | Correct behind another proxy; backends trust only the rightmost entry. |
| Host header to backends | The backend's own host | Matches `SetURL` and nginx's default; the original host is in `X-Forwarded-Host`. |
| Health filtering | In `Pool`, not in strategies | One place for health; strategies stay simple and reusable for TCP. |
| `Balancer.Pick` | Returns `(backend, done)` | Least-connections can choose and count atomically; the accounting is reusable for TCP. |
| Retry mechanism | Per-attempt error recorder around stock `ReverseProxy`, plus a response-writer wrapper that implements `Hijack` and `Unwrap` and ignores 1xx | Keeps ReverseProxy unmodified; never writes after a response started or a hijack. |
| Header rewriting | `ReverseProxy.Rewrite` | Strips hop-by-hop and spoofable forwarded headers before our code runs. |
| Transport | Built from scratch with every field set (§5) | Go's defaults reuse connections badly and honor `HTTP_PROXY`, which breaks dial-error retry. |
| Dial failure status | 502, including dial timeout | Unreachable is a bad gateway; 504 is kept for a backend that accepted but didn't answer. |
| Dial timeout default | 500ms | Backends are on the same network; keeps the cost of a silent backend to 1.5s per request before ejection. Revisit if it causes false failures. |
| Probe abstraction | Unexported `probe` func field on `Checker`; backends stay URLs | Enough for testing the state machine; an exported `Prober` and a non-URL address wait for TCP. |
| Resource limits | Known gaps, documented in §7, not bounded in v1 | Doing it without cutting off streaming needs idle-progress deadlines; deferred. |
| Shutdown ordering | Owned by `cmd/lb run`: drain HTTP, then stop health checks | `server` stays independent of `health`; reusable for a TCP front end. |
