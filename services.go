package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Service is a container on some machine that carries orch.* labels.
type Service struct {
	ID            string            `json:"id"` // machine.name
	Machine       string            `json:"machine"`
	Name          string            `json:"name"`
	Container     string            `json:"container"`
	Mode          string            `json:"mode"` // always | ondemand | pinned
	IdleMs        int64             `json:"idleMs"`
	HTTP          []HTTPRoute       `json:"http"`
	L4            []L4Route         `json:"l4"`
	Health        string            `json:"health"`
	Activity      string            `json:"activity"` // comma list of net, cpu, mem, relay | none
	ActivityBytes int64             `json:"activityBytes"`
	ActivityCPU   float64           `json:"activityCpu"`   // % of one core
	ActivityMemMB int64             `json:"activityMemMb"` // MiB
	Labels        map[string]string `json:"labels"`

	Running         bool  `json:"running"`
	Ready           bool  `json:"ready"`
	RunningSince    int64 `json:"runningSince"`
	ReportedAt      int64 `json:"reportedAt"`
	WakeRequestedAt int64 `json:"wakeRequestedAt"`
	LastRx          int64 `json:"lastRx"`
	LastRxAt        int64 `json:"lastRxAt"`
	LastTx          int64 `json:"lastTx"`
	LastCPU         int64 `json:"lastCpu"`

	Usage    Sample         `json:"-"`
	MemLimit int64          `json:"-"`
	History  []Sample       `json:"-"`
	window   []counterPoint // cumulative counters over the last ~60s, for activity decisions

	Logs          []string `json:"-"`
	LogsAt        int64    `json:"-"`
	lastCheck     int64
	wantLogsUntil int64
	quietUntil    int64 // manual stop: ignore traffic-based activity until then
}

type HTTPRoute struct {
	Domain   string `json:"domain"`
	Port     int    `json:"port"`
	Auth     string `json:"auth"` // sso | token | none
	Insecure bool   `json:"insecure,omitempty"`
}

type L4Route struct {
	Name     string `json:"name"`
	Proto    string `json:"proto"`
	Listen   int    `json:"listen"`
	Backend  int    `json:"backend"`
	Protocol string `json:"protocol"`
	HoldMs   int64  `json:"holdMs"`
}

var (
	domainRe  = regexp.MustCompile(`^([a-z0-9-]+\.)+[a-z0-9-]+$`)
	nameRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	protocols = map[string]bool{"raw": true, "minecraft": true}
)

func parsePort(s, what string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("%s: invalid port %q", what, s)
	}
	return p, nil
}

func truthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func falsy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// isPublicDomain reports whether dom is the public domain or one of its subdomains.
func isPublicDomain(dom, public string) bool {
	return public != "" && (dom == public || strings.HasSuffix(dom, "."+public))
}

// publicDomains expands an orch.public label into names under the public domain:
//
//	true              <first label of the first orch.http.domain>.<public>  (wiki.home -> wiki.example.com)
//	@ or example.com  the public domain itself (homepage)
//	blog              blog.<public>
//	blog.example.com  as is
//
// Several values can be combined with commas: "true,@".
func publicDomains(v string, routes []HTTPRoute, public string) ([]string, error) {
	if public == "" {
		return nil, fmt.Errorf("orch.public is set but caddy.publicDomain is not configured on the orchestrator")
	}
	if len(routes) == 0 {
		return nil, fmt.Errorf("orch.public needs orch.http.domain and orch.http.port")
	}
	var out []string
	for _, t := range strings.Split(strings.ToLower(v), ",") {
		t = strings.TrimSpace(t)
		var dom string
		switch {
		case t == "":
			continue
		case truthy(t):
			dom = strings.SplitN(routes[0].Domain, ".", 2)[0] + "." + public
		case t == "@" || t == public:
			dom = public
		case isPublicDomain(t, public):
			dom = t
		case !strings.Contains(t, "."):
			dom = t + "." + public
		default:
			return nil, fmt.Errorf("orch.public: %q is not under %s", t, public)
		}
		if !domainRe.MatchString(dom) {
			return nil, fmt.Errorf("orch.public: invalid domain %q", dom)
		}
		out = append(out, dom)
	}
	return out, nil
}

