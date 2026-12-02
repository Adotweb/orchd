# Auth and public sites

This page covers who can reach what:

* **Site auth:** how a Caddy site is protected (`sso`, `token`, `sso+token`, `none`).
* **Public sites:** serving services on your real domain through a TLS-terminating proxy.
* **orchd's own auth:** the API token, agent tokens and the wake listener.

Everything here ends up in the generated Caddyfile (`GET /api/caddyfile` shows it).

## Site auth

Every site has one auth mode:

| Mode | Caddyfile | Effect |
|---|---|---|
| `none` | nothing | Open to anyone who can reach Caddy. |
| `sso` | `import sso` | tinyauth forward-auth. Unauthenticated users are sent to the tinyauth login. |
| `token` | `import token` | Requires `Authorization: Bearer <token>`, otherwise `401 Unauthorized`. Useful for scripts and APIs. |
| `sso+token` | both | Both checks must pass. |

orchd puts two snippets at the top of the Caddyfile:

```caddyfile
(sso) {
    forward_auth 127.0.0.1:3010 {            # caddy.tinyauth
        uri /api/auth/caddy
        copy_headers Remote-User Remote-Email Remote-Groups Remote-Name
    }
}

(token) {
    @badtoken not header Authorization "Bearer {env.HOMELAB_API_TOKEN}"   # caddy.tokenEnv
    respond @badtoken "Unauthorized" 401
}
```

The backend gets tinyauth's `Remote-User`, `Remote-Email`, `Remote-Groups` and `Remote-Name` headers. Apps that
support trusted header auth can log the user in from those.

### Where the mode comes from

The mode is decided in this order. The last one wins:

1. **Default by domain:** a domain ending in `caddy.ssoSuffix` (default `.auth.home`) gets `sso`. Every other domain gets
   `none`. So `wiki.auth.home` is behind SSO with no extra config, and `wiki.home` isn't.
2. **Label or manual domain:**
   * Label `orch.http.auth=sso|token|none` sets the mode for every `orch.http.domain` of the service, and also for
     its `orch.public` copies.
   * Manual domain fields: `"auth": true` forces `sso` and `"auth": false` forces `none`. Leave it out (`null`) to
     use the suffix default. `"token": true` adds the token check (`sso` → `sso+token`, `none` → `token`).
3. **Override:** `PUT /api/overrides/<domain>` with `{"auth": "sso|token|sso+token|none"}`, or the Auth column in the
   Domains tab. Overrides work per domain, so you can, for example, open a service's public copy and keep its local name
   behind SSO. `{"auth": ""}` keeps the mode from step 2. `{}` removes the override.

Labels can't express `sso+token`. Use an override or a manual domain for that.

### Setting up tinyauth (`sso`)

* Run [tinyauth](https://github.com/steveiliop56/tinyauth) and point `caddy.tinyauth` at it (default
  `127.0.0.1:3010`). orchd uses tinyauth's `/api/auth/caddy` forward-auth endpoint.
* Give tinyauth its own site so the login page is reachable. Usually that's a manual domain such as
  `auth.home → 127.0.0.1:3010` with `"auth": false`. Don't put it under `ssoSuffix`, or it would protect itself.
