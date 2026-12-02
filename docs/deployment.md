# Deployment

## What you need

| | Required | Notes |
|---|---|---|
| An always-on Linux host with Docker | yes | Raspberry Pi 4/5, NUC, small VM. Runs the orchestrator. Must be on the same L2 network as the machines to wake (WoL broadcasts). |
| Machines to put to sleep, with Docker | yes | Linux, Wake-on-LAN capable. |
| [Caddy](https://caddyserver.com) on the always-on host | for HTTP | Installed on the host (not in a container), admin API on `127.0.0.1:2019`. A stock build is enough. |
| [Pi-hole](https://pi-hole.net) v6 | optional | For automatic `*.home` DNS records. |
| [tinyauth](https://github.com/steveiliop56/tinyauth) | optional | For `auth=sso` sites. |

## 1. Prepare the machines for Wake-on-LAN

On every machine that should sleep:

1. Enable **Wake-on-LAN** (sometimes "Power on by PCI-E") in the BIOS/UEFI. Disable "ErP" / "deep sleep" modes
   that cut power to the NIC.
2. Enable WoL on the NIC and make it persistent:
   ```bash
   sudo ethtool -s eno1 wol g                                    # test
   nmcli connection modify "Wired connection 1" 802-3-ethernet.wake-on-lan magic   # NetworkManager
   ```
   Or use a systemd `.link` file with `WakeOnLan=magic`.
3. Note its **MAC address** and give it a **static IP / DHCP reservation**.
4. Check that it works: power it off, then wake it from the always-on host with any WoL tool
   (`wakeonlan <MAC>`, `etherwake`). Once orchd runs, the **Wake** button in the UI does the same.

The default sleep command is `systemctl poweroff`. If your machine reliably wakes from suspend via WoL, set
`SLEEP_COMMAND=nsenter -t 1 -m -u -i -n -p -- systemctl suspend` for much faster wakes.

## 2. Prepare Caddy

orchd **owns the whole Caddyfile**. It renders every site, loads the result through the admin API and writes
it to `caddy.caddyfile`. Before you enable it:

* Move existing sites into orchd: as labels on their containers, or as manual domains (UI → Domains, or
  `PUT /api/domains`). Anything else (global options, odd sites) can go into `caddy.extra`.
* Don't disable the admin API (`admin off`).
* For `auth=token` sites, give Caddy the token in its environment, e.g. with `systemctl edit caddy`:
  ```ini
  [Service]
  Environment=HOMELAB_API_TOKEN=some-long-secret
  ```
  More on auth modes and tinyauth in [Auth and public sites](auth-and-public-sites.md).
* With `tls internal`, clients need to trust Caddy's local root CA
  (`/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt`).

## 3. Run the orchestrator

```bash
git clone <this repo> orchd && cd orchd
cp deploy/pi/config.example.json deploy/pi/config.json
cp deploy/pi/.env.example deploy/pi/.env
ln -s deploy/pi/.env .env
mkdir -p deploy/pi/data
```

Edit `deploy/pi/config.json` (see [configuration](configuration.md)):

* generate tokens with `openssl rand -hex 24` for `apiToken` and one per machine in `agentTokens`
* add your machines with `mac`, `address` and `broadcast`
* set `caddy.enabled`, `caddy.caddyfile` and `pihole` as needed

Put the always-on host's agent token in `deploy/pi/.env` as `PI_AGENT_TOKEN` (and `PIHOLE_PASSWORD` if
you use Pi-hole). If your host's machine id isn't `pi`, change `MACHINE_ID` in `docker-compose.yml`. Then:

```bash
docker compose up -d --build
docker logs -f orchd
```

Open `http://<host>:3000` and paste the API token. Both containers use `network_mode: host`, which they need for WoL
broadcasts, the Caddy admin API on loopback, and the relay ports.

## 4. Run an agent on every sleepable machine

```bash
git clone <this repo> orchd && cd orchd/deploy/agent
cp .env.example .env          # ORCH_URL, MACHINE_ID, AGENT_TOKEN, AGENT_PROVIDERS
docker compose up -d --build
```

The agent container uses `pid: host` and `privileged: true` so it can see host processes and `nsenter`
into PID 1 to power off the host. If you'd rather not grant that, leave `SLEEP_COMMAND` empty and configure an
SSH `shutdown` command on the orchestrator instead. You lose the second sleep fence that way.

For the `gpu` provider, uncomment the NVIDIA block in the compose file.

To avoid building on every machine, push a multi-arch image to a registry and replace `build:` with that `image:`:

```bash
docker buildx build --platform linux/arm64,linux/amd64 -t registry.example.com/orchd:latest --push .
```

## 5. Label your services

Add `orch.*` labels ([reference](labels.md)) and `docker compose up -d`. The service appears in the UI
within seconds. Its Caddy site and DNS record are created automatically.

## Checking it works

* **Machines tab:** every agent shows as connected, with a version and live graphs.
* `GET /api/caddyfile` shows the rendered config, and `caddy_applied` appears in the logs.
* Put a machine to sleep from the UI, then open one of its `ondemand` sites. You should see the wake page, a
  `wake_requested` log, then `machine_online`, `service_ready` and the app.

## Upgrading

```bash
git pull && docker compose up -d --build     # on the orchestrator host and each agent machine
```

State (leases, domains, overrides, cached services) is in `deploy/pi/data/state.json` and survives restarts.
Upgrade the orchestrator and the agents together.

## Troubleshooting

| Symptom | Look at |
|---|---|
| Machine never wakes | WoL in BIOS/NIC (`ethtool <if> \| grep Wake-on` should say `g`), `broadcast` address, the orchestrator must use host networking. |
| Machine wakes but drops back to 10 Mbps / no link | Known e1000e quirk with repeated magic packets. orchd sends one burst per 120 s for this reason. |
| Machine never sleeps | The Machines tab lists its leases. Look for `local:` leases (a forgotten SSH or tmux session) and `pinned` services. |
| `sleep_refused` in logs | The agent found local activity at the last moment. That's working as intended. |
| Wake page loops forever | The machine is up but the service isn't healthy: check `orch.health` and the service logs (Services tab). |
| `service_label_error` | A label typo. The log line says which label and why. |
| `relay_port_conflict` | Two routes want the same port on the orchestrator host. |
| Caddy rejected config | The API returns Caddy's error, and nothing was saved. Often a typo in `caddy.extra`. |

## Migrating from the Node predecessor

orchd replaced an older Node.js stack (an orchestrator, a registrar for Caddy/Pi-hole, and per-game relay
scripts). If you're coming from it:

* v1 API endpoints and `state.json` leases load as they are.
* `wake: {"command": "wakeonlan", "args": [MAC]}` is handled natively, but prefer `"mac"`.
* Set `caddy.importDomains` to the registrar's `domains.json` (mounted read-only) for a one-time import, then
  remove the mount. Stop the registrar so the two don't fight over the Caddyfile.
* Caddy no longer needs the `wake_on_lan` plugin.
* Replace per-game relay scripts with `orch.l4.*` labels.