// parseService turns container labels into a Service.
//
//	orch.enable=true                   required (the agent filters on it)
//	orch.name=minecraft                default: compose service name
//	orch.mode=always|ondemand|pinned   default always
//	orch.idle=15m                      lease length for traffic/activity
//	orch.http.domain=a.home,b.home     Caddy sites
//	orch.http.port=8000                host port the site proxies to
//	orch.http.auth=sso|token|none      default sso under caddy.ssoSuffix (*.auth.home)
//	orch.http.insecure=true            backend speaks self-signed https
//	orch.public=true|@|name            also serve on the public domain (see publicDomains)
//	orch.l4.<name>=tcp:25565[:25566]   relay listen[:backend] port
//	orch.l4.<name>.protocol=minecraft  raw (default) | minecraft
//	orch.l4.<name>.hold=90s            how long raw TCP clients are held while booting
//	orch.health=tcp:8000|http:8000/path|minecraft:25565|udp:8211:<hex>:<hex>|delay:20s|none
//	orch.activity=net|relay|none       default relay with l4 routes, else net
//	orch.activity.bytes=16384          rx bytes per minute that count as "in use"
func parseService(machine, name, container string, labels map[string]string, caddy CaddyConfig) (*Service, error) {
	if n := labels["orch.name"]; n != "" {
		name = n
	}
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid service name %q", name)
	}
	s := &Service{
		ID: machine + "." + name, Machine: machine, Name: name, Container: container,
		Mode: "always", Labels: labels, HTTP: []HTTPRoute{}, L4: []L4Route{},
	}
	if v := labels["orch.mode"]; v != "" {
		s.Mode = strings.ToLower(v)
	}
	if s.Mode != "always" && s.Mode != "ondemand" && s.Mode != "pinned" {
		return nil, fmt.Errorf("orch.mode must be always|ondemand|pinned, got %q", s.Mode)
	}
	s.IdleMs = parseDur(labels["orch.idle"], 15*time.Minute).Milliseconds()

	if d := labels["orch.http.domain"]; d != "" {
		port, err := parsePort(labels["orch.http.port"], "orch.http.port")
		if err != nil {
			return nil, err
		}
		for _, dom := range strings.Split(d, ",") {
			dom = strings.ToLower(strings.TrimSpace(dom))
			if !domainRe.MatchString(dom) {
				return nil, fmt.Errorf("invalid domain %q", dom)
			}
			auth := strings.ToLower(labels["orch.http.auth"])
			if auth == "" {
				auth = "none"
				if strings.HasSuffix(dom, caddy.SSOSuffix) {
					auth = "sso"
				}
			}
			if auth != "sso" && auth != "token" && auth != "none" {
				return nil, fmt.Errorf("orch.http.auth must be sso|token|none")
			}
			s.HTTP = append(s.HTTP, HTTPRoute{Domain: dom, Port: port, Auth: auth, Insecure: truthy(labels["orch.http.insecure"])})
		}
	}

	if v := strings.TrimSpace(labels["orch.public"]); v != "" && !falsy(v) {
		pub, err := publicDomains(v, s.HTTP, caddy.PublicDomain)
		if err != nil {
			return nil, err
		}
		have := map[string]bool{}
		for _, r := range s.HTTP {
			have[r.Domain] = true
		}
		base := s.HTTP[0]
		for _, dom := range pub {
			if !have[dom] {
				have[dom] = true
				s.HTTP = append(s.HTTP, HTTPRoute{Domain: dom, Port: base.Port, Auth: base.Auth, Insecure: base.Insecure})
			}
		}
	}

	for k, v := range labels {
		rest, ok := strings.CutPrefix(k, "orch.l4.")
		if !ok || strings.Contains(rest, ".") {
			continue
		}
		parts := strings.Split(v, ":")
		if len(parts) < 2 || len(parts) > 3 || (parts[0] != "tcp" && parts[0] != "udp") {
			return nil, fmt.Errorf("%s: expected tcp|udp:<listen>[:<backend>], got %q", k, v)
		}
		listen, err := parsePort(parts[1], k)
		if err != nil {
			return nil, err
		}
		backend := listen
		if len(parts) == 3 {
			if backend, err = parsePort(parts[2], k); err != nil {
				return nil, err
			}
		}
		proto := strings.ToLower(labels[k+".protocol"])
		if proto == "" {
			proto = "raw"
		}
		if !protocols[proto] {
			return nil, fmt.Errorf("%s.protocol: unknown protocol %q", k, proto)
		}
		s.L4 = append(s.L4, L4Route{Name: rest, Proto: parts[0], Listen: listen, Backend: backend, Protocol: proto,
			HoldMs: parseDur(labels[k+".hold"], 90*time.Second).Milliseconds()})
	}
	sort.Slice(s.L4, func(i, j int) bool { return s.L4[i].Name < s.L4[j].Name })

	s.Activity = strings.ReplaceAll(strings.ToLower(labels["orch.activity"]), " ", "")
	if s.Activity == "" {
		s.Activity = "net"
		if len(s.L4) > 0 {
			s.Activity = "relay"
		}
	}
	for _, a := range strings.Split(s.Activity, ",") {
		if a != "net" && a != "cpu" && a != "mem" && a != "relay" && a != "none" {
			return nil, fmt.Errorf("orch.activity: unknown metric %q (use net, cpu, mem, relay or none)", a)
		}
	}
	s.ActivityBytes = 16384
	if v := labels["orch.activity.bytes"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid orch.activity.bytes %q (plain number of bytes per minute)", v)
		}
		s.ActivityBytes = n
	}
	s.ActivityCPU = 20
	if v := labels["orch.activity.cpu"]; v != "" {
		f, err := strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("invalid orch.activity.cpu %q (percent of one core, e.g. 20)", v)
		}
		s.ActivityCPU = f
	}
	if v := labels["orch.activity.mem"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid orch.activity.mem %q (MiB, e.g. 2048)", v)
		}
		s.ActivityMemMB = n
	}
	if s.has("mem") && s.ActivityMemMB == 0 {
		return nil, fmt.Errorf("orch.activity includes mem but orch.activity.mem (MiB) is not set")
	}

	s.Health = labels["orch.health"]
	if s.Health == "" {
		s.Health = defaultHealth(s)
	}
	return s, nil
}

