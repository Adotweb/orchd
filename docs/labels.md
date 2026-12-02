# Labels

Services are described with `orch.*` labels on their containers, in each service's own `docker-compose.yml`.
The compose file stays the single source of truth. The orchestrator caches what it has seen, so routing and
waking keep working while the machine is off.

The agent starts and stops **existing** containers. Run `docker compose up -d` (or `docker compose create`)
once so they exist, and again after you change labels. A label error is logged as `service_label_error`, and that
container is skipped until it's fixed.

## Reference

### Core

| Label | Default | Meaning |
|---|---|---|
| `orch.enable=true` | | **Required.** The agent ignores every container without it. |
| `orch.name=minecraft` | compose service name | Service name. The service ID becomes `<machine>.<name>`. |
| `orch.mode=…` | `always` | `always`: runs whenever the machine is up, but doesn't keep it up. `ondemand`: runs only while leased. `pinned`: runs and keeps the machine awake. |
| `orch.idle=15m` | `15m` | How long one burst of traffic or activity keeps the service leased. Go durations or plain ms. |
| `orch.stopTimeout=30s` | `30s` | Grace period for `docker stop`. |

### HTTP (Caddy)

| Label | Default | Meaning |
|---|---|---|
| `orch.http.domain=a.home,b.home` | | One Caddy site per domain, proxied to `<machine address>:<orch.http.port>`. |
| `orch.http.port=8000` | | The **published host port** (not the container port). Required with a domain. |
| `orch.http.auth=sso\|token\|none` | `sso` under `caddy.ssoSuffix` (`*.auth.home`), else `none` | `sso`: tinyauth forward-auth. `token`: requires `Authorization: Bearer $HOMELAB_API_TOKEN` (env var set in Caddy's environment, name configurable via `caddy.tokenEnv`). |
| `orch.http.insecure=true` | `false` | The backend speaks HTTPS with a self-signed cert. |
| `orch.public=…` | | Also serve the service on `caddy.publicDomain`. See [Public sites](#public-sites). |

### L4 relay (TCP / UDP)

`<name>` is a free-form route name, so one service can have several routes.

| Label | Default | Meaning |
|---|---|---|
| `orch.l4.<name>=tcp:25565[:25566]` | | Listen on port 25565 on the orchestrator host and forward to the machine's port 25566 (default: the same port). `udp:` works the same way. |
| `orch.l4.<name>.protocol=minecraft` | `raw` | `raw`, or `minecraft` (fake status while asleep, wake on login). |
| `orch.l4.<name>.hold=90s` | `90s` | How long a raw TCP client is held open while the backend boots. |

### Readiness

| Label | Meaning |
|---|---|
| `orch.health=tcp:PORT` | TCP connect succeeds. |
| `orch.health=http:PORT/path` | HTTP GET returns a status below 500. |
| `orch.health=minecraft:PORT` | A Minecraft status ping succeeds. |
| `orch.health=udp:PORT:SENDHEX:EXPECTHEX` | Sends the bytes, expects a reply that contains the expected bytes. |
| `orch.health=delay:30s` | Ready this long after the container started. |
| `orch.health=none` | Ready as soon as it runs. |

The default is derived from the routes: `minecraft:` for a Minecraft relay, otherwise `tcp:` on the first TCP
relay backend, then `tcp:` on the HTTP port, `delay:15s` for UDP-only services, and `none` otherwise.

Ports in health specs are on the machine's address (published host ports).

### Activity (what counts as "in use")

| Label | Default | Meaning |
|---|---|---|
| `orch.activity=net,cpu,mem,relay\|none` | `relay` with L4 routes, else `net` | Comma list of metrics. Any one above its threshold renews the `activity:` lease. |
| `orch.activity.bytes=16384` | `16384` | `net`: received bytes **per minute** that count as use. |
| `orch.activity.cpu=20` | `20` | `cpu`: percent of one core. |
| `orch.activity.mem=2048` | | `mem`: MiB of memory in use (no page cache). Required when `mem` is listed. |

Metrics are averaged over the last minute, so health checks and short polling bursts don't keep a service
alive. Activity is ignored during a service's first minute (start-up work) and for a minute after a
manual stop from the UI. `relay` means open TCP connections or UDP packets in the last 30 s.

> `network_mode: host` containers report no network stats. Use `relay`, `cpu` or `none` for them.

## Public sites

With `"caddy": {"publicDomain": "example.com"}` in the orchestrator config, `orch.public` adds copies of the
service's first HTTP route under that domain:

| Value | Adds |
|---|---|
| `true` | `<first label of the first orch.http.domain>.example.com`, so `wiki.home` gets `wiki.example.com` |
| `@` or `example.com` | the bare `example.com` |
| `blog` | `blog.example.com` |
| `blog.example.com` | as is |
| `true,@` | comma lists combine |

Every site under the public domain (from `orch.public`, a plain `orch.http.domain: x.example.com`, or a manual
domain) is rendered as a plain `http://` site, without `tls internal` and without the HTTPS redirect. The idea
is that a VPS in front (for example over Tailscale/WireGuard) terminates TLS with real certificates and
proxies to port 80 on the orchestrator host. These names are also kept out of Pi-hole, so LAN clients go
through the VPS too and get the real certificate.

SSO via tinyauth is usually set up for the local domain only, so a public copy of an SSO site keeps `sso` and
may be unreachable. Change it with an override: `PUT /api/overrides/<domain>` with `{"auth":"none"}`, or the
Auth column in the Domains tab. The full picture, including the VPS side, is in
[Auth and public sites](auth-and-public-sites.md).

## Examples

### HTTP app that wakes on the first request

```yaml
  paperless:
    image: ghcr.io/paperless-ngx/paperless-ngx
    ports: ["8000:8000"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.http.domain: paperless.home
      orch.http.port: "8000"
```

### Behind SSO, also on the public domain

```yaml
  wiki:
    ports: ["3000:3000"]
    labels:
      orch.enable: "true"
      orch.http.domain: wiki.auth.home     # sso by default
      orch.http.port: "3000"
      orch.public: "true"                  # also http://wiki.example.com (then set its auth to none)
```

### Minecraft (Java)

```yaml
  minecraft:
    image: itzg/minecraft-server
    ports: ["25565:25565"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.idle: 15m
      orch.l4.game: tcp:25565
      orch.l4.game.protocol: minecraft     # "Sleeping" status in the server list, logins wake it
```

### UDP game server (Palworld)

```yaml
  palworld:
    ports: ["8211:8211/udp"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.l4.game: udp:8211
      orch.health: delay:60s               # tune to the real boot time
```

### GPU inference kept alive by CPU/GPU work, not just traffic

```yaml
  llama:
    ports: ["8080:8080"]
    labels:
      orch.enable: "true"
      orch.mode: ondemand
      orch.idle: 30m
      orch.http.domain: llama.home
      orch.http.port: "8080"
      orch.health: http:8080/health
      orch.activity: net,cpu               # long generations with little traffic still count
```

### A service that must keep its machine on

```yaml
  homeassistant:
    labels:
      orch.enable: "true"
      orch.mode: pinned
```

### Routing only, on the always-on host

On a machine with `alwaysOn: true`, `always` services get a plain Caddy site with no wake fallback:

```yaml
  forgejo:
    ports: ["127.0.0.1:3245:3000"]
    labels:
      orch.enable: "true"
      orch.http.domain: git.home
      orch.http.port: "3245"
      orch.activity: none
```
