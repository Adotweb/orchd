# orchd

**Wake-on-demand for your home lab.** Your always-on Raspberry Pi answers every request. Your power-hungry
machines sleep until someone actually needs them, and go back to sleep when nobody does.

orchd is one small Go binary (stdlib only, ~7 MB static, one Docker image) that ties together
**Caddy**, **Pi-hole**, **Wake-on-LAN** and **Docker**. You describe services with labels in their own
`docker-compose.yml`. orchd does the routing, DNS, waking, starting, stopping and sleeping.

```
                 ┌───────────────────────── Pi (always on) ─────────────────────────┐
  browser ──▶ Caddy ──▶ backend ──(502/503/504)──▶ orchd wake page ──┐              │
  game client ─────────▶ orchd relay (tcp/udp, any port) ────────────┤ lease        │
                 │       orchd UI / API :3000                        ▼              │
                 │       leases ─▶ WoL / fenced sleep        desired state          │
                 └──────────────────────────────────────────────────┬───────────────┘
                                         long-poll report  ▲         │ "paperless: running"
                                                           │         ▼ "sleep now"
                     workstation / GPU box:  orchd agent ── docker.sock (orch.* labels)
                                             └ local leases: ssh/desktop sessions, screen/tmux, GPU jobs, hold file
```

## Why

A home lab tends to grow into a mix of two kinds of hardware:

* a tiny, always-on box (a Raspberry Pi, a NUC) that runs DNS, the reverse proxy and lightweight services, and
* one or two big machines (a workstation, a GPU server, an old gaming PC) that run the heavy stuff:
  LLMs, game servers, Paperless, Immich, Jellyfin transcoding...

Keeping the big machines on 24/7 costs real money and noise. Switching them on and off by hand means services
are "down" whenever you forget. orchd makes the big machines behave as if they were always on:
**open the URL or join the game and the machine wakes up. Stop using it and it powers off.**

## Features

**Wake on demand, on any protocol**
* **HTTP:** when a backend is down, Caddy hands the request to orchd, which wakes the machine, starts the
  container and shows a self-refreshing "Starting…" page that turns into your app once it's ready.
* **TCP:** an L4 relay on the Pi accepts the connection and *holds* it while the machine boots, then splices
  it through. The client just sees a slow connect.
* **UDP:** packets are buffered per client and replayed once the backend is up (game servers, voice).
* **Minecraft-aware:** server-list pings get a fake *"Sleeping - join to wake it up"* MOTD without waking
  anything. Only a real login starts the server.

**Smart, safe sleep**
* **Lease-based:** every reason to stay awake (HTTP traffic, relay connections, a UI click, an API client) is
  a keyed lease with an expiry. Repeated signals extend one lease and never pile up duplicates.
* **Activity detection:** a service stays leased while it's actually used: network rx, CPU, memory or open
  relay connections, averaged over a minute so health checks and polling don't count.
* **Local leases:** the agent keeps a machine awake while someone is logged in (SSH/console/desktop),
  a `screen`/`tmux` session or GPU job runs, or a hold file exists.
* **Fenced shutdown:** the machine is only told to sleep in a response computed while no lease exists,
  and the agent re-checks its local activity before powering off. It never pulls the plug on a session.