type counterPoint struct {
	t, rx, cpu int64
}

const activityWindowMs = 60000

// windowRates returns rx bytes/min and CPU % averaged over the last minute
// (or as long as we have, once that is at least 20s). Thresholds are judged on
// this, so short bursts (polling, health checks) don't count as "in use".
func (s *Service) windowRates(now, rx, cpu int64) (rxPerMin, cpuPct float64, ok bool) {
	s.window = append(s.window, counterPoint{now, rx, cpu})
	for len(s.window) > 1 && now-s.window[1].t >= activityWindowMs {
		s.window = s.window[1:] // keep the newest point that is still >= 60s old
	}
	base := s.window[0]
	el := now - base.t
	if el < 20000 || rx < base.rx || cpu < base.cpu {
		return 0, 0, false
	}
	return float64(rx-base.rx) * 60000 / float64(el), float64(cpu-base.cpu) / float64(el*1e6) * 100, true
}

func (s *Service) has(metric string) bool {
	for _, a := range strings.Split(s.Activity, ",") {
		if a == metric {
			return true
		}
	}
	return false
}

// activeReason returns which threshold the one-minute averages cross, or "".
func (s *Service) activeReason(rxPerMin, cpuPct float64, mem int64) string {
	switch {
	case s.has("net") && rxPerMin >= float64(s.ActivityBytes):
		return "net"
	case s.has("cpu") && cpuPct >= s.ActivityCPU:
		return "cpu"
	case s.has("mem") && mem >= s.ActivityMemMB<<20:
		return "mem"
	}
	return ""
}

func defaultHealth(s *Service) string {
	for _, l := range s.L4 {
		if l.Proto == "tcp" && l.Protocol == "minecraft" {
			return fmt.Sprintf("minecraft:%d", l.Backend)
		}
	}
	for _, l := range s.L4 {
		if l.Proto == "tcp" {
			return fmt.Sprintf("tcp:%d", l.Backend)
		}
	}
	if len(s.HTTP) > 0 {
		return fmt.Sprintf("tcp:%d", s.HTTP[0].Port)
	}
	if len(s.L4) > 0 {
		return "delay:15s" // UDP only: nothing generic to probe
	}
	return "none"
}

// ---------- manual domains (registrar compatible) ----------

