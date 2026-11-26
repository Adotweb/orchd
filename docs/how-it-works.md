# How it works

orchd is one binary with two modes:

* **`orchd orchestrator`** runs on the always-on host. It holds leases, decides power state, sends
  Wake-on-LAN, renders Caddy and Pi-hole config, serves the wake page, runs the L4 relay, and serves the UI and API.
* **`orchd agent`** runs on every machine, including the orchestrator host. It reports labelled containers,
  their usage and local activity, and converges containers to the desired state it gets back.

## Leases

A **lease** is a reason for a machine (and optionally one service) to be awake until `expiresAt`. Every
source uses an idempotent **key**, so repeated signals extend one lease instead of creating duplicates:

| Key | Created by | Length |
|---|---|---|
| `http:<service>` | the wake page, when Caddy can't reach a backend | `orch.idle` |
| `http:d.<domain>` | the wake page, for a manual domain on a sleepable machine | 10 min |
| `relay:tcp:25565` | a relay connection or UDP traffic | `orch.idle` |
| `activity:<service>` | the service's usage crossing its thresholds | `orch.idle` |
| `ui:<service>` | the Start button in the UI | 1 h |
| `local:session:alice@pts/0` | agent providers (sessions, procs, gpu, hold file) | 45 s, renewed every report |
| anything you like | `POST /api/machines/:id/leases` | `durationMs` (10 s to 24 h) |

A machine is **held** while it has any lease or any `pinned` service. An `ondemand` service **runs** while
it has a lease of its own.

`local:` leases describe a machine that is already running. They're dropped when the machine goes offline
(you shut it down at the desk, so that's fine) and never wake an offline machine.

## The power state machine

Every 5 s (and right away on a new lease) the orchestrator probes each machine and decides:

```
           held & offline                      unheld & online for idleMs
 offline ─────────────────▶ starting      online ──────────────────────────▶ stopping
    ▲      one WoL, then          │          ▲      SleepPending → agent         │
    │      120 s of silence       │          │      or shutdown command          │
    └─────────────────────────────┴──────────┴──────────────────────────────────┘
```

* **Waking** sends one WoL burst, then stays quiet for 120 s. Magic packets that arrive while the NIC hands
  over from standby to the driver can leave some NICs (Intel e1000e) stuck at a 10 Mbps standby link, so one
  well-timed wake beats spamming.
* A machine is **online** when its probe succeeds or its agent reported in the last 20 s.
* `alwaysOn` machines are never put to sleep.

## Fenced sleep

Shutting a machine down while someone starts using it would be the worst failure, so sleep has two fences:

1. Once a machine has been idle for `idleMs`, the orchestrator only sets `SleepPending`. `sleep: true` is
   sent **inside an agent report response**, and only if no lease exists at the moment that response is computed.
   A lease that arrives a millisecond earlier cancels it.
2. The agent then **re-checks its local providers** (sessions, processes, GPU, hold file) and refuses
   (`sleep_refused`) if anything turned up since its last report. Only then does it run `SLEEP_COMMAND`.

If no agent has reported in 20 s, the orchestrator falls back to the machine's `shutdown` command (e.g. SSH).

## Agent protocol

```
agent ── POST /api/agent/report?wait=5000 ──▶ orchestrator
         { services: [...labels, running, rx/tx/cpu/mem],
           local: [...], host: {...}, events: [...] }
      ◀── { services: { "llama": "running" }, sleep: false, wantLogs: [] }
```

* The orchestrator holds the response (long-poll) until the desired state changes or `wait` passes. Every
  lease change wakes all waiting polls, so a new lease reaches the agent within milliseconds.
* The only commands are **service running/stopped**, **send logs** and **sleep**. Nothing executable
  crosses the wire, and the agent only touches containers labelled `orch.enable=true` on its own host.
* Agents authenticate with `X-Machine-Id` and a per-machine `X-Agent-Token`.
* If Docker can't list containers (e.g. while shutting down), or returns an empty list for a machine that had
  services, the cached services and routes are kept, so the machine can still be woken later.

## HTTP wake

```
browser ─▶ Caddy ─▶ 192.168.1.50:8080   (machine asleep: connection refused or timeout → 502/504)
                └ handle_errors 502/503/504 ─▶ rewrite /wake/<service> ─▶ orchd 127.0.0.1:3001
                                                 creates lease http:<service>, returns a 503
                                                 page that refreshes every 3 s
```

Once the service is up and healthy, Caddy's proxy succeeds and the refresh shows the real app. The wake
listener is separate from the API and bound to loopback, so only Caddy can trigger wakes.

orchd only creates the lease while there's something to start (the machine is off, the service is stopped, or it
started less than 5 minutes ago). If the machine is up and the backend still fails, the page says so and the lease
is not extended. A broken service can't keep a machine awake forever.

## L4 relay

The relay listens on the orchestrator host for every `orch.l4.*` route and static `relays[]` entry.

* **TCP raw:** the connection is accepted and held for up to `hold` (default 90 s) until the health check
  passes, then spliced to the backend. Open connections renew the lease.
* **UDP:** each client gets a session. Up to 32 packets are buffered while the backend wakes and replayed
  once it's ready. Replies are mapped back per session. A packet in the last 30 s counts as activity.
* **Minecraft:** the relay parses the handshake. Status pings get a fake response ("Sleeping - join to
  wake it up", or "Starting up..." while waking) without creating a lease. A login creates the lease and gets
  a polite disconnect: "The server is starting. Please try again in about a minute." Once the server is
  ready, everything is spliced through untouched.

Protocols implement a small interface (`Peek` the start of a connection, decide what to do while
`Waiting`), so adding another game is a self-contained change in `protocols.go`.

## Routing

On every relevant change (labels, manual domains, overrides) orchd recomputes:

1. **Caddy sites** from labels and manual domains. On a conflict the manual domain wins and gets an
   "also claimed by <service>" note in the UI. Overrides can disable a site or change its auth. Caddy must accept the config
   before it's saved.
2. **Relay listeners** are opened and closed to match the routes.
3. **Pi-hole records**: every enabled, non-public site name points to `pihole.proxyIp`.

Changes are debounced (500 ms) and only pushed when the rendered output actually differs.

## Persistence

`data/state.json` holds leases, manual domains, overrides and the last known services (so routes survive a
restart while machines are asleep). It's written atomically, debounced. `data/orchestrator.log` is
newline-delimited JSON. The last 2000 events are also kept in memory for `/api/logs` and the SSE stream.

## Code map

| File | What |
|---|---|
| `main.go` | Subcommand dispatch |
| `orch.go` | Config, model, persistence, the 5 s reconcile tick, power decisions, agent report ingest |
| `services.go` | Label parsing, site and relay route derivation, applying routes |
| `caddy.go` | Caddyfile rendering, Caddy admin `/load`, Pi-hole v6 sync |
| `relay.go` | TCP/UDP relay |
| `protocols.go` | Relay protocols (raw, Minecraft) and health checks |
| `api.go` | REST API, SSE, agent endpoint, wake page |
| `agent.go` | The agent: Docker client, providers, sleep |
| `common.go` | Helpers and the ring-buffered JSON logger |
| `ui/index.html` | The embedded web UI |
