# LoadBalancer

A learning project for working with Claude Code, not a Go or load-balancing project.

## Purpose

This repo is where I practice AI-assisted development with Claude: agents and model choice, skills,
planning and review workflows, and test environments. The load balancer is only the vehicle. Claude
wrote most of the code, under that workflow.

It is not meant as a reference for Go or for load balancer design, and it isn't meant for
production use. The parts worth looking at are how the work is done:

- `.claude/agents/` and `.claude/skills/`: the planner, implementer and reviewer agents, and the
  `/orchestrate` and `/design-issue` skills that run them.
- `CLAUDE.md`: the project rules the agents follow.
- The issues and pull requests: most changes go from an issue through a plan, a build, an
  independent review and a human merge, and the threads show each step.

## Setup

After cloning, enable the repo's git hooks (git does not copy this setting into new clones):

```sh
git config core.hooksPath .githooks
```

## Trying it out

`scripts/smoke.sh up` runs the load balancer against two demo backends on your machine, and
`scripts/smoke.sh check` checks round-robin, failover, 503 and shutdown end to end. See
[docs/smoke-test.md](docs/smoke-test.md).