type Domain struct {
	Domain    string `json:"domain"`
	IP        string `json:"ip"`
	Port      int    `json:"port"`
	IgnoreTLS bool   `json:"ignore_tls,omitempty"`
	Auth      *bool  `json:"auth,omitempty"`
	Token     bool   `json:"token,omitempty"`
	WakeOnLAN bool   `json:"wake_on_lan,omitempty"`
	MAC       string `json:"mac,omitempty"`
}

type Override struct {
	Disabled bool   `json:"disabled,omitempty"`
	Auth     string `json:"auth,omitempty"` // sso | token | none | "" (keep)
}

var macRe = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)
var hostRe = regexp.MustCompile(`^[a-zA-Z0-9.:-]+$`)

func validateDomain(d Domain) (Domain, error) {
	d.Domain = strings.ToLower(strings.TrimSpace(d.Domain))
	d.IP = strings.TrimSpace(d.IP)
	if d.IP == "" {
		d.IP = "127.0.0.1"
	}
	if !domainRe.MatchString(d.Domain) {
		return d, errf(400, "Invalid domain: %s", d.Domain)
	}
	if !hostRe.MatchString(d.IP) {
		return d, errf(400, "Invalid IP: %s", d.IP)
	}
	if d.Port < 1 || d.Port > 65535 {
		return d, errf(400, "Invalid port: %d", d.Port)
	}
	if d.WakeOnLAN {
		d.MAC = strings.TrimSpace(d.MAC)
		if !macRe.MatchString(d.MAC) {
			return d, errf(400, "Invalid MAC: %s", d.MAC)
		}
	} else {
		d.MAC = ""
	}
	return d, nil
}

// Site is one rendered Caddy site, from a manual domain or a service label.
type Site struct {
	Domain   string `json:"domain"`
	Upstream string `json:"upstream"`
	Auth     string `json:"auth"`
	Insecure bool   `json:"insecure"`
	WakeID   string `json:"wakeId,omitempty"`
	Source   string `json:"source"` // manual | label
	Service  string `json:"service,omitempty"`
	Machine  string `json:"machine,omitempty"`
	Disabled bool   `json:"disabled"`
	Conflict string `json:"conflict,omitempty"`
}

func (o *Orchestrator) machineForHostLocked(host string) string {
	for _, id := range o.order {
		m := o.machines[id]
		if !m.AlwaysOn && (host == m.Address || host == m.Probe.Host) {
			return id
		}
	}
	return ""
}

func (o *Orchestrator) sitesLocked(domains []Domain) []Site {
	byDomain := map[string]*Site{}
	var out []*Site
	for _, d := range domains {
		auth := "none"
		if (d.Auth != nil && *d.Auth) || (d.Auth == nil && strings.HasSuffix(d.Domain, o.cfg.Caddy.SSOSuffix)) {
			auth = "sso"
		}
		if d.Token {
			auth = map[string]string{"sso": "sso+token", "none": "token"}[auth]
		}
		s := &Site{Domain: d.Domain, Upstream: fmt.Sprintf("%s:%d", d.IP, d.Port), Auth: auth, Insecure: d.IgnoreTLS, Source: "manual"}
		if mid := o.machineForHostLocked(d.IP); mid != "" || d.WakeOnLAN {
			s.WakeID, s.Machine = "d."+d.Domain, mid
		}
		byDomain[d.Domain] = s
		out = append(out, s)
	}
	ids := make([]string, 0, len(o.services))
	for id := range o.services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		svc := o.services[id]
		m := o.machines[svc.Machine]
		for _, r := range svc.HTTP {
			if ex := byDomain[r.Domain]; ex != nil {
				ex.Conflict = "also claimed by " + svc.ID
				continue
			}
			s := &Site{Domain: r.Domain, Upstream: fmt.Sprintf("%s:%d", m.host(), r.Port), Auth: r.Auth, Insecure: r.Insecure,
				Source: "label", Service: svc.ID, Machine: svc.Machine}
			if !m.AlwaysOn || svc.Mode == "ondemand" {
				s.WakeID = svc.ID
			}
			byDomain[r.Domain] = s
			out = append(out, s)
		}
	}
	res := make([]Site, 0, len(out))
	for _, s := range out {
		if ov, ok := o.overrides[s.Domain]; ok {
			s.Disabled = ov.Disabled
			if ov.Auth != "" {
				s.Auth = ov.Auth
			}
		}
		res = append(res, *s)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Domain < res[j].Domain })
	return res
}

