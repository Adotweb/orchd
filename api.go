package main

import (
	_ "embed"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed ui/index.html
var uiHTML []byte

func (o *Orchestrator) apiHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	a := func(pattern string, h func(http.ResponseWriter, *http.Request) (any, int, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !tokenEqual(r.Header.Get("X-Api-Token"), o.cfg.APIToken) {
				writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
				return
			}
			v, status, err := h(w, r)
			if err != nil {
				o.log.Log("error", "api_error", "path", r.URL.Path, "error", err)
				writeErr(w, err)
				return
			}
			if status == 204 {
				w.WriteHeader(204)
				return
			}
			if v != nil {
				writeJSON(w, status, v)
			}
		})
	}

	// --- machines & leases (compatible with the v1 API) ---
	a("GET /api/machines", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		out := []map[string]any{}
		for _, id := range o.order {
			out = append(out, o.publicMachineLocked(o.machines[id]))
		}
		return out, 200, nil
	})
	a("GET /api/machines/{id}", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		m := o.machines[r.PathValue("id")]
		if m == nil {
			return nil, 0, errf(404, "Unknown machine")
		}
		return o.publicMachineLocked(m), 200, nil
	})
	a("GET /api/leases", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.leasesWhereLocked(func(*Lease) bool { return true }), 200, nil
	})
	a("POST /api/machines/{id}/leases", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		var body struct {
			Owner      any    `json:"owner"`
			DurationMs *int64 `json:"durationMs"`
			Key        string `json:"key"`
			Service    string `json:"service"`
		}
		if err := readJSON(r, &body); err != nil {
			return nil, 0, err
		}
		dur, err := leaseDuration(body.DurationMs)
		if err != nil {
			return nil, 0, err
		}
		owner := "anonymous"
		if body.Owner != nil {
			owner = fmt.Sprint(body.Owner)
		}
		if len(owner) > 100 {
			owner = owner[:100]
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		id := r.PathValue("id")
		if o.machines[id] == nil {
			return nil, 0, errf(404, "Unknown machine")
		}
		if body.Service != "" {
			if s := o.services[body.Service]; s == nil || s.Machine != id {
				return nil, 0, errf(404, "Unknown service on this machine")
			}
		}
		if body.Key != "" { // idempotent acquisition: same key -> same lease, renewed
			for _, l := range o.leases {
				if l.MachineID == id && l.Key == body.Key {
					l.ExpiresAt = nowMs() + dur
					o.markDirtyLocked()
					return l, 200, nil
				}
			}
		}
		l := o.createLeaseLocked(id, body.Service, body.Key, owner, dur)
		return l, 201, nil
	})
	a("POST /api/leases/{id}/renew", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		var body struct {
			DurationMs *int64 `json:"durationMs"`
		}
		if err := readJSON(r, &body); err != nil {
			return nil, 0, err
		}
		dur, err := leaseDuration(body.DurationMs)
		if err != nil {
			return nil, 0, err
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		l := o.leases[r.PathValue("id")]
		if l == nil {
			return nil, 0, errf(404, "Unknown lease")
		}
		l.ExpiresAt = nowMs() + dur
		o.markDirtyLocked()
		o.log.Log("info", "lease_renewed", "leaseId", l.ID, "machineId", l.MachineID)
		return l, 200, nil
	})
	a("DELETE /api/leases/{id}", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		l := o.leases[r.PathValue("id")]
		if l == nil {
			return nil, 0, errf(404, "Unknown lease")
		}
		o.deleteLeaseLocked(l, "lease_released")
		o.Kick()
		return nil, 204, nil
	})
	a("POST /api/machines/{id}/wake", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		m := o.machines[r.PathValue("id")]
		o.mu.Unlock()
		if m == nil {
			return nil, 0, errf(404, "Unknown machine")
		}
		if err := wakeMachine(m.MachineConfig); err != nil {
			return nil, 0, errf(400, "%v", err)
		}
		o.log.Log("info", "wake_command_sent", "machineId", m.ID, "via", "ui")
		return map[string]bool{"ok": true}, 200, nil
	})
	a("POST /api/machines/{id}/sleep", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		force := r.URL.Query().Get("force") == "1"
		o.mu.Lock()
		m := o.machines[r.PathValue("id")]
		if m == nil {
			o.mu.Unlock()
			return nil, 0, errf(404, "Unknown machine")
		}
		if o.machineHeldLocked(m.ID) {
			if !force {
				o.mu.Unlock()
				return nil, 0, errf(409, "Machine has active leases or pinned services (use force)")
			}
			for _, l := range o.leasesWhereLocked(func(l *Lease) bool { return l.MachineID == m.ID }) {
				o.deleteLeaseLocked(l, "lease_released")
			}
		}
		if o.agentFreshLocked(m) {
			m.SleepPending = true
			o.log.Log("info", "shutdown_requested", "machineId", m.ID, "via", "ui")
			o.notifyLocked()
			o.mu.Unlock()
			return map[string]string{"via": "agent"}, 200, nil
		}
		mc := m.MachineConfig
		o.mu.Unlock()
		if mc.Shutdown == nil {
			return nil, 0, errf(400, "No agent connected and no shutdown command configured")
		}
		go o.runPower(powerAction{m: mc})
		return map[string]string{"via": "command"}, 200, nil
	})

	// --- services ---
	a("GET /api/services", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.publicServicesLocked(), 200, nil
	})
	a("POST /api/services/{id}/start", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		var body struct {
			DurationMs *int64 `json:"durationMs"`
		}
		_ = readJSON(r, &body)
		o.mu.Lock()
		defer o.mu.Unlock()
		s := o.services[r.PathValue("id")]
		if s == nil {
			return nil, 0, errf(404, "Unknown service")
		}
		dur := int64(3600000)
		if body.DurationMs != nil {
			dur = clampDur(*body.DurationMs)
		}
		return o.ensureLeaseLocked(s.Machine, s.ID, "ui:"+s.ID, "ui", dur), 200, nil
	})
	a("POST /api/services/{id}/stop", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		s := o.services[r.PathValue("id")]
		if s == nil {
			return nil, 0, errf(404, "Unknown service")
		}
		if s.Mode != "ondemand" {
			return nil, 0, errf(400, "Only ondemand services can be stopped from here (mode is %s)", s.Mode)
		}
		s.quietUntil = nowMs() + 60000 // don't let lingering traffic re-lease it immediately
		for _, l := range o.leasesWhereLocked(func(l *Lease) bool { return l.Service == s.ID }) {
			o.deleteLeaseLocked(l, "lease_released")
		}
		return map[string]bool{"ok": true}, 200, nil
	})
	a("GET /api/services/{id}/logs", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		s := o.services[r.PathValue("id")]
		if s == nil {
			return nil, 0, errf(404, "Unknown service")
		}
		if s.wantLogsUntil < nowMs() {
			o.notifyLocked() // wake the agent's long-poll so logs arrive quickly
		}
		s.wantLogsUntil = nowMs() + 20000
		logs := s.Logs
		if logs == nil {
			logs = []string{}
		}
		return map[string]any{"lines": logs, "at": s.LogsAt}, 200, nil
	})

	// --- domains (registrar compatible) & routing ---
	a("GET /api/domains", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.domains == nil {
			return []Domain{}, 200, nil
		}
		return o.domains, 200, nil
	})
	a("PUT /api/domains", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		var list []Domain
		if err := readJSON(r, &list); err != nil {
			return nil, 0, err
		}
		return o.changeDomains(func([]Domain) ([]Domain, error) { return list, nil })
	})
	a("PUT /api/domains/{name}", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		name := strings.ToLower(r.PathValue("name"))
		var d Domain
		d.Domain = name
		if err := readJSON(r, &d); err != nil {
			return nil, 0, err
		}
		return o.changeDomains(func(cur []Domain) ([]Domain, error) {
			out := []Domain{}
			for _, x := range cur {
				if x.Domain != name && x.Domain != strings.ToLower(d.Domain) {
					out = append(out, x)
				}
			}
			return append(out, d), nil
		})
	})
	a("DELETE /api/domains/{name}", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		name := strings.ToLower(r.PathValue("name"))
		return o.changeDomains(func(cur []Domain) ([]Domain, error) {
			out := []Domain{}
			for _, x := range cur {
				if x.Domain != name {
					out = append(out, x)
				}
			}
			if len(out) == len(cur) {
				return nil, errf(404, "Domain not found")
			}
			return out, nil
		})
	})
	a("PUT /api/overrides/{domain}", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		var ov Override
		if err := readJSON(r, &ov); err != nil {
			return nil, 0, err
		}
		if ov.Auth != "" && ov.Auth != "sso" && ov.Auth != "token" && ov.Auth != "none" && ov.Auth != "sso+token" {
			return nil, 0, errf(400, "auth must be sso|token|sso+token|none or empty")
		}
		o.mu.Lock()
		dom := strings.ToLower(r.PathValue("domain"))
		if ov == (Override{}) {
			delete(o.overrides, dom)
		} else {
			o.overrides[dom] = ov
		}
		o.markDirtyLocked()
		o.mu.Unlock()
		if err := o.applyRoutes(nil); err != nil {
			return nil, 0, err
		}
		return map[string]bool{"ok": true}, 200, nil
	})
	a("POST /api/sync", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.applyMu.Lock()
		o.lastCaddy, o.lastDNS = "", ""
		o.applyMu.Unlock()
		if err := o.applyRoutes(nil); err != nil {
			return nil, 0, err
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		return map[string]any{"count": len(o.sitesLocked(o.domains)), "pihole": "ok"}, 200, nil
	})
	a("GET /api/sites", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.sitesLocked(o.domains), 200, nil
	})
	a("GET /api/caddyfile", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		o.mu.Lock()
		cf := renderCaddy(o.cfg.Caddy, o.sitesLocked(o.domains))
		o.mu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(cf))
		return nil, 200, nil
	})
	a("GET /api/relay", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		return o.relay.Info(), 200, nil
	})
	a("GET /api/overview", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		relay := o.relay.Info()
		o.mu.Lock()
		defer o.mu.Unlock()
		ms := []map[string]any{}
		for _, id := range o.order {
			ms = append(ms, o.publicMachineLocked(o.machines[id]))
		}
		return map[string]any{
			"now": nowMs(), "version": version, "machines": ms, "services": o.publicServicesLocked(),
			"leases": o.leasesWhereLocked(func(*Lease) bool { return true }), "relay": relay,
			"sites": o.sitesLocked(o.domains), "caddy": o.cfg.Caddy.Enabled, "pihole": o.cfg.Pihole.enabled(),
		}, 200, nil
	})
	a("GET /api/logs", func(w http.ResponseWriter, r *http.Request) (any, int, error) {
		n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if n < 1 {
			n = 100
		}
		if n > 2000 {
			n = 2000
		}
		return o.log.Recent(n), 200, nil
	})

	// Server-sent events; EventSource can't set headers, so the token may come as ?token=.
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Api-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if !tokenEqual(tok, o.cfg.APIToken) {
			writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, 500, map[string]string{"error": "streaming unsupported"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		ch, cancel := o.log.Subscribe()
		defer cancel()
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		fmt.Fprint(w, ": hello\n\n")
		fl.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case b := <-ch:
				fmt.Fprintf(w, "data: %s\n\n", b)
				fl.Flush()
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
				fl.Flush()
			}
		}
	})

	// --- agents ---
	mux.HandleFunc("POST /api/agent/report", o.handleReport)
	return mux
}

