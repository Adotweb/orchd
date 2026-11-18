package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The agent runs on every machine (as a container). It reports orch.* labelled
// containers and local activity to the orchestrator, and converges containers
// to the desired state it gets back. No code ever travels over the wire: the
// orchestrator can only say "service X running/stopped" and "sleep now".

type agentConfig struct {
	URL, Token, Machine string
	Socket              string
	Interval            time.Duration
	Providers           string
	SleepCommand        string
	UtmpPath            string
	SessionsPath        string
	ProcPath            string
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type Agent struct {
	cfg       agentConfig
	docker    *Docker
	http      *http.Client
	providers []provider
	mu        sync.Mutex
	events    []map[string]any
	inflight  map[string]bool
	lastAct   map[string]time.Time
	wantLogs  map[string]bool
}

func runAgent() {
	cfg := agentConfig{
		URL:          strings.TrimRight(envOr("ORCH_URL", "http://127.0.0.1:3000"), "/"),
		Token:        os.Getenv("AGENT_TOKEN"),
		Machine:      os.Getenv("MACHINE_ID"),
		Socket:       envOr("DOCKER_SOCK", "/var/run/docker.sock"),
		Interval:     parseDur(os.Getenv("AGENT_INTERVAL"), 5*time.Second),
		Providers:    envOr("AGENT_PROVIDERS", "utmp"),
		SleepCommand: envOr("SLEEP_COMMAND", "nsenter -t 1 -m -u -i -n -p -- systemctl poweroff"),
		UtmpPath:     envOr("UTMP_PATH", "/host/utmp"),
		SessionsPath: envOr("SESSIONS_PATH", "/host/run/systemd/sessions"),
		ProcPath:     envOr("PROC_PATH", "/proc"),
	}
	if cfg.Token == "" || cfg.Machine == "" {
		fmt.Fprintln(os.Stderr, "AGENT_TOKEN and MACHINE_ID are required")
		os.Exit(1)
	}
	a := &Agent{
		cfg: cfg, docker: newDocker(cfg.Socket),
		http:     &http.Client{Timeout: cfg.Interval + 40*time.Second},
		inflight: map[string]bool{}, lastAct: map[string]time.Time{}, wantLogs: map[string]bool{},
	}
	a.providers = parseProviders(cfg)
	a.event("info", "agent_started", "version", version, "providers", cfg.Providers)
	a.loop()
}

func (a *Agent) event(level, name string, kv ...any) {
	rec := map[string]any{"time": time.Now().UTC().Format(time.RFC3339Nano), "level": level, "event": name}
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		v := kv[i+1]
		if e, ok := v.(error); ok {
			v = e.Error()
		}
		rec[k] = v
	}
	b, _ := json.Marshal(rec)
	fmt.Println(string(b))
	a.mu.Lock()
	if len(a.events) < 500 {
		a.events = append(a.events, rec)
	}
	a.mu.Unlock()
}

func (a *Agent) loop() {
	var backoff time.Duration
	for {
		start := time.Now()
		containers, err := a.docker.managed()
		rep := a.collect(containers)
		if err != nil {
			a.event("error", "docker_list_failed", "error", err)
			rep.DockerError = err.Error()
		}
		d, err := a.post(rep, a.cfg.Interval)
		if err != nil {
			// Orchestrator unreachable: change nothing locally, just retry.
			backoff = min(max(backoff*2, time.Second), 30*time.Second)
			fmt.Fprintln(os.Stderr, "report failed:", err)
			a.requeue(rep.Events)
			time.Sleep(backoff)
			continue
		}
		backoff = 0
		acted := a.apply(d, containers)
		if d.Sleep {
			a.sleep()
		}
		a.mu.Lock()
		pending := len(a.inflight) > 0
		a.mu.Unlock()
		// The server long-polls, so a fast answer means "act now". If we could not act
		// (cooldown) don't spin; if our own start/stop is still running, re-report soon.
		switch {
		case pending || acted:
			if time.Since(start) < 150*time.Millisecond {
				time.Sleep(150 * time.Millisecond)
			}
		case time.Since(start) < time.Second:
			time.Sleep(a.cfg.Interval)
		}
	}
}

func (a *Agent) collect(cs []container) AgentReport {
	rep := AgentReport{Version: version, Services: []AgentService{}, Local: []LocalLease{}}
	a.mu.Lock()
	want := a.wantLogs
	a.wantLogs = map[string]bool{}
	rep.Events, a.events = a.events, nil
	a.mu.Unlock()

	for _, c := range cs {
		s := AgentService{Name: c.name(), Container: c.shortName(), Running: c.State == "running", Labels: c.Labels}
		if s.Running {
			if st, err := a.docker.stats(c.ID); err == nil {
				s.RxBytes, s.TxBytes, s.CPUNs, s.MemBytes, s.MemLimit = st.rx, st.tx, st.cpuNs, st.mem, st.memLimit
			}
		}
		if want[s.Name] || want[c.Labels["orch.name"]] {
			if lines, err := a.docker.logs(c.ID, 200); err == nil {
				s.Logs = lines
			} else {
				s.Logs = []string{"(logs unavailable: " + err.Error() + ")"}
			}
		}
		rep.Services = append(rep.Services, s)
	}
	for _, p := range a.providers {
		rep.Local = append(rep.Local, p.check()...)
	}
	rep.Host = hostStats(a.cfg.ProcPath)
	return rep
}

