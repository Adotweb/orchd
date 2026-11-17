package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type RelayRoute struct {
	Key      string `json:"key"` // proto:listen
	Name     string `json:"name"`
	Proto    string `json:"proto"`
	Listen   int    `json:"listen"`
	Backend  string `json:"backend"`
	Service  string `json:"service,omitempty"`
	Machine  string `json:"machine"`
	Protocol string `json:"protocol"`
	HoldMs   int64  `json:"holdMs"`
	IdleMs   int64  `json:"idleMs"`
}

type routeStats struct {
	active     atomic.Int64 // connections that count as usage
	conns      atomic.Int64 // all open connections / udp sessions
	total      atomic.Int64
	bytes      atomic.Int64
	lastPacket atomic.Int64
	lastTouch  atomic.Int64
}

type listener struct {
	route  atomic.Pointer[RelayRoute]
	stats  routeStats
	closer io.Closer
	udp    *udpState
}

type Relay struct {
	o  *Orchestrator
	mu sync.Mutex
	ls map[string]*listener
}

func newRelay(o *Orchestrator) *Relay { return &Relay{o: o, ls: map[string]*listener{}} }

// Reconcile opens/closes listeners so they match the given routes.
func (r *Relay) Reconcile(routes []RelayRoute) {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := map[string]RelayRoute{}
	for _, rt := range routes {
		want[rt.Key] = rt
	}
	for key, l := range r.ls {
		if _, ok := want[key]; !ok {
			l.closer.Close()
			delete(r.ls, key)
			r.o.log.Log("info", "relay_closed", "route", key)
		}
	}
	for key, rt := range want {
		rt := rt
		if l, ok := r.ls[key]; ok {
			l.route.Store(&rt)
			continue
		}
		l := &listener{}
		l.route.Store(&rt)
		addr := net.JoinHostPort(r.o.cfg.RelayBind, fmt.Sprint(rt.Listen))
		var err error
		if rt.Proto == "tcp" {
			var ln net.Listener
			if ln, err = net.Listen("tcp", addr); err == nil {
				l.closer = ln
				go r.acceptLoop(l, ln)
			}
		} else {
			var pc *net.UDPConn
			ua, _ := net.ResolveUDPAddr("udp", addr)
			if pc, err = net.ListenUDP("udp", ua); err == nil {
				l.closer = pc
				l.udp = &udpState{pc: pc, sess: map[string]*udpSess{}, done: make(chan struct{})}
				go r.udpLoop(l)
				go r.udpJanitor(l)
			}
		}
		if err != nil {
			r.o.log.Log("error", "relay_listen_failed", "route", key, "error", err)
			continue
		}
		r.ls[key] = l
		r.o.log.Log("info", "relay_listening", "route", key, "backend", rt.Backend, "name", rt.Name, "protocol", rt.Protocol)
	}
}

type RelayInfo struct {
	RelayRoute
	Active     int64 `json:"active"`
	Conns      int64 `json:"conns"`
	Total      int64 `json:"total"`
	Bytes      int64 `json:"bytes"`
	LastPacket int64 `json:"lastPacket"`
}