func leaseDuration(v *int64) (int64, error) {
	if v == nil {
		return 3600000, nil
	}
	if *v < 10000 || *v > 86400000 {
		return 0, errf(400, "durationMs must be 10000..86400000")
	}
	return *v, nil
}

func (o *Orchestrator) changeDomains(fn func([]Domain) ([]Domain, error)) (any, int, error) {
	o.mu.Lock()
	cur := append([]Domain(nil), o.domains...)
	o.mu.Unlock()
	next, err := fn(cur)
	if err != nil {
		return nil, 0, err
	}
	seen := map[string]bool{}
	valid := make([]Domain, 0, len(next))
	for _, d := range next {
		v, err := validateDomain(d)
		if err != nil {
			return nil, 0, err
		}
		if seen[v.Domain] {
			return nil, 0, errf(400, "Duplicate domain")
		}
		seen[v.Domain] = true
		valid = append(valid, v)
	}
	sortDomains(valid)
	if err := o.applyRoutes(valid); err != nil { // Caddy must accept before we save
		return nil, 0, err
	}
	return map[string]any{"count": len(valid), "pihole": "ok"}, 200, nil
}

func sortDomains(d []Domain) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j].Domain < d[j-1].Domain; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

func (o *Orchestrator) publicMachineLocked(m *Machine) map[string]any {
	var idle any
	if m.IdleSince > 0 {
		idle = m.IdleSince
	}
	local := m.Local
	if local == nil {
		local = []LocalLease{}
	}
	return map[string]any{
		"id": m.ID, "name": m.Name, "status": m.Status, "idleMs": m.IdleMs, "idleSince": idle,
		"alwaysOn": m.AlwaysOn, "address": m.host(), "sleepPending": m.SleepPending,
		"leases":  o.leasesWhereLocked(func(l *Lease) bool { return l.MachineID == m.ID }),
		"agent":   map[string]any{"seen": m.AgentSeen, "fresh": o.agentFreshLocked(m), "version": m.AgentVersion, "local": local},
		"canWake": m.MAC != "" || m.Wake != nil, "canShutdown": m.Shutdown != nil || o.agentFreshLocked(m),
		"usage": m.Usage, "memTotal": m.MemTotal, "history": nonNil(m.History),
	}
}

