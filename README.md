# LoadBalancer

Building a loadbalancer

## Setup

After cloning, enable the repo's git hooks (git does not copy this setting into new clones):

```sh
git config core.hooksPath .githooks
```

## Trying it out

`scripts/smoke.sh up` runs the load balancer against two demo backends on your machine, and
`scripts/smoke.sh check` checks round-robin, failover, 503 and shutdown end to end. See
[docs/smoke-test.md](docs/smoke-test.md).