// hostStats reads whole-machine counters from /proc. The agent runs with
// pid: host and network_mode: host, so these are the host's numbers.
func hostStats(proc string) *HostStats {
	h := &HostStats{}
	if b, err := os.ReadFile(filepath.Join(proc, "stat")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) > 4 && f[0] == "cpu" {
				for i, v := range f[1:] {
					var n uint64
					fmt.Sscan(v, &n)
					if i == 7 { // steal; guest columns are already included in user/nice
						h.CPUTotal += n
						break
					}
					h.CPUTotal += n
					if i == 3 || i == 4 { // idle + iowait
						h.CPUIdle += n
					}
				}
			} else if len(f) > 0 && strings.HasPrefix(f[0], "cpu") && f[0] != "cpu" {
				h.CPUs++
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(proc, "meminfo")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			var kb int64
			fmt.Sscan(f[1], &kb)
			switch f[0] {
			case "MemTotal:":
				h.MemTotal = kb * 1024
			case "MemAvailable:":
				h.MemAvailable = kb * 1024
			}
		}
	}
	// Count only the interface carrying the default route (vmbr0, eno1, ...),
	// so bridges and veths don't double-count the same traffic.
	if b, err := os.ReadFile(filepath.Join(proc, "net/route")); err == nil {
		for _, line := range strings.Split(string(b), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) > 2 && f[1] == "00000000" {
				h.Iface = f[0]
				break
			}
		}
	}
	if h.Iface != "" {
		if b, err := os.ReadFile(filepath.Join(proc, "net/dev")); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				name, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
				if !ok || name != h.Iface {
					continue
				}
				f := strings.Fields(rest)
				if len(f) >= 9 {
					fmt.Sscan(f[0], &h.RxBytes)
					fmt.Sscan(f[8], &h.TxBytes)
				}
			}
		}
	}
	return h
}

func (a *Agent) requeue(evs []map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(evs)+len(a.events) < 500 {
		a.events = append(evs, a.events...)
	}
}

func (a *Agent) post(rep AgentReport, wait time.Duration) (Desired, error) {
	var d Desired
	body, _ := json.Marshal(rep)
	u := fmt.Sprintf("%s/api/agent/report?wait=%d", a.cfg.URL, wait.Milliseconds())
	req, _ := http.NewRequest("POST", u, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Machine-Id", a.cfg.Machine)
	req.Header.Set("X-Agent-Token", a.cfg.Token)
	res, err := a.http.Do(req)
	if err != nil {
		return d, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return d, fmt.Errorf("orchestrator %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	err = json.NewDecoder(res.Body).Decode(&d)
	return d, err
}

// apply converges containers. Start/stop run async; repeating the same action
// on a container waits 20s, so one that refuses to start doesn't spin.
func (a *Agent) apply(d Desired, cs []container) bool {
	acted := false
	a.mu.Lock()
	for _, n := range d.WantLogs {
		a.wantLogs[n] = true
		acted = true
	}
	a.mu.Unlock()
	for _, c := range cs {
		want, ok := d.Services[c.name()]
		if !ok {
			continue
		}
		running := c.State == "running"
		var action string
		if want == "running" && !running {
			action = "start"
		} else if want == "stopped" && running {
			action = "stop"
		} else {
			continue
		}
		a.mu.Lock()
		busy := a.inflight[c.ID] || time.Since(a.lastAct[c.ID+action]) < 20*time.Second
		if !busy {
			a.inflight[c.ID] = true
			a.lastAct[c.ID+action] = time.Now()
		}
		a.mu.Unlock()
		if busy {
			continue
		}
		acted = true
		go func(c container, action string) {
			defer func() {
				a.mu.Lock()
				delete(a.inflight, c.ID)
				a.mu.Unlock()
			}()
			t := time.Now()
			var err error
			if action == "start" {
				err = a.docker.start(c.ID)
			} else {
				err = a.docker.stop(c.ID, c.Labels["orch.stopTimeout"])
			}
			if err != nil {
				a.event("error", "container_"+action+"_failed", "service", c.name(), "error", err)
			} else {
				a.event("info", "container_"+action, "service", c.name(), "ms", time.Since(t).Milliseconds())
			}
		}(c, action)
	}
	return acted
}

func (a *Agent) sleep() {
	var local []LocalLease
	for _, p := range a.providers {
		local = append(local, p.check()...)
	}
	if len(local) > 0 {
		a.event("warn", "sleep_refused", "reason", local[0].Key)
		return
	}
	a.event("info", "sleep_executing", "command", a.cfg.SleepCommand)
	_, _ = a.post(AgentReport{Version: version, Events: a.drain()}, 0) // flush the event before going dark
	f := strings.Fields(a.cfg.SleepCommand)
	if len(f) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, f[0], f[1:]...).CombinedOutput(); err != nil {
		a.event("error", "sleep_failed", "error", err, "output", strings.TrimSpace(string(out)))
	}
}

func (a *Agent) drain() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.events
	a.events = nil
	return e
}

// ---------- local lease providers ----------

type provider interface{ check() []LocalLease }

// AGENT_PROVIDERS="utmp,procs=screen|tmux,gpu,file=/host/run/orch.hold"
func parseProviders(cfg agentConfig) []provider {
	var out []provider
	for _, item := range strings.Split(cfg.Providers, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(item), "=")
		switch name {
		case "":
		case "desktop", "sessions":
			out = append(out, sessionProvider{path: cfg.SessionsPath, desktopOnly: name == "desktop"})
		case "utmp":
			out = append(out, utmpProvider{path: cfg.UtmpPath, proc: cfg.ProcPath})
		case "procs":
			out = append(out, procProvider{names: strings.Split(arg, "|"), proc: cfg.ProcPath})
		case "gpu":
			out = append(out, gpuProvider{})
		case "file":
			out = append(out, fileProvider{path: arg})
		default:
			fmt.Fprintln(os.Stderr, "unknown provider:", name)
		}
	}
	return out
}

