# API

Every endpoint except the agent endpoint needs the `X-Api-Token` header (`apiToken` from the config).
Request and response bodies are JSON. Times are Unix milliseconds. Errors look like `{"error": "..."}`.

```bash
export ORCH=http://pi.local:3000 TOKEN=...
curl -s -H "X-Api-Token: $TOKEN" $ORCH/api/overview | jq
```

## Machines and leases

| Method | Path | |
|---|---|---|
| `GET` | `/api/machines` | All machines with status, leases, agent info, usage and history. |
| `GET` | `/api/machines/:id` | One machine. |
| `POST` | `/api/machines/:id/wake` | Send WoL (or the `wake` command) now. Creates no lease. |
| `POST` | `/api/machines/:id/sleep[?force=1]` | Request sleep. `409` while held, unless `force=1`, which deletes its leases first. Returns `{"via":"agent"\|"command"}`. |
| `GET` | `/api/leases` | All leases. |
| `POST` | `/api/machines/:id/leases` | Create a lease. Body: `{"owner": "backup", "durationMs": 3600000, "key": "backup-nightly", "service": "<id>"}`, all optional. With `key`, an existing lease with the same key is renewed (`200`) instead of creating a new one (`201`). `durationMs` is 10 s to 24 h, default 1 h. |
| `POST` | `/api/leases/:id/renew` | Body: `{"durationMs": ...}`. |
| `DELETE` | `/api/leases/:id` | Release a lease (`204`). |

### Example: keep a NAS awake during a backup

```bash
LEASE=$(curl -s -X POST -H "X-Api-Token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"owner":"restic","key":"backup","durationMs":7200000}' $ORCH/api/machines/nas/leases | jq -r .id)

until ssh nas true 2>/dev/null; do sleep 5; done   # wait for it to boot
restic backup ...

curl -s -X DELETE -H "X-Api-Token: $TOKEN" $ORCH/api/leases/$LEASE
```

## Services

| Method | Path | |
|---|---|---|
| `GET` | `/api/services` | Every known service: labels parsed into routes, running/ready/desired state, usage, leases. |
| `POST` | `/api/services/:id/start` | Lease the service (`ui:<id>`, default 1 h). Body `{"durationMs": ...}` is optional. |
| `POST` | `/api/services/:id/stop` | Delete the service's leases (only `ondemand`). Traffic-based activity is ignored for a minute. |
| `GET` | `/api/services/:id/logs` | Last 200 log lines. The first call asks the agent for them, so poll for a second or two. |

## Domains and routing

Manual domains use the same format as the old registrar:

```json
{ "domain": "nas.home", "ip": "192.168.1.20", "port": 5000,
  "ignore_tls": true, "auth": false, "token": false, "wake_on_lan": false, "mac": "" }
```

| Method | Path | |
|---|---|---|
| `GET` | `/api/domains` | Manual domains. |
| `PUT` | `/api/domains` | Replace the whole list. |
| `PUT` | `/api/domains/:name` | Create or replace one (a rename works by changing `domain` in the body). |
| `DELETE` | `/api/domains/:name` | Remove one. |
| `PUT` | `/api/overrides/:domain` | Override a label site: `{"auth": "sso\|token\|sso+token\|none"}` and/or `{"disabled": true}`. `{}` removes the override. |
| `GET` | `/api/sites` | Every rendered site (manual + label) with upstream, auth, wake target and conflicts. |
| `GET` | `/api/caddyfile` | The generated Caddyfile (text). |
| `POST` | `/api/sync` | Force a full Caddy + Pi-hole push. |

Domain changes are only committed if Caddy accepts the resulting config. Otherwise you get a `400` with
Caddy's error, and nothing changes.

A manual domain whose `ip` is a sleepable machine's address automatically gets the wake fallback.

## Status and logs

| Method | Path | |
|---|---|---|
| `GET` | `/api/overview` | Everything the UI needs in one call: machines, services, leases, relay, sites. |
| `GET` | `/api/relay` | Relay routes with open/active connections, totals and bytes. |
| `GET` | `/api/logs?limit=100` | Recent log events (max 2000). |
| `GET` | `/api/events` | Server-sent events, one JSON log event per message. `?token=` is accepted because `EventSource` can't set headers. |

```bash
curl -N "$ORCH/api/events?token=$TOKEN"
```

Useful events: `lease_created`, `lease_expired`, `wake_requested`, `machine_online`,
`machine_boot_latency`, `service_ready` (with `wakeLatencyMs`), `shutdown_requested`, `sleep_refused`,
`caddy_applied`, `pihole_synced`, `service_label_error`, `relay_port_conflict`.

## Agent endpoint

`POST /api/agent/report?wait=<ms>` with `X-Machine-Id` and `X-Agent-Token`. This is internal, used only by
`orchd agent`. See [how it works](how-it-works.md#agent-protocol).