func (r *Relay) Info() []RelayInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []RelayInfo{}
	for _, l := range r.ls {
		out = append(out, RelayInfo{RelayRoute: *l.route.Load(), Active: l.stats.active.Load(), Conns: l.stats.conns.Load(),
			Total: l.stats.total.Load(), Bytes: l.stats.bytes.Load(), LastPacket: l.stats.lastPacket.Load()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// relayActivityLocked renews leases for routes that are in use. Called each tick.
func (o *Orchestrator) relayActivityLocked() {
	now := nowMs()
	for _, ri := range o.relay.Info() {
		if ri.Active > 0 || (ri.Proto == "udp" && now-ri.LastPacket < 30000) {
			o.ensureLeaseLocked(ri.Machine, ri.Service, "relay:"+ri.Key, "relay:"+ri.Name, ri.IdleMs)
		}
	}
}

// state reports whether the backend can take traffic and whether a wake is underway.
func (r *Relay) state(rt *RelayRoute) (ready, waking bool) {
	o := r.o
	o.mu.Lock()
	defer o.mu.Unlock()
	m := o.machines[rt.Machine]
	if m == nil {
		return false, false
	}
	if rt.Service != "" {
		s := o.services[rt.Service]
		ready = m.online && s != nil && s.Ready
	} else {
		ready = m.online
	}
	for _, l := range o.leases {
		if l.MachineID == rt.Machine && (rt.Service == "" || l.Service == rt.Service) {
			waking = true
			break
		}
	}
	return
}

func (r *Relay) touch(l *listener, rt *RelayRoute) {
	now := nowMs()
	if now-l.stats.lastTouch.Load() < 3000 {
		return
	}
	l.stats.lastTouch.Store(now)
	r.o.mu.Lock()
	r.o.ensureLeaseLocked(rt.Machine, rt.Service, "relay:"+rt.Key, "relay:"+rt.Name, rt.IdleMs)
	r.o.mu.Unlock()
}

// ---------- TCP ----------

func (r *Relay) acceptLoop(l *listener, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return // listener closed
		}
		go r.handleTCP(l, c)
	}
}

func (r *Relay) handleTCP(l *listener, c net.Conn) {
	defer c.Close()
	rt := l.route.Load()
	l.stats.conns.Add(1)
	l.stats.total.Add(1)
	defer l.stats.conns.Add(-1)

	h := protocolFor(rt.Protocol)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	p, err := h.Peek(c)
	if err != nil {
		return
	}
	ready, waking := r.state(rt)
	if !ready {
		if p.Wake {
			r.touch(l, rt)
			waking = true
		}
		if h.Waiting(c, p, waking) {
			return // protocol answered the client itself (e.g. fake MC status)
		}
		if !p.Wake {
			return
		}
		start := time.Now()
		deadline := start.Add(time.Duration(rt.HoldMs) * time.Millisecond)
		for !ready {
			if time.Now().After(deadline) {
				r.o.log.Log("warn", "relay_hold_timeout", "route", rt.Key, "client", c.RemoteAddr().String())
				return
			}
			time.Sleep(100 * time.Millisecond)
			r.touch(l, rt)
			ready, _ = r.state(rt)
		}
		r.o.log.Log("info", "relay_released_client", "route", rt.Key, "heldMs", time.Since(start).Milliseconds())
	}
	_ = c.SetReadDeadline(time.Time{})

	up, err := net.DialTimeout("tcp", rt.Backend, 5*time.Second)
	if err != nil {
		r.o.log.Log("warn", "relay_dial_failed", "route", rt.Key, "backend", rt.Backend, "error", err)
		return
	}
	defer up.Close()
	if len(p.Buffered) > 0 {
		if _, err := up.Write(p.Buffered); err != nil {
			return
		}
	}
	if p.Count {
		l.stats.active.Add(1)
		defer l.stats.active.Add(-1)
		r.touch(l, rt)
	}
	splice(p.reader(c), c, up, &l.stats.bytes)
}

// splice copies both directions; src may be a bufio.Reader holding peeked bytes.
func splice(clientR io.Reader, client, up net.Conn, counter *atomic.Int64) {
	done := make(chan struct{}, 2)
	cp := func(dst net.Conn, src io.Reader) {
		n, _ := io.Copy(dst, src)
		counter.Add(n)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(up, clientR)
	go cp(client, up)
	<-done
	// One side finished; give the other a grace period, then tear down.
	t := time.Now().Add(2 * time.Minute)
	_ = client.SetDeadline(t)
	_ = up.SetDeadline(t)
	<-done
}

// ---------- UDP ----------

type udpState struct {
	pc   *net.UDPConn
	mu   sync.Mutex
	sess map[string]*udpSess
	done chan struct{}
}

type udpSess struct {
	client  *net.UDPAddr
	up      *net.UDPConn
	last    atomic.Int64
	pending [][]byte
}

const udpMaxPending = 32

func (r *Relay) udpLoop(l *listener) {
	u := l.udp
	defer close(u.done)
	buf := make([]byte, 65535)
	for {
		n, addr, err := u.pc.ReadFromUDP(buf)
		if err != nil {
			u.mu.Lock()
			for _, s := range u.sess {
				if s.up != nil {
					s.up.Close()
				}
			}
			u.mu.Unlock()
			return
		}
		pkt := append([]byte(nil), buf[:n]...)
		rt := l.route.Load()
		now := nowMs()
		l.stats.lastPacket.Store(now)
		l.stats.bytes.Add(int64(n))

		key := addr.String()
		u.mu.Lock()
		s := u.sess[key]
		if s == nil {
			s = &udpSess{client: addr}
			u.sess[key] = s
			l.stats.total.Add(1)
			l.stats.conns.Add(1)
		}
		s.last.Store(now)
		u.mu.Unlock()

		ready, _ := r.state(rt)
		if !ready {
			r.touch(l, rt)
			u.mu.Lock()
			if len(s.pending) >= udpMaxPending {
				s.pending = s.pending[1:]
			}
			s.pending = append(s.pending, pkt)
			u.mu.Unlock()
			continue
		}
		if err := r.udpSend(l, s, rt, pkt); err != nil {
			r.o.log.Log("warn", "relay_udp_send_failed", "route", rt.Key, "error", err)
		}
	}
}

// udpSend dials the backend for the session if needed, flushes buffered packets, then sends pkt.
func (r *Relay) udpSend(l *listener, s *udpSess, rt *RelayRoute, pkt []byte) error {
	u := l.udp
	u.mu.Lock()
	if s.up == nil {
		ua, err := net.ResolveUDPAddr("udp", rt.Backend)
		if err != nil {
			u.mu.Unlock()
			return err
		}
		up, err := net.DialUDP("udp", nil, ua)
		if err != nil {
			u.mu.Unlock()
			return err
		}
		s.up = up
		go r.udpReplies(l, s, up)
	}
	pending := s.pending
	s.pending = nil
	up := s.up
	u.mu.Unlock()
	for _, p := range pending {
		_, _ = up.Write(p)
	}
	if pkt != nil {
		_, err := up.Write(pkt)
		return err
	}
	return nil
}

func (r *Relay) udpReplies(l *listener, s *udpSess, up *net.UDPConn) {
	buf := make([]byte, 65535)
	for {
		n, err := up.Read(buf)
		if err != nil {
			return
		}
		s.last.Store(nowMs())
		l.stats.bytes.Add(int64(n))
		_, _ = l.udp.pc.WriteToUDP(buf[:n], s.client)
	}
}

// udpJanitor flushes buffered packets once the backend is ready and expires idle sessions.
func (r *Relay) udpJanitor(l *listener) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-l.udp.done:
			return
		case <-t.C:
		}
		rt := l.route.Load()
		ready, _ := r.state(rt)
		now := nowMs()
		var flush []*udpSess
		l.udp.mu.Lock()
		for k, s := range l.udp.sess {
			if now-s.last.Load() > 120000 {
				if s.up != nil {
					s.up.Close()
				}
				delete(l.udp.sess, k)
				l.stats.conns.Add(-1)
				continue
			}
			if ready && len(s.pending) > 0 {
				flush = append(flush, s)
			}
		}
		l.udp.mu.Unlock()
		for _, s := range flush {
			_ = r.udpSend(l, s, rt, nil)
		}
	}
}

// ---------- protocol plumbing ----------

type peekResult struct {
	Buffered []byte // bytes already read from the client, replayed to the backend
	Wake     bool   // this connection should wake the backend
	Count    bool   // this connection counts as usage (keeps the lease alive)
	br       *bufio.Reader
	mc       mcHandshake
}

func (p *peekResult) reader(c net.Conn) io.Reader {
	if p.br != nil {
		return p.br // may still hold bytes read past the peeked packet
	}
	return c
}

type Protocol interface {
	// Peek inspects the start of a connection.
	Peek(c net.Conn) (*peekResult, error)
	// Waiting is called while the backend is not ready. Return true if the
	// handler answered the client itself; false to hold the client until ready.
	Waiting(c net.Conn, p *peekResult, waking bool) bool
}

func protocolFor(name string) Protocol {
	if name == "minecraft" {
		return minecraftProtocol{}
	}
	return rawProtocol{}
}

type rawProtocol struct{}

func (rawProtocol) Peek(net.Conn) (*peekResult, error) {
	return &peekResult{Wake: true, Count: true}, nil
}
func (rawProtocol) Waiting(net.Conn, *peekResult, bool) bool { return false }