// routeSignatureLocked changes whenever Caddy, DNS or relay config would change.
func (o *Orchestrator) routeSignatureLocked() string {
	h := sha256.New()
	for _, s := range o.sitesLocked(o.domains) {
		fmt.Fprintf(h, "%+v\n", s)
	}
	for _, r := range o.relayRoutesLocked() {
		fmt.Fprintf(h, "%+v\n", r)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (o *Orchestrator) relayRoutesLocked() []RelayRoute {
	var out []RelayRoute
	taken := map[string]string{}
	add := func(r RelayRoute) {
		if owner, ok := taken[r.Key]; ok {
			if !o.conflicts[r.Key+r.Name] {
				o.conflicts[r.Key+r.Name] = true
				o.log.Log("warn", "relay_port_conflict", "route", r.Key, "wanted_by", r.Name, "owned_by", owner)
			}
			return
		}
		taken[r.Key] = r.Name
		out = append(out, r)
	}
	for _, sr := range o.cfg.Relays {
		idle := sr.IdleMs
		if idle <= 0 {
			idle = 15 * 60000
		}
		hold := sr.HoldMs
		if hold <= 0 {
			hold = 90000
		}
		proto := sr.Protocol
		if proto == "" {
			proto = "raw"
		}
		add(RelayRoute{Key: fmt.Sprintf("%s:%d", sr.Proto, sr.Listen), Name: sr.Name, Proto: sr.Proto, Listen: sr.Listen,
			Backend: sr.Backend, Machine: sr.Machine, Protocol: proto, HoldMs: hold, IdleMs: idle})
	}
	ids := make([]string, 0, len(o.services))
	for id := range o.services {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := o.services[id]
		m := o.machines[s.Machine]
		for _, l := range s.L4 {
			add(RelayRoute{Key: fmt.Sprintf("%s:%d", l.Proto, l.Listen), Name: s.ID + "/" + l.Name, Proto: l.Proto, Listen: l.Listen,
				Backend: fmt.Sprintf("%s:%d", m.host(), l.Backend), Service: s.ID, Machine: s.Machine,
				Protocol: l.Protocol, HoldMs: l.HoldMs, IdleMs: s.IdleMs})
		}
	}
	return out
}

// ---------- applying routes ----------

func (o *Orchestrator) routesChanged() {
	select {
	case o.routes <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) routeLoop() {
	for range o.routes {
		time.Sleep(500 * time.Millisecond) // debounce bursts of agent reports
		if err := o.applyRoutes(nil); err != nil {
			o.log.Log("error", "routes_apply_failed", "error", err)
		}
	}
}

// applyRoutes pushes relay, Caddy and DNS config. With candidate != nil the
// domain list is only committed if Caddy accepts the resulting config.
func (o *Orchestrator) applyRoutes(candidate []Domain) error {
	o.applyMu.Lock()
	defer o.applyMu.Unlock()

	o.mu.Lock()
	domains := o.domains
	if candidate != nil {
		domains = candidate
	}
	sites := o.sitesLocked(domains)
	routes := o.relayRoutesLocked()
	o.mu.Unlock()

	if o.cfg.Caddy.Enabled {
		cf := renderCaddy(o.cfg.Caddy, sites)
		if cf != o.lastCaddy || candidate != nil {
			if err := caddyApply(o.cfg.Caddy, cf); err != nil {
				return err
			}
			o.lastCaddy = cf
			o.log.Log("info", "caddy_applied", "sites", len(sites))
		}
	}
	if candidate != nil {
		o.mu.Lock()
		o.domains = candidate
		o.markDirtyLocked()
		o.mu.Unlock()
	}
	o.relay.Reconcile(routes)

	if o.cfg.Pihole.enabled() {
		var names []string
		for _, s := range sites {
			// Public names stay in public DNS (-> VPS): the Pi only serves them as plain http.
			if !s.Disabled && !isPublicDomain(s.Domain, o.cfg.Caddy.PublicDomain) {
				names = append(names, s.Domain)
			}
		}
		sig := strings.Join(names, ",")
		if sig != o.lastDNS {
			if err := piholeSync(o.cfg.Pihole, names, o.cfg.Caddy.PublicDomain); err != nil {
				o.log.Log("warn", "pihole_sync_failed", "error", err)
			} else {
				o.lastDNS = sig
				o.log.Log("info", "pihole_synced", "names", len(names))
			}
		}
	}
	return nil
}
