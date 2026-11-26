package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- configuration ----------

type CommandSpec struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type MachineConfig struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IdleMs    int64  `json:"idleMs"`
	AlwaysOn  bool   `json:"alwaysOn,omitempty"`  // never shut down (e.g. the Pi itself)
	Address   string `json:"address,omitempty"`   // used for routes; defaults to probe.host
	MAC       string `json:"mac,omitempty"`       // native Wake-on-LAN
	Broadcast string `json:"broadcast,omitempty"` // WoL target, default 255.255.255.255:9
	Probe     struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	} `json:"probe"`
	Wake     *CommandSpec `json:"wake,omitempty"`     // legacy / custom wake
	Shutdown *CommandSpec `json:"shutdown,omitempty"` // fallback when no agent is connected
}

func (m *MachineConfig) host() string {
	if m.Address != "" {
		return m.Address
	}
	return m.Probe.Host
}

type StaticRelay struct {
	Name     string `json:"name"`
	Proto    string `json:"proto"`    // tcp | udp
	Listen   int    `json:"listen"`   // port on the orchestrator host
	Backend  string `json:"backend"`  // host:port
	Machine  string `json:"machine"`  // machine to keep awake
	Protocol string `json:"protocol"` // raw | minecraft
	HoldMs   int64  `json:"holdMs"`
	IdleMs   int64  `json:"idleMs"`
}

type Config struct {
	Listen      string            `json:"listen"`
	WakeListen  string            `json:"wakeListen"`
	RelayBind   string            `json:"relayBind"`
	APIToken    string            `json:"apiToken"`
	AgentTokens map[string]string `json:"agentTokens"`
	DataDir     string            `json:"dataDir"`
	Machines    []MachineConfig   `json:"machines"`
	Caddy       CaddyConfig       `json:"caddy"`
	Pihole      PiholeConfig      `json:"pihole"`
	Relays      []StaticRelay     `json:"relays"`
	// Legacy fields from the Node orchestrator.
	Host string `json:"host"`
	Port int    `json:"port"`
}

func loadConfig(path string) (Config, error) {
	var c Config
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Listen == "" {
		host, port := c.Host, c.Port
		if host == "" {
			host = "127.0.0.1"
		}
		if port == 0 {
			port = 3000
		}
		c.Listen = fmt.Sprintf("%s:%d", host, port)
	}
	if c.WakeListen == "" {
		c.WakeListen = "127.0.0.1:3001"
	}
	if c.RelayBind == "" {
		c.RelayBind = "0.0.0.0"
	}
	if c.DataDir == "" {
		c.DataDir = filepath.Join(filepath.Dir(path), "data")
	}
	if env := os.Getenv("ORCH_API_TOKEN"); env != "" {
		c.APIToken = env
	}
	if c.APIToken == "" || strings.HasPrefix(c.APIToken, "CHANGE_ME") {
		return c, errors.New("set apiToken (or ORCH_API_TOKEN) first")
	}
	seen := map[string]bool{}
	for i := range c.Machines {
		m := &c.Machines[i]
		if m.ID == "" || seen[m.ID] {
			return c, fmt.Errorf("machine id missing or duplicate: %q", m.ID)
		}
		seen[m.ID] = true
		if m.Name == "" {
			m.Name = m.ID
		}
		if m.IdleMs <= 0 {
			m.IdleMs = 600000
		}
		if m.Probe.Port == 0 {
			m.Probe.Port = 22
		}
	}
	c.Caddy.defaults(c.WakeListen)
	return c, nil
}

// ---------- model ----------