func (o *Orchestrator) publicServicesLocked() []map[string]any {
	out := []map[string]any{}
	for _, id := range o.order {
		for _, s := range o.servicesOnLocked(id) {
			out = append(out, map[string]any{
				"id": s.ID, "machine": s.Machine, "name": s.Name, "container": s.Container, "mode": s.Mode,
				"idleMs": s.IdleMs, "http": s.HTTP, "l4": s.L4, "health": s.Health, "activity": s.Activity,
				"running": s.Running, "ready": s.Ready, "runningSince": s.RunningSince, "reportedAt": s.ReportedAt,
				"desired": map[bool]string{true: "running", false: "stopped"}[o.serviceShouldRunLocked(s)],
				"waking":  s.WakeRequestedAt > 0,
				"usage":   s.Usage, "memLimit": s.MemLimit, "history": nonNil(s.History),
				"thresholds": map[string]any{"bytesPerMin": s.ActivityBytes, "cpu": s.ActivityCPU, "memMb": s.ActivityMemMB},
				"leases":     o.leasesWhereLocked(func(l *Lease) bool { return l.Service == s.ID }),
			})
		}
	}
	return out
}

func (o *Orchestrator) servicesOnLocked(machine string) []*Service {
	var out []*Service
	for _, s := range o.services {
		if s.Machine == machine {
			out = append(out, s)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Name < out[j-1].Name; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// ---------- agent endpoint ----------

func (o *Orchestrator) handleReport(w http.ResponseWriter, r *http.Request) {
	machineID := r.Header.Get("X-Machine-Id")
	if !tokenEqual(r.Header.Get("X-Agent-Token"), o.cfg.AgentTokens[machineID]) {
		writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
		return
	}
	var rep AgentReport
	if err := readJSON(r, &rep); err != nil {
		writeErr(w, err)
		return
	}
	wait := time.Duration(0)
	if ms, err := strconv.Atoi(r.URL.Query().Get("wait")); err == nil && ms > 0 {
		wait = min(time.Duration(ms)*time.Millisecond, 30*time.Second)
	}

	o.mu.Lock()
	if o.machines[machineID] == nil {
		o.mu.Unlock()
		writeJSON(w, 404, map[string]string{"error": "Unknown machine"})
		return
	}
	o.ingestLocked(machineID, rep)
	d := o.desiredLocked(machineID)
	ch := o.changed
	o.mu.Unlock()

	// Long-poll: hold the response until desired state changes, so a new
	// lease reaches the agent within milliseconds instead of a poll interval.
	if !needsAction(d, rep) && wait > 0 {
		select {
		case <-ch:
		case <-time.After(wait):
		case <-r.Context().Done():
			return
		}
		o.mu.Lock()
		d = o.desiredLocked(machineID)
		o.mu.Unlock()
	}
	writeJSON(w, 200, d)
}

// ---------- wake page (separate listener, only Caddy should reach it) ----------

func (o *Orchestrator) wakeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/wake/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		title, machineStatus, ready, gaveUp := "", "", false, false
		o.mu.Lock()
		if dom, ok := strings.CutPrefix(id, "d."); ok {
			var d *Domain
			for i := range o.domains {
				if o.domains[i].Domain == dom {
					d = &o.domains[i]
				}
			}
			if d == nil {
				o.mu.Unlock()
				http.Error(w, "unknown site", 404)
				return
			}
			title = d.Domain
			if mid := o.machineForHostLocked(d.IP); mid != "" {
				m := o.machines[mid]
				// Only wake a machine that is off. If it is already up and the backend
				// still fails, more waiting won't help: don't extend, let the lease lapse.
				if !m.online {
					o.ensureLeaseLocked(mid, "", "http:"+id, "http:"+d.Domain, 10*60000)
				} else {
					gaveUp = true
				}
				machineStatus = m.Status
			} else if d.WakeOnLAN && nowMs()-o.wolLegacy[d.MAC] > 30000 {
				o.wolLegacy[d.MAC] = nowMs()
				go func(mac string) {
					if err := sendWoL(mac, ""); err != nil {
						o.log.Log("error", "wake_failed", "domain", dom, "error", err)
					}
				}(d.MAC)
				machineStatus = "waking (wake-on-lan sent)"
			}
		} else {
			s := o.services[id]
			if s == nil {
				o.mu.Unlock()
				http.Error(w, "unknown service", 404)
				return
			}
			title = s.Name
			m := o.machines[s.Machine]
			// Lease while there is something to start: machine off, or service stopped.
			// A running-but-broken service must not keep the machine awake forever.
			if !m.online || !s.Running || nowMs()-s.RunningSince < 5*60000 {
				o.ensureLeaseLocked(s.Machine, s.ID, "http:"+s.ID, "http", s.IdleMs)
			} else {
				gaveUp = true
			}
			machineStatus, ready = m.Status, s.Ready
		}
		if gaveUp && nowMs()-o.wolLegacy["warn:"+id] > 60000 {
			o.wolLegacy["warn:"+id] = nowMs()
			o.log.Log("warn", "wake_backend_down", "site", id, "note", "machine is up but backend fails; not extending lease")
		}
		o.mu.Unlock()

		state := "Waking the machine..."
		switch {
		case gaveUp:
			state = "The machine is up, but this service is not responding. It may not be running."
		case ready:
			state = "Ready, reloading..."
		case machineStatus == "online":
			state = "Machine is up, starting the service..."
		case machineStatus != "":
			state = "Machine: " + machineStatus
		}
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(503)
		fmt.Fprintf(w, wakePage, html.EscapeString(title), html.EscapeString(title), html.EscapeString(state))
	})
	return mux
}

const wakePage = `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="3">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>Starting %s</title>
<style>body{font:16px system-ui;background:#0f1419;color:#e6edf3;display:grid;place-items:center;height:100vh;margin:0}
main{text-align:center}.s{width:38px;height:38px;border:3px solid #30363d;border-top-color:#58a6ff;border-radius:50%%;
animation:r 1s linear infinite;margin:0 auto 18px}@keyframes r{to{transform:rotate(360deg)}}p{color:#8b949e}</style></head>
<body><main><div class="s"></div><h2>Starting %s</h2><p>%s</p><p><small>This page refreshes automatically.</small></p></main></body></html>`

func nonNil(h []Sample) []Sample {
	if h == nil {
		return []Sample{}
	}
	return h
}
