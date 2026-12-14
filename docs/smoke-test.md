# Smoke test

A repeatable way to run the load balancer against two real backends on your machine, either to try
it by hand (`up`) or to check end-to-end behavior with one command (`check`). It complements the Go
tests (ARCHITECTURE.md §9): those use `httptest`, while this runs the built binaries over real ports.
It is not run in CI.

## Prerequisites

- Go (the version in `go.mod`) and `curl`. The script needs bash 5.3 or newer (for example Homebrew's `/usr/local/bin/bash`), not macOS's bash 3.2. Under an older bash it prints the required and found version and exits 1 before starting anything.
- Free ports 8080, 9001 and 9002 on 127.0.0.1, or other ports set through the variables below.

## What it starts

- `cmd/demo-backend` twice: backend `a` on 9001 and backend `b` on 9002. It is a dev-only server
  that answers every path with 200 and its name (`a` or `b`) and logs each request.
- `lb` on 8080 with `examples/lb.json` (ports substituted when overridden). Its health checks run
  every 1s with `fall` 2, so a stopped backend is ejected within a few seconds.

Binaries, the generated config and the logs go into a temporary directory, which is removed on exit.

## `scripts/smoke.sh up`

Builds everything, starts it, prints the `curl` command to try and follows the logs:

```text
Running: backend a on 9001, backend b on 9002, lb on 8080.
Try:     curl -si http://127.0.0.1:8080/
```

`curl -s http://127.0.0.1:8080/` answers `a`, then `b`, then `a`, and so on. Stop a backend's
process to watch failover in the lb log (`backend is unhealthy`). The backends run in their own
process groups, so Ctrl-C reaches only lb, and they keep serving while it drains. The script waits
for lb to finish draining (up to `WAIT_SECS`); lb's `shutdown started` and `drained` lines show
once, in the live log, followed by `lb exited with 0`. Then it stops the backends. It still exits
130 after Ctrl-C (143 after SIGTERM), whatever lb's own exit code was. A second Ctrl-C while it
waits reaches lb too, because lb stays in the terminal's process group: lb logs `second signal,
exiting` and exits 130 on its own (`lb exited with 130`), unless the script's SIGKILL reaches it
first (`lb exited with 137`). The script's SIGKILL stays as the backstop: a second Ctrl-C (or a
SIGTERM) to the script kills lb with SIGKILL at once if it is still running (`lb exited with
137`), then the script finishes its cleanup.

## `scripts/smoke.sh check`

Runs the same startup, then these steps, printing PASS or FAIL for each:

1. **startup:** both backends listen and lb logs `listening` (polled, with a timeout).
2. **round robin:** 4 requests all return 200 with bodies `a b a b`.
3. **failover:** backend `a` is stopped; once lb logs it unhealthy, 4 requests all return 200 from `b`.
4. **all down:** backend `b` is stopped; once lb logs it unhealthy, a request returns 503.
5. **shutdown:** lb gets SIGINT, logs `drained` and exits 0.

Expected output:

```text
building lb and demo-backend into /tmp/lb-smoke.XXXXXX
PASS: startup: backends a (9001) and b (9002) up; lb listening on 8080
PASS: round robin: 200:a 200:b 200:a 200:b
PASS: failover: a stopped and marked unhealthy; 200:b 200:b 200:b 200:b
PASS: all down: 503:no healthy backends
PASS: shutdown: SIGINT, lb drained and exited 0
smoke check passed
```

It exits 0 when every step passes and 1 otherwise, printing the last lines of each log on failure.
Every process it started is stopped on exit, including on failure or Ctrl-C. Waits are polled
against a deadline, so no helper `sleep` is left behind.

## Variables

| Variable | Default | Meaning |
|---|---|---|
| `LB_PORT` | 8080 | lb listen port |
| `B1_PORT` | 9001 | backend `a` port |
| `B2_PORT` | 9002 | backend `b` port |
| `WAIT_SECS` | 15 | Upper bound for each wait (startup, ejection, exit, lb drain on Ctrl-C); a process still running after it is killed |

## Running each piece by hand

In three terminals:

```sh
go run ./cmd/demo-backend -addr 127.0.0.1:9001 -name a
go run ./cmd/demo-backend -addr 127.0.0.1:9002 -name b
go run ./cmd/lb -config examples/lb.json
```

Then `curl -si http://127.0.0.1:8080/` from a fourth. Ctrl-C each to stop it.

## Troubleshooting

- **Port in use:** `check` fails with `backend a did not start on port 9001 (port in use? ...)`, or
  the same for lb, and the log shows `bind: address already in use`. Free the port, or run for
  example `LB_PORT=18080 B1_PORT=19001 B2_PORT=19002 scripts/smoke.sh check`.
- **Build fails:** `check` prints `FAIL: build`; run `go build ./...` to see the error.
- **Failover times out:** the lb log (printed on failure) shows the health probes; check that
  `examples/lb.json` still has a short `interval` and `fall`.
- **Backends left running:** if the script is killed without its cleanup (for example `kill -9`),
  the backends can keep running and hold their ports, because they are in their own process
  groups. Find them with `pgrep -fl 'lb-smoke\.'`, then stop them with `kill <pid>`.
