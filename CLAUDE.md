# LoadBalancer

An HTTP (L7) load balancer in Go. TCP (L4) routing comes later — don't build for it yet.
This is also a learning project for AI-assisted development: when you make a non-obvious
choice, say why in one or two sentences.

## Commands
- Build: `go build ./...`
- Test: `go test -race ./...`
- Vet: `go vet ./...`
- Format check: `gofmt -l .` (must print nothing)

## Definition of done
A change is done only when format check, vet, and `go test -race ./...` all pass,
and you have shown the output. "Should work" is not done.

## Conventions
- Go 1.27. Standard library first; ask before adding any third-party dependency.
- Tests live next to the code (`foo_test.go`), table-driven where it fits.
- Use `net/http/httptest` for fake backends. No `time.Sleep` to wait for state in tests;
  synchronize with channels or polling helpers with a timeout.
- Anything shared across goroutines must be safe under `-race`.
- Design decisions live in `ARCHITECTURE.md`; update it when the design changes.

## Commits
- Use Conventional Commits: `type(optional-scope)!: description`.
- Allowed types: feat, fix, docs, style, refactor, perf, test, build, ci, chore, revert.
- Subject line in the imperative mood ("add", not "added") and under 72 characters.
- The `.githooks/commit-msg` hook enforces the format.

## Workflow
- Work on a branch, never commit directly to `main`.
- Claude writes the code; a separate agent reviews it before merge.
- Don't push or open PRs unless asked.
