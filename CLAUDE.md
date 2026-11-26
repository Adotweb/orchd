# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

orchd is the home-lab orchestrator: one stdlib-only Go binary (`package main`, module `orchd`, Go 1.24) with two modes. `orchd orchestrator` runs on the Pi. `orchd agent` runs on every machine. README.md is the overview; `docs/` holds the user-facing reference (`labels.md`, `configuration.md`, `api.md`, `how-it-works.md`, `deployment.md`, plus `project-page.md`, a write-up for the author's homepage). Read the relevant doc before you change label semantics, config keys or endpoints, and update it in the same change.

## Commands

```bash
go build ./... && go vet ./... && go test ./...   # Go 1.24 is installed on the Pi (arm64)
go run . version

# Build the image and redeploy on the Pi (root docker-compose.yml = the "orchd" Dockge stack)
docker compose up -d --build
docker logs -f orchd                  # orchestrator; the agent container is orchd-agent

# Other machines (hepheastus, goliath): deploy/agent with a .env
# Multi-arch: docker buildx build --platform linux/arm64,linux/amd64 -t <registry>/orchd:latest --push .
```

`services_test.go` has unit tests for label parsing, public domains, Caddyfile rendering and helpers. There's no linter config beyond `gofmt`/`go vet`. Power/relay/agent behaviour has no automated tests, so verify it on the live setup (logs: `machine_boot_latency`, `service_ready`, `sleep_refused`).

## Architecture

All files are in one package at the root. `main.go` dispatches on the subcommand.

- **orch.go**: config (`Config` / `MachineConfig`, loaded from JSON with defaults), the in-memory model (`Machine`, `Lease`, `Service`), persistence to `data/state.json` (a debounced `saver`), and the 5s reconcile `tick()`. `decideLocked` is the power state machine. A machine is *held* by any lease or any `pinned` service. When held and offline it sends one WoL, then waits 120s, which works around an e1000e NIC issue. When unheld and online past `idleMs` it sets `SleepPending`. `ingestLocked` folds agent reports into services and local leases. `desiredLocked` builds the response to an agent.
- **Fenced sleep**: `SleepPending` only becomes `Desired.Sleep=true` inside `desiredLocked`, and only if no lease exists at that moment. The agent (`agent.go: sleep()`) then re-checks its local providers before it runs `SLEEP_COMMAND`. If no agent has reported in the last 20s, the orchestrator falls back to the machine's `shutdown` command. Keep both fences when you touch shutdown logic.
- **Agent protocol**: the agent long-polls `POST /api/agent/report?wait=` (handled by `handleReport` in api.go), using `X-Machine-Id` + `X-Agent-Token`. Every lease change closes `o.changed`, which wakes the waiting long-polls (`notifyLocked`). The only commands that can travel to an agent are service running/stopped, wantLogs and sleep. The agent only touches containers labelled `orch.enable=true`.
- **services.go**: `parseService` turns `orch.*` labels into a `Service`. `sitesLocked` and `relayRoutesLocked` derive the Caddy sites and L4 relay routes from services plus manual `Domain`s and `Override`s. `applyRoutes` (debounced in `routeLoop`) pushes everything: Caddy first, then the relay `Reconcile`, then Pi-hole. When a domain edit passes a `candidate` list, it's only committed if Caddy accepts the config.
- **caddy.go**: renders the whole Caddyfile, POSTs it to Caddy's admin `/load`, and only then writes `/etc/caddy/Caddyfile` (keeping a `.bak`). It also holds the Pi-hole v6 DNS sync. The host Caddyfile is generated, so change `renderCaddy`, not the file. Sites under `caddy.publicDomain` (e.g. example.com) are rendered as `http://` sites without `tls internal`, because the VPS terminates TLS. They are also left out of Pi-hole.
- **relay.go / protocols.go**: the L4 TCP/UDP relay. It holds TCP clients and buffers UDP packets while the backend wakes. `Protocol` is the extension point (`raw`, `minecraft` with a fake status reply and a polite disconnect on login). `checkHealth` parses the `orch.health` specs.
- **api.go**: an stdlib `ServeMux` with method patterns. The `a(...)` wrapper enforces `X-Api-Token`. The UI is the single `ui/index.html`, embedded with `//go:embed`, so rebuild after you edit it. The separate wake handler (Caddy `handle_errors` → `127.0.0.1:3001/wake/<id>`) creates leases and serves the auto-refreshing 503 page.
- **common.go**: helpers (`errf` / `apiError` for HTTP status errors, `writeJSON`, `parseDur`), plus the ring-buffered JSON `Logger` that feeds `/api/logs` and SSE `/api/events`.

Conventions:
- Methods with the `...Locked` suffix assume `o.mu` is held.
- Times are `int64` Unix ms (`nowMs()`).
- Leases are idempotent by `Key` (`http:<svc>`, `relay:tcp:25565`, `local:...`). Use `ensureLeaseLocked` to extend a lease rather than create duplicates. `local:` leases are dropped when a machine goes offline, and they never trigger a wake.
- Service IDs are `<machine>.<name>`.

## Deploy specifics

- The root `docker-compose.yml` runs the Pi's orchestrator + agent but keeps its files in `deploy/pi/`. The root `.env` is a symlink to `deploy/pi/.env`.
- `deploy/pi/config.json`, `.env` and `ssh/` hold secrets and are gitignored. `config.example.json` and the `.env.example` files are the public templates: keep them in sync when you add config keys.
- `deploy/pi/data/` (state.json, orchestrator.log) is live runtime data and gitignored. It contains LAN IPs, domains and usernames, so never commit it.
- The repo is meant to be public: keep personal hostnames, IPs, MACs and domains out of code, comments and docs (use `example.com`, `192.168.1.x`). `caddy.ssoSuffix` / `caddy.tokenEnv` exist so nothing is hardcoded to this setup.
- Both containers use `network_mode: host` (for WoL broadcast, the Caddy admin API at 127.0.0.1:2019 and the relay ports). The agent on sleepable machines needs `pid: host` + `privileged` so it can `nsenter` and power off the host.
