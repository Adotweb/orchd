# orchd: my servers sleep until I need them

*A wake-on-demand orchestrator for the home lab. One Go binary, zero dependencies, running my house every day.*

---

## The problem

My home lab is a Raspberry Pi that's always on, plus two real machines: a workstation that runs Paperless,
Stirling-PDF, a Minecraft server and a CI runner, and a GPU box for local LLMs. The big machines draw far more
power than the Pi, make noise, and sit idle most of the day.

Turning them off is easy. The trouble is that every service on them is then "down", and I'd have to walk over
and press a button, or SSH in and send a magic packet, before I can use anything. Friends can't join the
Minecraft server at 11 pm unless I'm awake to start it.

## The idea

**Make sleeping machines feel always-on.** The Pi is the front door for everything: DNS, the reverse proxy and
the game ports. When a request comes in for something that's asleep, the Pi wakes the machine, starts the
right container and holds the request until it's ready. When nobody has used it for a while, the machine
powers itself off.

## What it does

* **Wakes on any protocol:** HTTP (with a friendly "Starting…" page), raw TCP (held open while booting),
  UDP (buffered and replayed) and Minecraft (fake "Sleeping - join to wake it up" in the server list).
* **Knows when you're done:** network, CPU and memory activity per container, open game connections, logged-in
  users, tmux sessions, GPU jobs. Everything becomes a lease with an expiry.
* **Never pulls the plug on you:** a two-stage fenced shutdown. The machine only gets the sleep order while
  nothing holds it, and it re-checks locally before powering off.
* **Configures itself:** labels on Docker containers generate the Caddy reverse-proxy config and the Pi-hole
  DNS records. Add three labels, `docker compose up`, and `myapp.home` exists, with SSO if you want it.
* **Comes with a dashboard:** live graphs per machine and service, leases, domains, relay stats, logs, and
  wake/sleep/start/stop buttons.

## A day with orchd

**08:12** I open `paperless.home` on my phone to find an invoice. The workstation is off. Caddy can't reach it
and hands the request to orchd, which sends a Wake-on-LAN packet. My phone shows *"Starting paperless…
Waking the machine"*. 35 seconds later the page reloads into Paperless.

**08:20** I close the tab. Paperless goes quiet, its lease runs out 15 minutes later, the container stops,
and the workstation powers off a few minutes after that.

**14:00** I want to ask a local model something. `llama.home` wakes the GPU box the same way. A long generation
barely moves any network traffic, but the container's CPU load keeps its lease alive.

**21:30** A friend opens Minecraft. The server list shows the server as *"Sleeping - join to wake it up"*. That
ping didn't wake anything. They click join, get *"The server is starting. Please try again in about a minute"*,
and the workstation boots. A minute later they're in. Their open connection keeps everything up all evening.

**00:45** The last player leaves. 15 minutes later the server stops. The workstation would sleep too, but
I'm still SSH'd in with a tmux session, so the agent holds it. When I log out, it powers off.

The Pi stays on through all of this, using a few watts.

## How it's built

* **Go, standard library only.** One ~7 MB static binary in two modes: `orchestrator` on the Pi and `agent` on
  every machine. Multi-arch Docker image (arm64 + amd64).
* **Leases everywhere.** Every reason to stay awake is a keyed, expiring lease, so the power decision is one
  question: does this machine have any?
* **Long-polling agents.** A new lease reaches the right machine in milliseconds. Nothing executable crosses
  the network. The orchestrator can only say "run X", "stop X" or "sleep", and agents only touch containers
  that opted in with a label.
* **Safe config changes.** Caddy validates every generated config before it's saved, so a bad label can't take
  the proxy down.
* **Embedded single-file web UI** with live charts and server-sent events.

## Numbers from my setup

| | |
|---|---|
| Machines orchestrated | 3 (Pi + 2 sleepers) |
| Cold boot to online | ~33 s |
| Request to service ready | ~35 s |
| Lease to `docker start` on a running machine | a few ms |
| External dependencies | 0 |

## Try it

The source, docs and a quick start are on GitHub: **[link to repo]**

Built with Go, Docker, Caddy, Pi-hole and Wake-on-LAN.