* tinyauth's cookie must be valid for every SSO site. Its app URL/cookie domain has to cover the SSO suffix, for
  example `auth.home` for `*.auth.home`. That's also why SSO normally only works for local domains: see
  [public sites](#auth-on-public-sites).

### Setting up the bearer token (`token`)

The token is read from **Caddy's** environment, not orchd's. With host Caddy under systemd:

```bash
sudo systemctl edit caddy
```

```ini
[Service]
Environment=HOMELAB_API_TOKEN=some-long-secret
```

```bash
sudo systemctl restart caddy
```

Use `caddy.tokenEnv` to choose a different variable name. If the variable is unset, Caddy compares against
`Bearer ` with nothing after it, so **every** request gets a 401. Call it like this:

```bash
curl -H "Authorization: Bearer $HOMELAB_API_TOKEN" https://api.home/...
```

All `token` sites share the same token.

### Auth and the wake page

Auth runs **before** the wake fallback. On a sleeping service:

* `sso`: an unauthenticated visitor is redirected to tinyauth and never reaches the backend, so no lease is created.
  The machine only wakes once someone has logged in.
* `token`: a request with a wrong token gets a `401`. Caddy's `handle_errors` doesn't fire for that, so nothing wakes.
* `none`: any request that reaches Caddy can wake the machine.

## Public sites

orchd can also serve services on a real domain (say `example.com`) that's reachable from the internet. It doesn't
handle certificates or open ports for that. The expected setup:

```
internet ──https──▶ VPS (real certs) ──http over Tailscale/WireGuard──▶ host Caddy :80 ──▶ service
```

### Configure

In the orchestrator config:

```json
"caddy": { "publicDomain": "example.com" }
```

The value is lowercased and leading or trailing dots are removed. Leave it empty to turn the feature off. Then
`orch.public=true` on a service fails to parse with
`orch.public is set but caddy.publicDomain is not configured on the orchestrator`.

### Which names count as public

A site is public when its domain **is** `publicDomain` or ends in `.publicDomain`. The source doesn't matter:

* `orch.public` on a service (the usual way, see below),
* a plain label like `orch.http.domain: blog.example.com`,
* a manual domain like `{"domain": "nas.example.com", ...}`.

### `orch.public`

`orch.public` adds extra names to the service's **first** HTTP route. They get the same port, auth and
`orch.http.insecure` setting. The service needs `orch.http.domain` and `orch.http.port`.

| Value | Adds |
|---|---|
| `true` | `<first label of the first orch.http.domain>.example.com`, so `wiki.auth.home` gets `wiki.example.com` |
| `@` or `example.com` | the bare `example.com` |
| `blog` | `blog.example.com` |
| `blog.example.com` | as is |
| `true,@,blog` | comma lists combine |
| `false`, `0`, `no`, `off`, empty | nothing |

A fully qualified name outside the public domain, such as `blog.other.org`, is rejected:
`orch.public: "blog.other.org" is not under example.com`. A name the service already has isn't added twice.

### How public sites are rendered

* **Caddy:** `http://<domain> { ... }`, with no `tls` line. The `http://` prefix also stops Caddy from adding its own
  HTTP→HTTPS redirect and requesting certificates. Auth snippets, `reverse_proxy` and the wake fallback work as usual.
* **Pi-hole:** public names are **not** written to Pi-hole. orchd also deletes records under the public domain that
  are left over from before the domain was public. LAN clients therefore resolve the name through public DNS, go
  through the VPS and get the real certificate. Don't add LAN overrides for them by hand, or browsers will hit the
  plain-HTTP site directly.

### The VPS side

Any reverse proxy that terminates TLS works. With Caddy on the VPS:

```caddyfile
example.com, *.example.com {
    tls { dns <provider> ... }        # or list names individually for HTTP-01
    reverse_proxy 100.64.0.10:80      # the orchestrator host's tunnel IP
}
```

Caddy keeps the `Host` header by default, which matters because the home Caddy routes by host. Public DNS for
`example.com` and its subdomains points at the VPS.

### Auth on public sites

* A public copy inherits the auth of the route it was copied from. `orch.http.domain: wiki.auth.home` with
  `orch.public: "true"` gives `wiki.example.com` the `sso` mode.
* tinyauth is usually set up for the local cookie domain only, so SSO on a public name tends to fail: redirect loops
  or a login that doesn't stick. Two ways to deal with it:
  * set the public copy to `none` (or `token`) with an override (`PUT /api/overrides/wiki.example.com` with
    `{"auth":"none"}`) and leave the app's own login in charge, or
  * set up tinyauth for the public domain as well and keep `sso`.
* **Wake from the internet:** a public site with `none` on a sleepable machine, or on an `ondemand` service, can be
  woken by any request from the internet, including crawlers and scanners. Keep such services behind `sso` or
  `token`, or accept that they will wake now and then.

### Example

```yaml
  wiki:
    ports: ["3000:3000"]
    labels:
      orch.enable: "true"
      orch.http.domain: wiki.auth.home     # LAN: https, sso (suffix default)
      orch.http.port: "3000"
      orch.public: "true,docs"             # http://wiki.example.com and http://docs.example.com, sso inherited
```

Then open the public names, because the app has its own login:

```bash
for d in wiki.example.com docs.example.com; do
  curl -X PUT -H "X-Api-Token: $ORCH_API_TOKEN" -d '{"auth":"none"}' http://127.0.0.1:3000/api/overrides/$d
done
```

## orchd's own auth

These protect orchd itself, not the sites it routes:

| What | How |
|---|---|
| UI and REST API (`listen`, default `127.0.0.1:3000`) | `X-Api-Token: <apiToken>` on every `/api/*` call. The SSE stream `/api/events` also accepts `?token=`, because `EventSource` can't set headers. `apiToken` comes from the config or the `ORCH_API_TOKEN` env var, which wins. orchd refuses to start without it, or with a value starting with `CHANGE_ME`. The UI asks for it once per browser tab (kept in `sessionStorage`, cleared with the ⎋ button). |
| Agents (`POST /api/agent/report`) | `X-Machine-Id` plus `X-Agent-Token`, which must match `agentTokens[<machine id>]`. Each machine has its own token, so one leaked token can't speak for another machine. |
| Wake listener (`wakeListen`, default `127.0.0.1:3001`) | **No auth.** Only Caddy's `handle_errors` should reach it. Keep it on loopback. Anyone who can reach it can create leases and wake machines. |

Tokens are compared in constant time. Generate them with `openssl rand -hex 24`.

If you expose the orchd UI through Caddy itself (for example as a manual domain `orchd.auth.home → 127.0.0.1:3000`),
SSO is an extra layer in front. The API token is still required.