type Lease struct {
	ID        string `json:"id"`
	MachineID string `json:"machineId"`
	Service   string `json:"service,omitempty"`
	Key       string `json:"key,omitempty"`
	Owner     string `json:"owner"`
	CreatedAt int64  `json:"createdAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

type LocalLease struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

type Machine struct {
	MachineConfig
	Status         string
	IdleSince      int64
	NextWakeAt     int64
	WakeAt         int64
	NextShutdownAt int64
	AgentSeen      int64
	AgentVersion   string
	Local          []LocalLease
	SleepPending   bool
	online         bool
	lastHost       *HostStats
	hostAt         int64
	Usage          Sample
	MemTotal       int64
	History        []Sample
}

type AgentService struct {
	Name      string            `json:"name"`
	Container string            `json:"container"`
	Running   bool              `json:"running"`
	Labels    map[string]string `json:"labels"`
	RxBytes   int64             `json:"rxBytes"`
	TxBytes   int64             `json:"txBytes"`
	CPUNs     int64             `json:"cpuNs"`
	MemBytes  int64             `json:"memBytes"`
	MemLimit  int64             `json:"memLimit"`
	Logs      []string          `json:"logs,omitempty"`
}

// HostStats are cumulative whole-machine counters from the agent's /proc.
type HostStats struct {
	CPUTotal     uint64 `json:"cpuTotal"` // jiffies
	CPUIdle      uint64 `json:"cpuIdle"`
	CPUs         int    `json:"cpus"`
	MemTotal     int64  `json:"memTotal"`
	MemAvailable int64  `json:"memAvailable"`
	Iface        string `json:"iface"`
	RxBytes      int64  `json:"rxBytes"`
	TxBytes      int64  `json:"txBytes"`
}

type AgentReport struct {
	Version  string           `json:"version"`
	Services []AgentService   `json:"services"`
	Local    []LocalLease     `json:"local"`
	Events   []map[string]any `json:"events"`
	Host     *HostStats       `json:"host,omitempty"`
	// DockerError is set when the agent could not list containers (e.g. dockerd
	// is shutting down). The service list is then meaningless and must not clear the cache.
	DockerError string `json:"dockerError,omitempty"`
}

// Sample is one point of usage history for the UI graphs.
type Sample struct {
	T   int64   `json:"t"`
	CPU float64 `json:"cpu"` // percent; services: of one core, machines: of the whole box
	Mem int64   `json:"mem"`
	Rx  float64 `json:"rx"` // bytes/s
	Tx  float64 `json:"tx"`
}

const historyLen = 120 // ~10 min at one sample per 5s

func pushSample(h []Sample, s Sample) []Sample {
	if n := len(h); n > 0 && s.T-h[n-1].T < 4000 {
		h[n-1] = s // reports can come in bursts (long-poll); keep ~5s spacing
		return h
	}
	h = append(h, s)
	if len(h) > historyLen {
		h = append([]Sample(nil), h[len(h)-historyLen:]...)
	}
	return h
}

type Desired struct {
	Services map[string]string `json:"services"` // name -> running | stopped
	Sleep    bool              `json:"sleep"`
	WantLogs []string          `json:"wantLogs,omitempty"`
}

type persisted struct {
	Leases    []*Lease            `json:"leases"`
	Domains   []Domain            `json:"domains"`
	Overrides map[string]Override `json:"overrides"`
	Services  []*Service          `json:"services"`
}

type Orchestrator struct {
	cfg  Config
	log  *Logger
	mu   sync.Mutex
	path string

	machines  map[string]*Machine
	order     []string
	leases    map[string]*Lease
	services  map[string]*Service
	domains   []Domain
	overrides map[string]Override

	relay   *Relay
	changed chan struct{} // closed on every lease/desired-state change (agent long-poll)
	dirty   chan struct{}
	kick    chan struct{}
	routes  chan struct{}

	applyMu    sync.Mutex
	lastCaddy  string
	lastDNS    string
	conflicts  map[string]bool
	labelErrs  map[string]string
	throttle   map[string]int64 // last time (ms) of rate-limited actions: legacy WoL per MAC, "warn:<site>" logs
	ticking    sync.Mutex
	httpClient *http.Client
}

func newOrchestrator(cfg Config) *Orchestrator {
	o := &Orchestrator{
		cfg:        cfg,
		machines:   map[string]*Machine{},
		leases:     map[string]*Lease{},
		services:   map[string]*Service{},
		overrides:  map[string]Override{},
		changed:    make(chan struct{}),
		dirty:      make(chan struct{}, 1),
		kick:       make(chan struct{}, 1),
		routes:     make(chan struct{}, 1),
		conflicts:  map[string]bool{},
		labelErrs:  map[string]string{},
		throttle:   map[string]int64{},
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
	_ = os.MkdirAll(cfg.DataDir, 0o755)
	o.path = filepath.Join(cfg.DataDir, "state.json")
	o.log = NewLogger(filepath.Join(cfg.DataDir, "orchestrator.log"), 2000)
	for _, mc := range cfg.Machines {
		o.machines[mc.ID] = &Machine{MachineConfig: mc, Status: "unknown"}
		o.order = append(o.order, mc.ID)
	}
	o.relay = newRelay(o)
	return o
}

func runOrchestrator(args []string) {
	fs := flag.NewFlagSet("orchestrator", flag.ExitOnError)
	cfgPath := fs.String("config", "/config/config.json", "config file")
	_ = fs.Parse(args)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}
	o := newOrchestrator(cfg)
	if err := o.restore(); err != nil {
		fmt.Fprintln(os.Stderr, "state:", err)
		os.Exit(1)
	}

	go o.saver()
	go o.loop()
	go o.healthLoop()
	go o.routeLoop()
	o.routesChanged()

	wake := &http.Server{Addr: cfg.WakeListen, Handler: o.wakeHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := wake.ListenAndServe(); err != nil {
			o.log.Log("error", "wake_listener_failed", "error", err)
		}
	}()

	o.log.Log("info", "server_started", "listen", cfg.Listen, "wakeListen", cfg.WakeListen, "version", version)
	api := &http.Server{Addr: cfg.Listen, Handler: o.apiHandler(), ReadHeaderTimeout: 10 * time.Second}
	if err := api.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// ---------- persistence ----------

func (o *Orchestrator) restore() error {
	data, err := os.ReadFile(o.path)
	if err == nil {
		var p persisted
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		now := nowMs()
		for _, l := range p.Leases {
			if o.machines[l.MachineID] != nil && l.ExpiresAt > now {
				o.leases[l.ID] = l
			}
		}
		o.domains = p.Domains
		if p.Overrides != nil {
			o.overrides = p.Overrides
		}
		for _, s := range p.Services {
			if o.machines[s.Machine] != nil {
				s.Running, s.Ready, s.RunningSince = false, false, 0
				o.services[s.ID] = s
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// One-time import of the old registrar's domains.json.
	if len(o.domains) == 0 && o.cfg.Caddy.ImportDomains != "" {
		if raw, err := os.ReadFile(o.cfg.Caddy.ImportDomains); err == nil {
			var list []Domain
			if err := json.Unmarshal(raw, &list); err == nil {
				for _, d := range list {
					if v, err := validateDomain(d); err == nil {
						o.domains = append(o.domains, v)
					}
				}
				o.log.Log("info", "domains_imported", "count", len(o.domains), "from", o.cfg.Caddy.ImportDomains)
				o.markDirtyLocked()
			}
		}
	}
	return nil
}

func (o *Orchestrator) markDirtyLocked() {
	select {
	case o.dirty <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) saver() {
	for range o.dirty {
		time.Sleep(300 * time.Millisecond)
		o.mu.Lock()
		p := persisted{Domains: o.domains, Overrides: o.overrides}
		for _, l := range o.leases {
			p.Leases = append(p.Leases, l)
		}
		for _, s := range o.services {
			p.Services = append(p.Services, s)
		}
		sort.Slice(p.Leases, func(i, j int) bool { return p.Leases[i].CreatedAt < p.Leases[j].CreatedAt })
		sort.Slice(p.Services, func(i, j int) bool { return p.Services[i].ID < p.Services[j].ID })
		data, err := json.MarshalIndent(p, "", "  ")
		o.mu.Unlock()
		if err == nil {
			err = writeFileAtomic(o.path, data)
		}
		if err != nil {
			o.log.Log("error", "save_failed", "error", err)
		}
	}
}

// notifyLocked wakes agents that are long-polling for a desired-state change.
func (o *Orchestrator) notifyLocked() {
	close(o.changed)
	o.changed = make(chan struct{})
}

func (o *Orchestrator) Kick() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// ---------- leases ----------

func clampDur(ms int64) int64 {
	if ms < 10000 {
		return 10000
	}
	if ms > 86400000 {
		return 86400000
	}
	return ms
}

// ensureLeaseLocked creates or extends the lease identified by (machine, key).
// Internal lease sources (relay, http wake, activity, local sessions) all use it,
// so repeated signals never pile up duplicate leases.
func (o *Orchestrator) ensureLeaseLocked(machine, service, key, owner string, durMs int64) *Lease {
	now := nowMs()
	durMs = clampDur(durMs)
	for _, l := range o.leases {
		if l.MachineID == machine && l.Key == key {
			if now+durMs > l.ExpiresAt {
				l.ExpiresAt = now + durMs
				o.markDirtyLocked()
			}
			return l
		}
	}
	return o.createLeaseLocked(machine, service, key, owner, durMs)
}

func (o *Orchestrator) createLeaseLocked(machine, service, key, owner string, durMs int64) *Lease {
	now := nowMs()
	l := &Lease{ID: newID(), MachineID: machine, Service: service, Key: key, Owner: owner, CreatedAt: now, ExpiresAt: now + durMs}
	o.leases[l.ID] = l
	if m := o.machines[machine]; m != nil {
		m.IdleSince = 0
		m.NextWakeAt = 0
		m.SleepPending = false
		if !m.online {
			o.Kick()
		}
	}
	if s := o.services[service]; s != nil && !s.Ready && s.WakeRequestedAt == 0 {
		s.WakeRequestedAt = now
	}
	o.log.Log("info", "lease_created", "leaseId", l.ID, "machineId", machine, "owner", owner, "service", service, "key", key)
	o.markDirtyLocked()
	o.notifyLocked()
	return l
}

func (o *Orchestrator) deleteLeaseLocked(l *Lease, event string) {
	delete(o.leases, l.ID)
	o.log.Log("info", event, "leaseId", l.ID, "machineId", l.MachineID, "owner", l.Owner, "service", l.Service)
	o.markDirtyLocked()
	o.notifyLocked()
}

func (o *Orchestrator) leasesWhereLocked(f func(*Lease) bool) []*Lease {
	out := []*Lease{}
	for _, l := range o.leases {
		if f(l) {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// machineHeldLocked: a machine must stay on while it has leases or pinned services.
// With forWake, local leases (sessions, screen/tmux, GPU, hold file) are ignored: they
// describe a running machine and must never switch an offline one back on.
func (o *Orchestrator) machineHeldLocked(id string, forWake ...bool) bool {
	wake := len(forWake) > 0 && forWake[0]
	for _, l := range o.leases {
		if l.MachineID == id && !(wake && strings.HasPrefix(l.Key, "local:")) {
			return true
		}
	}
	for _, s := range o.services {
		if s.Machine == id && s.Mode == "pinned" {
			return true
		}
	}
	return false
}

func (o *Orchestrator) serviceShouldRunLocked(s *Service) bool {
	if s.Mode != "ondemand" {
		return true
	}
	for _, l := range o.leases {
		if l.Service == s.ID {
			return true
		}
	}
	return false
}

func (o *Orchestrator) agentFreshLocked(m *Machine) bool {
	return m.AgentSeen > 0 && nowMs()-m.AgentSeen < 20000
}

// ---------- reconcile loop ----------

func (o *Orchestrator) loop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	o.tick()
	for {
		select {
		case <-t.C:
		case <-o.kick:
		}
		o.tick()
	}
}

type powerAction struct {
	m    MachineConfig
	wake bool
}

func (o *Orchestrator) tick() {
	if !o.ticking.TryLock() {
		return
	}
	defer o.ticking.Unlock()

	o.mu.Lock()
	now := nowMs()
	for _, l := range o.leases {
		if l.ExpiresAt <= now {
			o.deleteLeaseLocked(l, "lease_expired")
		}
	}
	o.relayActivityLocked()
	probes := map[string]MachineConfig{}
	for id, m := range o.machines {
		probes[id] = m.MachineConfig
	}
	o.mu.Unlock()

	results := map[string]bool{}
	var rmu sync.Mutex
	var wg sync.WaitGroup
	for id, mc := range probes {
		wg.Add(1)
		go func(id string, mc MachineConfig) {
			defer wg.Done()
			ok := probeTCP(mc.Probe.Host, mc.Probe.Port, 2*time.Second)
			rmu.Lock()
			results[id] = ok
			rmu.Unlock()
		}(id, mc)
	}
	wg.Wait()

	var actions []powerAction
	o.mu.Lock()
	for _, id := range o.order {
		m := o.machines[id]
		online := results[id] || o.agentFreshLocked(m)
		if a := o.decideLocked(m, online); a != nil {
			actions = append(actions, *a)
		}
	}
	o.mu.Unlock()

	for _, a := range actions {
		go o.runPower(a)
	}
}

func (o *Orchestrator) decideLocked(m *Machine, online bool) *powerAction {
	now := nowMs()
	if online != m.online {
		m.online = online
		if online {
			o.log.Log("info", "machine_online", "machineId", m.ID)
			if m.WakeAt > 0 {
				o.log.Log("info", "machine_boot_latency", "machineId", m.ID, "ms", now-m.WakeAt)
				m.WakeAt = 0
			}
		} else {
			o.log.Log("info", "machine_offline", "machineId", m.ID)
			m.lastHost, m.Usage = nil, Sample{}
			// Local leases only mean something while the machine runs. If it went down
			// (e.g. you shut it down at the desk), that's fine: drop them, don't re-wake.
			for _, l := range o.leasesWhereLocked(func(l *Lease) bool {
				return l.MachineID == m.ID && strings.HasPrefix(l.Key, "local:")
			}) {
				o.deleteLeaseLocked(l, "lease_dropped_offline")
			}
			for _, s := range o.services {
				if s.Machine == m.ID {
					s.Ready, s.Running, s.RunningSince = false, false, 0
				}
			}
		}
	}
	if online {
		m.Status = "online"
	} else {
		m.Status = "offline"
	}

	held := o.machineHeldLocked(m.ID, !online)
	switch {
	case held:
		m.IdleSince = 0
		m.SleepPending = false
		if !online {
			if now >= m.NextWakeAt {
				// One wake, then silence for longer than a full boot. Magic packets that
				// arrive while the NIC hands over from standby to the driver can leave
				// e1000e stuck at its 10 Mbps standby link.
				m.NextWakeAt = now + 120000
				if m.WakeAt == 0 {
					m.WakeAt = now
				}
				m.Status = "starting"
				o.log.Log("info", "wake_requested", "machineId", m.ID)
				return &powerAction{m: m.MachineConfig, wake: true}
			}
			if m.WakeAt > 0 && now-m.WakeAt < 180000 {
				m.Status = "starting"
			}
		}
	case online && !m.AlwaysOn:
		if m.IdleSince == 0 {
			m.IdleSince = now
		}
		if now-m.IdleSince >= m.IdleMs && now >= m.NextShutdownAt {
			if o.agentFreshLocked(m) {
				// Fenced shutdown: the agent gets sleep=true only in a report
				// response computed while no lease exists.
				if !m.SleepPending {
					m.SleepPending = true
					o.log.Log("info", "shutdown_requested", "machineId", m.ID, "via", "agent")
					o.notifyLocked()
				}
				m.Status = "stopping"
			} else if m.Shutdown != nil {
				m.Status = "stopping"
				m.NextShutdownAt = now + 60000
				o.log.Log("info", "shutdown_requested", "machineId", m.ID, "via", "command")
				return &powerAction{m: m.MachineConfig}
			}
		}
	default:
		m.IdleSince = 0
		m.SleepPending = false
	}
	if !online && !held {
		m.WakeAt = 0
	}
	return nil
}

func (o *Orchestrator) runPower(a powerAction) {
	if a.wake {
		if err := wakeMachine(a.m); err != nil {
			o.log.Log("error", "wake_failed", "machineId", a.m.ID, "error", err)
		} else {
			o.log.Log("info", "wake_command_sent", "machineId", a.m.ID)
		}
		return
	}
	if _, err := runCommand(a.m.Shutdown, 15*time.Second); err != nil {
		o.log.Log("error", "shutdown_failed", "machineId", a.m.ID, "error", err)
	} else {
		o.log.Log("info", "shutdown_command_sent", "machineId", a.m.ID, "via", "command")
	}
}

func wakeMachine(m MachineConfig) error {
	mac := m.MAC
	// Old configs used {"command":"wakeonlan","args":["MAC"]}: handle natively.
	if mac == "" && m.Wake != nil && m.Wake.Command == "wakeonlan" && len(m.Wake.Args) == 1 {
		mac = m.Wake.Args[0]
	}
	if mac != "" {
		return sendWoL(mac, m.Broadcast)
	}
	if m.Wake != nil {
		_, err := runCommand(m.Wake, 15*time.Second)
		return err
	}
	return errors.New("no mac or wake command configured")
}

func sendWoL(mac, target string) error {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return fmt.Errorf("invalid MAC %q", mac)
	}
	if target == "" {
		target = "255.255.255.255:9"
	} else if !strings.Contains(target, ":") {
		target += ":9"
	}
	pkt := make([]byte, 0, 102)
	for i := 0; i < 6; i++ {
		pkt = append(pkt, 0xff)
	}
	for i := 0; i < 16; i++ {
		pkt = append(pkt, hw...)
	}
	conn, err := net.Dial("udp4", target) // Go sets SO_BROADCAST on UDP sockets
	if err != nil {
		return err
	}
	defer conn.Close()
	for i := 0; i < 3; i++ { // magic packets are cheap; send a few
		if _, err := conn.Write(pkt); err != nil {
			return err
		}
	}
	return nil
}

func runCommand(spec *CommandSpec, timeout time.Duration) (string, error) {
	if spec == nil || spec.Command == "" {
		return "", errors.New("invalid command configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, spec.Command, spec.Args...).CombinedOutput()
	s := string(out)
	if len(s) > 4096 {
		s = s[len(s)-4096:]
	}
	if err != nil {
		return s, fmt.Errorf("%v: %s", err, strings.TrimSpace(s))
	}
	return s, nil
}

func probeTCP(host string, port int, timeout time.Duration) bool {
	if host == "" {
		return false
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), timeout)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// ---------- agent reports ----------

func (o *Orchestrator) ingestLocked(machineID string, rep AgentReport) {
	m := o.machines[machineID]
	now := nowMs()
	if m.AgentSeen == 0 || now-m.AgentSeen > 60000 {
		o.log.Log("info", "agent_connected", "machineId", machineID, "version", rep.Version)
	}
	m.AgentSeen, m.AgentVersion, m.Local = now, rep.Version, rep.Local
	if !m.online {
		o.decideLocked(m, true)
	}

	before := o.routeSignatureLocked()
	seen := map[string]bool{}
	if rep.DockerError == "" && len(rep.Services) == 0 {
		// An empty list is what a machine reports while Docker shuts down. Never let it
		// wipe the cache: routes must survive so the machine can be woken again.
		for _, s := range o.services {
			if s.Machine == machineID {
				rep.DockerError = "empty container list"
				break
			}
		}
	}
	if rep.DockerError != "" {
		// Keep the cached services (and their routes) exactly as they are.
		for id, s := range o.services {
			if s.Machine == machineID {
				seen[id] = true
			}
		}
		rep.Services = nil
	}
	for _, as := range rep.Services {
		ns, err := parseService(machineID, as.Name, as.Container, as.Labels, o.cfg.Caddy)
		key := machineID + "/" + as.Name
		if err != nil {
			if o.labelErrs[key] != err.Error() {
				o.labelErrs[key] = err.Error()
				o.log.Log("warn", "service_label_error", "machineId", machineID, "container", as.Container, "error", err)
			}
			continue
		}
		delete(o.labelErrs, key)
		old := o.services[ns.ID]
		if old != nil {
			ns.Ready, ns.lastCheck, ns.RunningSince = old.Ready, old.lastCheck, old.RunningSince
			ns.LastRx, ns.LastRxAt, ns.WakeRequestedAt = old.LastRx, old.LastRxAt, old.WakeRequestedAt
			ns.Logs, ns.LogsAt, ns.wantLogsUntil, ns.quietUntil = old.Logs, old.LogsAt, old.wantLogsUntil, old.quietUntil
			ns.LastTx, ns.LastCPU, ns.Usage, ns.MemLimit, ns.History = old.LastTx, old.LastCPU, old.Usage, old.MemLimit, old.History
			ns.window = old.window
		} else {
			o.log.Log("info", "service_discovered", "service", ns.ID, "mode", ns.Mode)
		}
		ns.Running = as.Running
		if as.Running && ns.RunningSince == 0 {
			ns.RunningSince = now
		}
		if !as.Running {
			ns.RunningSince, ns.Ready = 0, false
		}
		// Usage rates from cumulative counters, then activity thresholds.
		if !as.Running {
			ns.Usage, ns.window = Sample{T: now}, nil
		} else if elapsed := now - ns.LastRxAt; ns.LastRxAt > 0 && elapsed > 0 &&
			as.RxBytes >= ns.LastRx && as.TxBytes >= ns.LastTx && as.CPUNs >= ns.LastCPU {
			u := Sample{T: now, Mem: as.MemBytes,
				Rx:  float64(as.RxBytes-ns.LastRx) * 1000 / float64(elapsed),
				Tx:  float64(as.TxBytes-ns.LastTx) * 1000 / float64(elapsed),
				CPU: float64(as.CPUNs-ns.LastCPU) / float64(elapsed*1e6) * 100}
			ns.Usage, ns.MemLimit = u, as.MemLimit
			ns.History = pushSample(ns.History, u)
			// Only judge activity while the service should run, and not during its first minute:
			// startup/shutdown work (migrations, workers stopping) must not lease itself.
			if rxMin, cpuAvg, ok := ns.windowRates(now, as.RxBytes, as.CPUNs); ok && now > ns.quietUntil &&
				o.serviceShouldRunLocked(ns) && now-ns.RunningSince >= 60000 {
				if reason := ns.activeReason(rxMin, cpuAvg, as.MemBytes); reason != "" {
					o.ensureLeaseLocked(machineID, ns.ID, "activity:"+ns.ID, "activity:"+reason, ns.IdleMs)
				}
			}
		}
		ns.LastRx, ns.LastTx, ns.LastCPU, ns.LastRxAt = as.RxBytes, as.TxBytes, as.CPUNs, now
		if as.Logs != nil {
			ns.Logs, ns.LogsAt = as.Logs, now
		}
		ns.ReportedAt = now
		o.services[ns.ID] = ns
		seen[ns.ID] = true
	}
	for id, s := range o.services {
		if s.Machine == machineID && !seen[id] {
			delete(o.services, id)
			o.log.Log("info", "service_removed", "service", id)
		}
	}
	if h := rep.Host; h != nil {
		if p := m.lastHost; p != nil && h.CPUTotal > p.CPUTotal && now > m.hostAt {
			el := float64(now - m.hostAt)
			u := Sample{T: now, Mem: h.MemTotal - h.MemAvailable,
				CPU: (1 - float64(h.CPUIdle-p.CPUIdle)/float64(h.CPUTotal-p.CPUTotal)) * 100}
			if h.Iface == p.Iface && h.RxBytes >= p.RxBytes && h.TxBytes >= p.TxBytes {
				u.Rx = float64(h.RxBytes-p.RxBytes) * 1000 / el
				u.Tx = float64(h.TxBytes-p.TxBytes) * 1000 / el
			}
			m.Usage, m.MemTotal = u, h.MemTotal
			m.History = pushSample(m.History, u)
		}
		m.lastHost, m.hostAt = h, now
	}
	for _, ll := range rep.Local {
		reason := ll.Reason
		if reason == "" {
			reason = ll.Key
		}
		o.ensureLeaseLocked(machineID, "", "local:"+ll.Key, "local:"+reason, 45000)
	}
	for _, ev := range rep.Events {
		ev["machineId"] = machineID
		ev["source"] = "agent"
		o.log.Write(ev)
	}
	if o.routeSignatureLocked() != before {
		o.routesChanged()
	}
	o.markDirtyLocked()
}

func (o *Orchestrator) desiredLocked(machineID string) Desired {
	m := o.machines[machineID]
	now := nowMs()
	d := Desired{Services: map[string]string{}}
	for _, s := range o.services {
		if s.Machine != machineID {
			continue
		}
		if o.serviceShouldRunLocked(s) {
			d.Services[s.Name] = "running"
		} else {
			d.Services[s.Name] = "stopped"
		}
		if s.wantLogsUntil > now {
			d.WantLogs = append(d.WantLogs, s.Name)
		}
	}
	if m.SleepPending {
		m.SleepPending = false
		if !o.machineHeldLocked(machineID) {
			d.Sleep = true
			m.NextShutdownAt = now + 120000
			m.Status = "stopping"
			o.log.Log("info", "shutdown_command_sent", "machineId", machineID, "via", "agent")
		}
	}
	return d
}

func needsAction(d Desired, rep AgentReport) bool {
	running := map[string]bool{}
	hasLogs := map[string]bool{}
	for _, s := range rep.Services {
		running[s.Name] = s.Running
		hasLogs[s.Name] = s.Logs != nil
	}
	for name, st := range d.Services {
		if (st == "running") != running[name] {
			return true
		}
	}
	for _, n := range d.WantLogs {
		if !hasLogs[n] {
			return true
		}
	}
	return d.Sleep
}

// ---------- health ----------

func (o *Orchestrator) healthLoop() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	type job struct {
		id, spec, host string
		runningFor     time.Duration
	}
	for range t.C {
		now := nowMs()
		var jobs []job
		o.mu.Lock()
		for _, s := range o.services {
			m := o.machines[s.Machine]
			if m == nil || !m.online || !s.Running {
				s.Ready = false
				continue
			}
			// Poll hard while someone is waiting for this service, gently otherwise.
			due := int64(2000)
			switch {
			case s.Ready:
				due = 15000
			case s.WakeRequestedAt > 0 || now-s.RunningSince < 120000:
				due = 500
			}
			if now-s.lastCheck >= due {
				s.lastCheck = now
				jobs = append(jobs, job{s.ID, s.Health, m.host(), time.Duration(now-s.RunningSince) * time.Millisecond})
			}
		}
		o.mu.Unlock()
		for _, j := range jobs {
			go func(j job) {
				ok := checkHealth(j.spec, j.host, j.runningFor)
				o.mu.Lock()
				defer o.mu.Unlock()
				s := o.services[j.id]
				if s == nil || ok == s.Ready {
					return
				}
				s.Ready = ok
				if ok {
					kv := []any{"service", s.ID}
					if s.WakeRequestedAt > 0 {
						kv = append(kv, "wakeLatencyMs", nowMs()-s.WakeRequestedAt)
						s.WakeRequestedAt = 0
					}
					o.log.Log("info", "service_ready", kv...)
				} else {
					o.log.Log("warn", "service_unready", "service", s.ID)
				}
			}(j)
		}
	}
}
