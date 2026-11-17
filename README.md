# orchd

One Go binary (and one Docker image) that replaces the lease orchestrator, the registrar and the per-game
relay/leaser services:

```
                 ┌───────────────────────── Pi (always on) ─────────────────────────┐
  browser ──▶ Caddy ──▶ backend ──(502/503/504)──▶ orchd wake page ──┐              │
  game client ─────────▶ orchd relay (tcp/udp, any port) ────────────┤ lease        │
                 │       orchd UI / API :3000                        ▼              │
                 │       leases ─▶ WoL / fenced sleep        desired state          │
                 └──────────────────────────────────────────────────┬───────────────┘
                                         long-poll report  ▲         │ "paperless: running"
                                                           │         ▼ "sleep now"
                     hepheastus / goliath:  orchd agent ── docker.sock (orch.* labels)
                                            └ local leases: ssh/desktop sessions, screen/tmux, GPU jobs, hold file
```

* **Orchestrator** (`orchd orchestrator`, on the Pi): leases, Wake-on-LAN, idle shutdown, UI, Caddy + Pi-hole
  config, the wake page and the L4 relay.
* **Agent** (`orchd agent`, on every machine): reports labelled containers and local activity, and starts or
  stops containers to match the desired state it gets back. Nothing executable crosses the network. The
  orchestrator can only say "service X running/stopped" and "sleep now", and the agent only touches
  containers with `orch.enable=true` on its own host.

No external Go dependencies: just stdlib, a ~8 MB static binary.

## Labels

Put these on containers in the services' own `docker-compose.yml`. The compose file stays the single source of
truth, and the orchestrator caches what it has seen, so routing and waking still work while the machine is off.

| Label | Meaning |
|---|---|
| `orch.enable=true` | Required. The agent only looks at these containers. |
| `orch.name=minecraft` | Service name (default: compose service name). ID becomes `<machine>.<name>`. |
| `orch.mode=ondemand` | `always` (default): runs whenever the machine is up. `ondemand`: runs only while leased. `pinned`: runs and keeps the machine awake. |
| `orch.idle=15m` | How long traffic or activity keeps it leased. |
| `orch.http.domain=a.home,b.home` | Caddy sites → `machine-address:orch.http.port`. |
| `orch.http.port=8000` | Published host port. |
| `orch.http.auth=sso\|token\|none` | Default `sso` for `*.auth.home`, else `none`. |
| `orch.http.insecure=true` | Backend speaks self-signed HTTPS. |
| `orch.l4.<name>=tcp:25565[:25566]` | Relay port on the Pi `[:backend port]`. `udp:` works the same. |
| `orch.l4.<name>.protocol=minecraft` | `raw` (default) or `minecraft`. |
| `orch.l4.<name>.hold=90s` | How long raw TCP clients are held while the backend boots. |
| `orch.health=…` | Readiness: `tcp:PORT`, `http:PORT/path`, `minecraft:PORT`, `udp:PORT:SENDHEX:EXPECTHEX`, `delay:30s`, `none`. Default is derived from the routes. |
| `orch.activity=net\|relay\|none` | What counts as "in use". `net` = container rx bytes (default for HTTP), `relay` = open relay connections / recent UDP packets (default with L4 routes). |
| `orch.activity.bytes=16384` | rx bytes per minute that count as use (`net`). |
| `orch.stopTimeout=30s` | Grace period for `docker stop`. |

Examples:

```yaml
# hepheastus: Minecraft replaces mc-service.js entirely
  minecraft:
    image: itzg/minecraft-server
    ports: ["25565:25565"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.idle: 15m
      orch.l4.game: tcp:25565
      orch.l4.game.protocol: minecraft   # fake "sleeping" status, only logins wake it

# Palworld (UDP)
  palworld:
    ports: ["8211:8211/udp"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.l4.game: udp:8211
      orch.health: delay:60s             # tune to the real boot time

# Paperless: HTTP, wakes on first request, stays up while used
  paperless:
    ports: ["8000:8000"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.http.domain: paperless.home
      orch.http.port: "8000"

# goliath: llama.cpp, kept alive by its own traffic
  llama:
    ports: ["8080:8080"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.idle: 30m
      orch.http.domain: llama.home
      orch.http.port: "8080"
      orch.health: http:8080/health
```

The agent starts and stops existing containers. Run `docker compose up -d` (or `docker compose create`)
once so they exist, and again after changing a compose file.

## How a wake works

* **HTTP:** Caddy proxies as usual. When the backend fails (502/503/504), Caddy's `handle_errors` rewrites to
  `/wake/<id>` on the orchestrator's private wake listener (`127.0.0.1:3001`, not reachable via `orchestrator.home`).
  That creates a lease and returns a 503 page that refreshes every 3s until the service answers.