// utmpProvider: logged-in users (SSH, consoles, most desktop sessions).
type utmpProvider struct{ path, proc string }

func (p utmpProvider) check() []LocalLease {
	data, err := os.ReadFile(p.path)
	if err != nil {
		return nil
	}
	const recSize = 384 // glibc struct utmp on x86_64 and aarch64
	var out []LocalLease
	seen := map[string]bool{}
	for off := 0; off+recSize <= len(data); off += recSize {
		r := data[off : off+recSize]
		if int16(binary.LittleEndian.Uint16(r[0:2])) != 7 { // USER_PROCESS
			continue
		}
		pid := int32(binary.LittleEndian.Uint32(r[4:8]))
		if _, err := os.Stat(filepath.Join(p.proc, fmt.Sprint(pid))); err != nil {
			continue // stale entry
		}
		line := cstr(r[8:40])
		user := cstr(r[44:76])
		key := "session:" + user + "@" + line
		if !seen[key] {
			seen[key] = true
			out = append(out, LocalLease{Key: key, Reason: "session " + user + " on " + line})
		}
	}
	return out
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// sessionProvider reads systemd-logind's session files (/run/systemd/sessions/*).
// "desktop": graphical sessions of real users (wayland/x11), not the login screen.
// "sessions": every user session, including SSH and text consoles.
// A locked screen still counts: the session is there, so the machine stays up.
type sessionProvider struct {
	path        string
	desktopOnly bool
}

func (p sessionProvider) check() []LocalLease {
	entries, err := os.ReadDir(p.path)
	if err != nil {
		return nil
	}
	var out []LocalLease
	seen := map[string]bool{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ref") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(p.path, e.Name()))
		if err != nil {
			continue
		}
		kv := map[string]string{}
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				kv[k] = v
			}
		}
		if kv["CLASS"] != "user" || (kv["STATE"] != "active" && kv["STATE"] != "online") {
			continue // greeter/login screen, or a session that is closing
		}
		typ := kv["TYPE"]
		graphical := typ == "wayland" || typ == "x11" || typ == "mir"
		if p.desktopOnly && !graphical {
			continue
		}
		kind := "session"
		if graphical {
			kind = "desktop"
		}
		key := kind + ":" + kv["USER"]
		if seen[key] {
			continue
		}
		seen[key] = true
		where := typ
		if kv["SEAT"] != "" {
			where = typ + " on " + kv["SEAT"]
		} else if kv["REMOTE_HOST"] != "" {
			where = typ + " from " + kv["REMOTE_HOST"]
		}
		out = append(out, LocalLease{Key: key, Reason: kind + " " + kv["USER"] + " (" + where + ")"})
	}
	return out
}

// procProvider: any process with a matching name (needs pid: host).
type procProvider struct {
	names []string
	proc  string
}

