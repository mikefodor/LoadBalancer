# LoadBalancer

An HTTP (L7) load balancer in Go. TCP (L4) routing comes later — don't build for it yet.
This is also a learning project for AI-assisted development: when you make a non-obvious
choice, say why in one or two sentences.

## Commands
- Build: `go build ./...`
- Test: `go test -race -timeout 2m ./...`
- Vet: `go vet ./...`
- Format check: `gofmt -l .` (must print nothing)

## Definition of done
A change is done only when format check, vet, and `go test -race -timeout 2m ./...` all pass,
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
- PR titles are at most 71 minus the length of the ` (#N)` suffix that squash-merge appends, so the subject on main stays within 71 (the hook's `max_len`): 65 characters for two-digit PR numbers, 64 from PR #100 on (#100-#999).
- The `.githooks/commit-msg` hook enforces the format.

## Tasks
- GitHub issues in `mikefodor/LoadBalancer` are the source of truth for work.
- Only pick up issues labeled `status:ready`. Leave `status:blocked` and `needs:design` issues alone.
- One branch per issue, named `<type>/<issue-number>-<short-slug>` (e.g. `feat/12-round-robin`).
- The PR description includes `Closes #N`.
- Before calling an issue done, check every acceptance criterion and show the output of
  its "How to verify" commands.

## Workflow
- Work on a branch, never commit directly to `main`.
- Claude writes the code; a separate agent reviews it before merge.
- Don't push or open PRs unless asked.
- Don't merge while any agent is still working on the PR.
- A new request while a PR is open becomes a new issue, not a change to that PR.
