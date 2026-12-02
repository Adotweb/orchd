# Configuration

## Orchestrator: `config.json`

`orchd orchestrator -config /config/config.json`. A complete example is in
[`deploy/pi/config.example.json`](../deploy/pi/config.example.json). Durations ending in `Ms` are milliseconds.

### Top level

| Key | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:3000` | UI and API. Use `0.0.0.0:3000` so agents on other machines can reach it. |
| `wakeListen` | `127.0.0.1:3001` | Private wake-page listener. Only Caddy should reach it. Keep it on loopback. |
| `relayBind` | `0.0.0.0` | Address the L4 relay listens on. |
| `apiToken` | **required** | `X-Api-Token` for the UI and API. The `ORCH_API_TOKEN` env var overrides it. Values starting with `CHANGE_ME` are rejected. |
| `agentTokens` | `{}` | `machine id → token`. Each agent authenticates with its own token. |
| `dataDir` | `<config dir>/data` | `state.json` (leases, domains, overrides, cached services) and `orchestrator.log`. |
| `machines` | `[]` | See below. |
| `caddy` | | See below. |
| `pihole` | | See below. |
| `relays` | `[]` | Static L4 relays for things without labels. See below. |

### `machines[]`

| Key | Default | Meaning |
|---|---|---|
| `id` | **required** | Unique, used in service IDs (`<id>.<service>`), agent `MACHINE_ID` and the API. |
| `name` | `id` | Display name. |
| `alwaysOn` | `false` | Never shut down (the orchestrator host itself). `always` services on it get no wake fallback. |
| `idleMs` | `600000` | How long the machine must be unheld (no leases, no pinned services) before it's put to sleep. |
| `address` | `probe.host` | Where Caddy and the relay send traffic. |
| `mac` | | Wake-on-LAN target. |
| `broadcast` | `255.255.255.255:9` | WoL destination. Prefer your subnet's broadcast, e.g. `192.168.1.255:9`. |
| `probe` | port `22` | `{host, port}` for a TCP liveness probe. A machine counts as online if the probe succeeds **or** its agent reported in the last 20 s. |
| `wake` | | `{command, args}` to run instead of native WoL (e.g. an IPMI or smart-plug call). |
| `shutdown` | | `{command, args}`, only used when **no agent** is connected (e.g. `ssh … sudo systemctl poweroff`). Mount keys under `/ssh`. |

### `caddy`

orchd renders the **whole** Caddyfile, POSTs it to Caddy's admin API `/load`, and only writes it to disk once
Caddy has accepted it (keeping a `.bak`). If Caddy rejects a change, nothing is saved and the old config stays live.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Turn Caddy management on. |
| `admin` | `http://127.0.0.1:2019` | Caddy admin API. |
| `caddyfile` | | Path to write the accepted config to (e.g. `/etc/caddy/Caddyfile`, mounted into the container). |
| `tls` | `internal` | Emitted as `tls <value>` for every local site. `auto` means no `tls` line (Caddy's automatic HTTPS). |
| `tinyauth` | `127.0.0.1:3010` | `forward_auth` upstream for `auth=sso` sites. See [Auth and public sites](auth-and-public-sites.md). |
| `ssoSuffix` | `.auth.home` | Domains ending in this default to `auth=sso`. |
| `tokenEnv` | `HOMELAB_API_TOKEN` | Env var **in Caddy's environment** that holds the bearer token for `auth=token` sites. |
| `publicDomain` | | Serve this domain and its subdomains as plain `http://` sites behind a TLS-terminating proxy. See [Auth and public sites](auth-and-public-sites.md#public-sites). |
| `wakeUpstream` | `wakeListen` | Where Caddy reaches the wake page, if different. |
| `extra` | `:80` file server | Appended verbatim to the end of the Caddyfile. |
| `importDomains` | | Path to an old registrar `domains.json`, imported once when orchd has no domains yet. |

### `pihole`

Pi-hole v6 local DNS sync. It's enabled when `url` is set **and** the `PIHOLE_PASSWORD` env var is non-empty.
orchd replaces only the records it owns (names ending in `suffix`) and leaves everything else alone.

| Key | Default | Meaning |
|---|---|---|
| `url` | | Pi-hole web/API base URL. |
| `proxyIp` | | The IP every managed name points to (the Caddy host's LAN IP). |
| `suffix` | `.home` | Names orchd owns. |

### `relays[]`

Static L4 routes, for backends that aren't labelled containers (a NAS's SMB port, a VM).

| Key | Default | Meaning |
|---|---|---|
| `name` | | Display name. |
| `proto` | | `tcp` or `udp`. |
| `listen` | | Port on the orchestrator host. |
| `backend` | | `host:port`. |
| `machine` | | Machine to wake and keep awake. |
| `protocol` | `raw` | `raw` or `minecraft`. |
| `holdMs` | `90000` | How long a TCP client is held while the machine boots. |
| `idleMs` | `900000` | Lease length per burst of use. |

## Agent: environment variables

`orchd agent` is configured entirely through the environment. See
[`deploy/agent/docker-compose.yml`](../deploy/agent/docker-compose.yml) and its `.env.example`.

| Variable | Default | Meaning |
|---|---|---|
| `ORCH_URL` | `http://127.0.0.1:3000` | Orchestrator base URL. |
| `MACHINE_ID` | **required** | Must match a `machines[].id`. |
| `AGENT_TOKEN` | **required** | Must match `agentTokens[MACHINE_ID]`. |
| `AGENT_PROVIDERS` | `utmp` | Local activity providers (below). Empty means none. |
| `SLEEP_COMMAND` | `nsenter -t 1 -m -u -i -n -p -- systemctl poweroff` | Run when told to sleep (after re-checking the providers). Needs `pid: host` and `privileged`. |
| `AGENT_INTERVAL` | `5s` | Long-poll wait and report interval. |
| `DOCKER_SOCK` | `/var/run/docker.sock` | Docker Engine API socket. |
| `UTMP_PATH` | `/host/utmp` | Mount of the host's `/var/run/utmp`. |
| `SESSIONS_PATH` | `/host/run/systemd/sessions` | Mount of logind's session files. |
| `PROC_PATH` | `/proc` | The host's `/proc` (with `pid: host`). |

### Local activity providers

Each provider turns local state into `local:` leases that keep the machine awake. They're dropped as soon as the
machine goes offline and never trigger a wake.

| Provider | Holds the machine while… | Needs |
|---|---|---|
| `utmp` | someone is logged in (SSH, console, most desktops) | `/var/run/utmp:/host/utmp:ro` |
| `sessions` | any systemd-logind user session is active | `/run:/host/run:ro` |
| `desktop` | a graphical (Wayland/X11) session is active. A locked screen still counts. | `/run:/host/run:ro` |
| `procs=screen\|tmux` | a process with one of these names runs | `pid: host` |
| `gpu` | CUDA compute processes run (`nvidia-smi`) | NVIDIA container runtime |
| `file=/host/run/orch.hold` | the file exists (`sudo touch /run/orch.hold`) | `/run:/host/run:ro` |

Example: `AGENT_PROVIDERS=desktop,procs=screen|tmux,gpu,file=/host/run/orch.hold`