**Zero-config routing**
* **Labels are the source of truth:** `orch.http.domain`, `orch.l4.*` and friends live on the containers.
  orchd generates the **Caddyfile** (validated by Caddy before it's saved) and the **Pi-hole** local DNS records.
* **Remembers offline services:** routes for a sleeping machine stay live, so the first request can wake it.
* **SSO and tokens:** put a site behind tinyauth forward-auth or a bearer token with one label.
* **Public sites:** expose a service on your real domain behind a TLS-terminating VPS with `orch.public=true`.
* **Manual domains:** route to things that aren't containers (a NAS, a router UI) from the UI or the API.

**Pleasant to run**
* **Web UI** (embedded, single file): machines with live CPU/mem/network graphs, services, leases, domains,
  relay stats and a live log stream, plus wake/sleep/start/stop buttons.
* **REST API + SSE** for scripts and dashboards. Grab a lease before a backup job, release it after.
* **Secure by design:** nothing executable crosses the network. The orchestrator can only say "service X
  running/stopped" and "sleep now". The agent only touches containers labelled `orch.enable=true`.
* **Fast:** agents long-poll, so a new lease reaches them in milliseconds, not a poll interval later.

## Use cases

| You want… | orchd gives you |
|---|---|
| A **local LLM** (llama.cpp, Ollama, Open WebUI) on a GPU box that's off when you're not chatting | Open `llama.home`, wait ~30 s, chat. The box sleeps 15 min after the last request. |
| A **Minecraft / Palworld / Valheim** server friends can join any time | The server list shows "Sleeping - join to wake it up". Joining boots the PC and the server. It shuts down when the last player leaves. |
| **Paperless, Immich, Jellyfin** on a beefy machine without 24/7 power draw | First page load wakes it. Activity on the container keeps it up while you browse. |
| **Nightly backups** to a NAS that's normally off | `POST /api/machines/nas/leases` with a key from your backup script, `DELETE` when done. |
| A **workstation** that never shuts down while you're SSH'd in or have a tmux session running | Local leases from the agent's `utmp` and `procs` providers. |
| A **render or training job** that must not be interrupted | The `gpu` provider holds the machine while CUDA processes run. Or just `touch /run/orch.hold`. |
| One place to manage **all your `*.home` domains** | Caddy sites and Pi-hole records generated from labels plus manual entries, with SSO in one label. |

## Example: an on-demand LLM on a sleeping GPU box

Your Pi runs orchd, Caddy and Pi-hole. Your GPU box `goliath` is usually off.

**1. Tell the orchestrator about the machine** (`config.json` on the Pi):

```json
{
  "machines": [
    { "id": "goliath", "address": "192.168.1.50", "mac": "AA:BB:CC:DD:EE:FF",
      "broadcast": "192.168.1.255:9", "idleMs": 900000, "probe": { "host": "192.168.1.50", "port": 22 } }
  ],
  "agentTokens": { "goliath": "a-long-random-token" }
}
```

**2. Run the agent on `goliath`** (`deploy/agent/docker-compose.yml` with `MACHINE_ID=goliath`).

**3. Label the service** in goliath's own compose file:

```yaml
services:
  llama:
    image: ghcr.io/ggml-org/llama.cpp:server-cuda
    ports: ["8080:8080"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand          # only runs while someone uses it
      orch.idle: 15m               # stay up 15 min after the last request
      orch.http.domain: llama.home
      orch.http.port: "8080"
      orch.health: http:8080/health
```

`docker compose up -d` once so the container exists. That's it. Now:

1. You open `https://llama.home`. Pi-hole resolves it to the Pi, and Caddy's proxy to goliath fails.
2. Caddy hands the request to orchd's wake page. orchd creates a lease `http:goliath.llama` and sends a
   Wake-on-LAN packet. You see *"Starting llama… Waking the machine"*.
3. goliath boots (~30 s), its agent connects, gets `llama: running` back immediately and starts the container.
4. The health check passes, the page refreshes, and you're chatting.
5. While you use it, network activity keeps renewing the lease. 15 minutes after your last request the lease
   expires, orchd stops the container, and once goliath is idle the agent powers it off. It doesn't do this
   if you're still SSH'd in.

On the author's home lab, a cold machine takes ~33 s to boot and the service answers ~35 s after the first
request.

## Quick start

You need an always-on Linux host with Docker and [Caddy](https://caddyserver.com) installed on the host.
[Pi-hole](https://pi-hole.net) v6 and [tinyauth](https://github.com/steveiliop56/tinyauth) are optional.

```bash
git clone <this repo> orchd && cd orchd

# Orchestrator + local agent on the always-on host
cp deploy/pi/config.example.json deploy/pi/config.json   # machines, tokens, Caddy, Pi-hole
cp deploy/pi/.env.example deploy/pi/.env && ln -s deploy/pi/.env .env
mkdir -p deploy/pi/data
docker compose up -d --build
# UI: http://<host>:3000 (paste your apiToken)

# On every machine that should sleep
cd deploy/agent && cp .env.example .env    # ORCH_URL, MACHINE_ID, AGENT_TOKEN
docker compose up -d --build
```

Then add `orch.*` labels to your services and `docker compose up -d` them. The full walkthrough
(Caddy setup, WoL prerequisites, BIOS settings, multi-arch images) is in [docs/deployment.md](docs/deployment.md).

## Documentation

| | |
|---|---|
| [Labels](docs/labels.md) | Every `orch.*` label, with examples for HTTP, TCP, UDP and Minecraft |
| [Auth and public sites](docs/auth-and-public-sites.md) | SSO, bearer tokens, overrides, public domains behind a VPS, orchd's own tokens |
| [Configuration](docs/configuration.md) | `config.json` for the orchestrator, environment variables for the agent |
| [How it works](docs/how-it-works.md) | Leases, the power state machine, fenced sleep, the relay, the wake page |
| [API](docs/api.md) | REST endpoints, SSE events, agent protocol |
| [Deployment](docs/deployment.md) | Installation, Caddy/Pi-hole/WoL prerequisites, upgrading, migrating |

## Building

```bash
go build ./... && go vet ./... && go test ./...
go run . version
docker build -t orchd:latest .
docker buildx build --platform linux/arm64,linux/amd64 -t <registry>/orchd:latest --push .
```

## Status and limitations

orchd runs a real home lab every day: a Raspberry Pi orchestrating two Linux machines that sleep, with
Caddy, Pi-hole and tinyauth. It's a personal project, so expect sharp edges:

* Linux only for agents (it reads `/proc`, utmp and systemd-logind sessions). The utmp parser assumes glibc's
  64-bit layout (x86_64 / aarch64).
* `net` activity needs container network stats, which `network_mode: host` containers don't have. Use
  `orch.activity=relay`, `cpu` or `none` for those.
* Manual domains on a sleepable machine get a lease per wake-page hit, but no traffic-based extension
  (there is no container to measure). Use labels for that.
* The SSO snippet targets tinyauth's `/api/auth/caddy` forward-auth endpoint.