func (p procProvider) check() []LocalLease {
	want := map[string]bool{}
	for _, n := range p.names {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	entries, err := os.ReadDir(p.proc)
	if err != nil {
		return nil
	}
	found := map[string]bool{}
	for _, e := range entries {
		if e.Name()[0] < '0' || e.Name()[0] > '9' {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(p.proc, e.Name(), "comm"))
		if err != nil {
			continue
		}
		name := strings.TrimSpace(string(comm))
		if want[name] {
			found[name] = true
		}
	}
	var out []LocalLease
	for n := range found {
		out = append(out, LocalLease{Key: "proc:" + n, Reason: n + " running"})
	}
	return out
}

// gpuProvider: CUDA compute processes (needs nvidia-smi in the container).
type gpuProvider struct{}

func (gpuProvider) check() []LocalLease {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-compute-apps=pid,process_name", "--format=csv,noheader").Output()
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return nil
	}
	return []LocalLease{{Key: "gpu:compute", Reason: "GPU compute: " + strings.Fields(strings.ReplaceAll(string(out), ",", " "))[0]}}
}

// fileProvider: hold the machine while a file exists (`touch /run/orch.hold`).
type fileProvider struct{ path string }

func (p fileProvider) check() []LocalLease {
	if _, err := os.Stat(p.path); err != nil {
		return nil
	}
	return []LocalLease{{Key: "file:" + filepath.Base(p.path), Reason: "hold file " + p.path}}
}

// ---------- minimal Docker Engine API client over the unix socket ----------

type Docker struct{ c *http.Client }

func newDocker(sock string) *Docker {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	return &Docker{c: &http.Client{Transport: tr, Timeout: 90 * time.Second}}
}

type container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func (c container) name() string {
	if n := c.Labels["orch.name"]; n != "" {
		return n
	}
	if n := c.Labels["com.docker.compose.service"]; n != "" {
		return n
	}
	return c.shortName()
}

func (c container) shortName() string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID[:12]
}

func (d *Docker) do(method, path string, out any) error {
	req, _ := http.NewRequest(method, "http://docker"+path, nil)
	res, err := d.c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode != 304 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return fmt.Errorf("docker %s %s: %d %s", method, path, res.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

func (d *Docker) managed() ([]container, error) {
	f, _ := json.Marshal(map[string][]string{"label": {"orch.enable=true"}})
	var cs []container
	err := d.do("GET", "/containers/json?all=true&filters="+url.QueryEscape(string(f)), &cs)
	return cs, err
}

func (d *Docker) start(id string) error { return d.do("POST", "/containers/"+id+"/start", nil) }

func (d *Docker) stop(id, timeout string) error {
	t := int(parseDur(timeout, 30*time.Second).Seconds())
	return d.do("POST", fmt.Sprintf("/containers/%s/stop?t=%d", id, t), nil)
}

type containerStats struct {
	rx, tx, cpuNs, mem, memLimit int64
}

// stats returns cumulative counters; the orchestrator turns them into rates.
func (d *Docker) stats(id string) (containerStats, error) {
	var st struct {
		Networks map[string]struct {
			RxBytes int64 `json:"rx_bytes"`
			TxBytes int64 `json:"tx_bytes"`
		} `json:"networks"`
		CPU struct {
			Usage struct {
				Total int64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
		Memory struct {
			Usage int64            `json:"usage"`
			Limit int64            `json:"limit"`
			Stats map[string]int64 `json:"stats"`
		} `json:"memory_stats"`
	}
	var out containerStats
	if err := d.do("GET", "/containers/"+id+"/stats?stream=false&one-shot=true", &st); err != nil {
		return out, err
	}
	for _, n := range st.Networks { // host-network containers report nothing here
		out.rx += n.RxBytes
		out.tx += n.TxBytes
	}
	out.cpuNs = st.CPU.Usage.Total
	// Same as `docker stats`: usage minus reclaimable page cache.
	cache := st.Memory.Stats["inactive_file"]                // cgroup v2
	if v, ok := st.Memory.Stats["total_inactive_file"]; ok { // cgroup v1
		cache = v
	}
	out.mem = max(st.Memory.Usage-cache, 0)
	out.memLimit = st.Memory.Limit
	return out, nil
}

// logs returns the last n lines; demuxes the stream format used for non-TTY containers.
func (d *Docker) logs(id string, n int) ([]string, error) {
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://docker/containers/%s/logs?stdout=1&stderr=1&timestamps=1&tail=%d", id, n), nil)
	res, err := d.c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var text bytes.Buffer
	if len(raw) >= 8 && raw[0] <= 2 && raw[1] == 0 && raw[2] == 0 && raw[3] == 0 {
		for len(raw) >= 8 {
			size := int(binary.BigEndian.Uint32(raw[4:8]))
			raw = raw[8:]
			if size > len(raw) {
				size = len(raw)
			}
			text.Write(raw[:size])
			raw = raw[size:]
		}
	} else {
		text.Write(raw)
	}
	lines := strings.Split(strings.TrimRight(text.String(), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{}, nil
	}
	return lines, nil
}
