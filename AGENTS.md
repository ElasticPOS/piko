# AGENTS.md — Contributor Guide

ElasticPOS's fork of [andydunstall/piko](https://github.com/andydunstall/piko),
the tunnel that makes each till reachable from the internet. Every till runs a
Piko agent that connects out to this server; `<endpoint>.harmonypos.io` then
reaches that business's till. Production is the Fly app
`piko-fragrant-voice-7319`.

## Repo
- **Remotes:** `origin` is ElasticPOS/piko, `upstream` is andydunstall/piko.
- **Module path:** it stays `github.com/andydunstall/piko`, so consumers
  (desktop) pull the fork with a `replace` in their `go.mod`.
- `server/` the server (proxy, upstreams, cluster); `agent/` and `client/`
  the agent side; `cli/` the commands; `tests/` system tests.

## Commands
```sh
go build ./...
go vet ./...                              # make lint also runs golangci-lint
go test ./...                             # make inline-test
go test ./tests/... -tags system -count 1 # make system-test
goimports -w -local github.com/andydunstall/piko .
```
CI (`build.yaml`) builds, runs the unit tests and the system tests.

## What the fork adds
Keep these compatible: tills in the field depend on them.
- **Endpoint:** the `x-piko-endpoint` header, else the first label of the host
  (`EndpointIDFromRequest`).
- **Upstream groups:** an upstream can join a group (agent config `group`). A
  till's group is its branch ID, so a business's tills can share one endpoint
  and each branch stays reachable on its own.
  - `/_g/<group>/…` reaches only that group's upstreams. The prefix is
    stripped before forwarding, and the answer is 502 when the group has none.
  - TCP forwarding takes a group too.
  - `GET /_g/` lists the groups with an upstream connected, across the cluster:
    `{"groups": [...]}`.
  - The `piko_group` cookie is only a preference: when that group has no
    upstream, any upstream of the endpoint answers.
  - An AI app's requests (`/mcp`, `/oauth/…`, `/.well-known/oauth-…`) without
    a prefix all go to the endpoint's home group, the first in order (the
    oldest branch), whatever the cookie says. While that till is away the
    answer is 502 for up to 7 days, not another till (`homegroup.go`).
- **No group means the old behaviour:** any upstream of the endpoint. An
  endpoint with one till must keep working exactly as before.

## Workflow
- **Changes go through PRs.** Every PR deploys its own preview cluster,
  `piko-pr-<number>` (two machines in fra), destroyed when the PR closes
  (`fly-preview.yml`). On a preview, upstreams need a real till licence, and
  requests name the endpoint with `x-piko-endpoint`.
- **Merging to main deploys nothing.** Production deploys only from a pushed
  version tag `v1.0.0` or later (`fly-deploy.yml`). Push a tag only when asked.
- **`harmonypos.harmonypos.io` is deliberately DNS-only** in Cloudflare: it
  points straight at Fly, without Cloudflare's proxy, for latency. The upstream
  port 8001 and the admin port 8002 depend on that.