* **TCP raw:** the client is accepted and held (`hold`, default 90s) until the health check passes, then spliced.
* **UDP:** packets are buffered per client (32 max) and replayed once ready. Replies are mapped back per session.
* **Minecraft:** server-list pings get a "Sleeping - join to wake it up" status without waking anything. A login
  wakes the server and gets a polite disconnect ("starting, try again in a minute").
* The agent long-polls (`wait=5s`). A new lease reaches it in a few milliseconds, not one poll interval later.
  In tests: lease → `docker start` in 3 ms, relay overhead on top of the boot time ~200 ms.

## Leases and sleep

Every lease source uses idempotent keyed leases (`relay:tcp:25565`, `http:<svc>`, `activity:<svc>`,
`local:session:alim@pts/0`), so repeated signals extend one lease instead of piling up duplicates.

A machine sleeps after `idleMs` with **no leases and no pinned services**. With an agent connected, the
shutdown is fenced. The orchestrator only sends `sleep: true` inside a report response it computes while
no lease exists, and the agent re-checks its local providers before running `SLEEP_COMMAND`. Without a fresh
agent it falls back to the machine's `shutdown` command (the old SSH method).

Local providers (`AGENT_PROVIDERS`):

* `utmp`: logged-in users (SSH, console, most desktop sessions)
* `procs=screen|tmux`: any process with those names (needs `pid: host`)
* `gpu`: CUDA compute processes via `nvidia-smi` (needs the nvidia runtime)
* `file=/host/run/orch.hold`: `sudo touch /run/orch.hold` keeps the machine on until you delete it

## API

The v1 endpoints are unchanged, so existing clients keep working:
`GET /api/machines[/:id]`, `GET /api/leases`, `POST /api/machines/:id/leases`, `POST /api/leases/:id/renew`,
`DELETE /api/leases/:id`, `GET /api/logs`, all with `x-api-token`.

Additions:

* `POST /api/machines/:id/leases` accepts `"key"` (idempotent: the same key renews the existing lease, 200 instead of 201) and `"service"`.
* `POST /api/machines/:id/wake`, `POST /api/machines/:id/sleep[?force=1]`
* `GET /api/services`, `POST /api/services/:id/start|stop`, `GET /api/services/:id/logs`
* Registrar-compatible: `GET|PUT /api/domains`, `PUT|DELETE /api/domains/:name`, `POST /api/sync`
* `PUT /api/overrides/:domain` (`{"auth":"sso"}` / `{"disabled":true}` for label domains), `GET /api/sites`, `GET /api/caddyfile`
* `GET /api/relay`, `GET /api/overview`, `GET /api/events` (SSE, `?token=` allowed)
* `POST /api/agent/report?wait=ms`: agents only (`X-Machine-Id` + `X-Agent-Token`, one token per machine)

## Deploy

```bash
# build once per architecture (or buildx multi-arch and push to Forgejo's registry)
docker build -t orchd:latest .

# Pi
cd deploy/pi
cp config.example.json config.json   # set tokens; machines are pre-filled from the old config
mkdir -p data ssh                    # ssh/: keys + known_hosts, only for the fallback shutdown
docker compose up -d

# hepheastus / goliath
cd deploy/agent && cp .env.example .env && docker compose up -d
```

## Migrating from the Node setup

1. **Registrar:** stop it. `caddy.importDomains` imports its `domains.json` once on first start (or use
   Import in the Domains tab). Remove the import mount afterwards. Caddy no longer needs the `wake_on_lan`
   plugin: wake is handled by the orchestrator, so a stock Caddy build works. The `sso`/`token` snippets are kept.
2. **Orchestrator:** `state.json` from v1 loads as-is (same lease format). `wake: {command: "wakeonlan", args: [MAC]}`
   is handled natively, so `wakeonlan` isn't needed in the container. Prefer `"mac"` going forward.
3. **mc-service.js:** replace it with labels on the Minecraft container (example above) and delete it.
4. **Domains** that point at a sleepable machine's IP automatically get the wake fallback, WOL flag or not.

## Limitations / not yet verified

* Tested end to end in a sandbox with a simulated agent and a fake Docker Engine API (relay hold, UDP replay,
  Minecraft status/login, wake page, long-poll, fenced sleep, restart recovery). **Not yet run against a real
  Caddy, Docker daemon or Pi-hole.** If Caddy rejects the generated config, nothing is saved and the old config stays live.
* `net` activity needs container network stats. `network_mode: host` containers report none, so use
  `orch.activity=relay` or `none` for those.
* The utmp parser assumes glibc's 64-bit layout (x86_64 / aarch64).
* Manual domains on a sleepable machine get a 30 min lease per wake-page hit, but no traffic-based extension
  (there is no container to measure). Give them labels to get activity tracking.
