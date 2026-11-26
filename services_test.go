package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func testCaddy() CaddyConfig {
	c := CaddyConfig{Enabled: true, PublicDomain: "example.com"}
	c.defaults("127.0.0.1:3001")
	return c
}

func TestParseServiceDefaults(t *testing.T) {
	s, err := parseService("box", "web", "web-1", map[string]string{
		"orch.enable":      "true",
		"orch.http.domain": "web.home, Web.auth.home",
		"orch.http.port":   "8080",
	}, testCaddy())
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "box.web" || s.Mode != "always" || s.IdleMs != (15*time.Minute).Milliseconds() {
		t.Errorf("unexpected basics: %+v", s)
	}
	want := []HTTPRoute{{Domain: "web.home", Port: 8080, Auth: "none"}, {Domain: "web.auth.home", Port: 8080, Auth: "sso"}}
	if !reflect.DeepEqual(s.HTTP, want) {
		t.Errorf("http routes = %+v, want %+v", s.HTTP, want)
	}
	if s.Activity != "net" || s.Health != "tcp:8080" {
		t.Errorf("activity/health = %q/%q", s.Activity, s.Health)
	}
}

func TestParseServiceL4(t *testing.T) {
	s, err := parseService("box", "mc", "mc", map[string]string{
		"orch.mode":               "ondemand",
		"orch.idle":               "30m",
		"orch.l4.game":            "tcp:25565:25566",
		"orch.l4.game.protocol":   "minecraft",
		"orch.l4.voice":           "udp:24454",
		"orch.l4.voice.hold":      "10s",
		"orch.activity.something": "ignored",
	}, testCaddy())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.L4) != 2 || s.L4[0].Name != "game" || s.L4[0].Backend != 25566 || s.L4[1].Proto != "udp" {
		t.Fatalf("l4 = %+v", s.L4)
	}
	if s.L4[1].HoldMs != 10000 || s.L4[0].HoldMs != 90000 {
		t.Errorf("hold = %d/%d", s.L4[0].HoldMs, s.L4[1].HoldMs)
	}
	if s.Activity != "relay" || s.Health != "minecraft:25566" {
		t.Errorf("activity/health = %q/%q", s.Activity, s.Health)
	}
}

func TestParseServiceErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"bad mode":       {"orch.mode": "sometimes"},
		"missing port":   {"orch.http.domain": "a.home"},
		"bad domain":     {"orch.http.domain": "not a domain", "orch.http.port": "80"},
		"bad auth":       {"orch.http.domain": "a.home", "orch.http.port": "80", "orch.http.auth": "basic"},
		"bad l4":         {"orch.l4.x": "sctp:1"},
		"bad protocol":   {"orch.l4.x": "tcp:1", "orch.l4.x.protocol": "quake"},
		"bad activity":   {"orch.activity": "net,vibes"},
		"mem w/o limit":  {"orch.activity": "mem"},
		"public w/o web": {"orch.public": "true"},
	}
	for name, labels := range cases {
		if _, err := parseService("box", "svc", "svc", labels, testCaddy()); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPublicDomains(t *testing.T) {
	routes := []HTTPRoute{{Domain: "wiki.home", Port: 80}}
	got, err := publicDomains("true, @, blog, docs.example.com", routes, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"wiki.example.com", "example.com", "blog.example.com", "docs.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := publicDomains("other.org", routes, "example.com"); err == nil {
		t.Error("expected error for a domain outside the public domain")
	}
	if _, err := publicDomains("true", routes, ""); err == nil {
		t.Error("expected error without caddy.publicDomain")
	}
}

func TestParseServicePublic(t *testing.T) {
	s, err := parseService("box", "wiki", "wiki", map[string]string{
		"orch.http.domain": "wiki.home",
		"orch.http.port":   "3000",
		"orch.public":      "true,wiki",
	}, testCaddy())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.HTTP) != 2 || s.HTTP[1].Domain != "wiki.example.com" || s.HTTP[1].Port != 3000 {
		t.Errorf("http = %+v (duplicates must collapse)", s.HTTP)
	}
	s, _ = parseService("box", "wiki", "wiki", map[string]string{
		"orch.http.domain": "wiki.home", "orch.http.port": "3000", "orch.public": "false",
	}, testCaddy())
	if len(s.HTTP) != 1 {
		t.Errorf("orch.public=false must add nothing, got %+v", s.HTTP)
	}
}

func TestRenderCaddy(t *testing.T) {
	c := testCaddy()
	out := renderCaddy(c, []Site{
		{Domain: "app.auth.home", Upstream: "10.0.0.2:8000", Auth: "sso", WakeID: "box.app"},
		{Domain: "api.home", Upstream: "127.0.0.1:9000", Auth: "token", Insecure: true},
		{Domain: "www.example.com", Upstream: "127.0.0.1:80", Auth: "none"},
		{Domain: "off.home", Upstream: "127.0.0.1:1", Disabled: true},
	})
	for _, want := range []string{
		"app.auth.home {\n    tls internal\n    import sso\n    reverse_proxy 10.0.0.2:8000\n",
		"rewrite * /wake/box.app",
		"import token",
		"tls_insecure_skip_verify",
		"\nhttp://www.example.com {\n    reverse_proxy 127.0.0.1:80\n}",
		"{env.HOMELAB_API_TOKEN}",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Caddyfile is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "off.home") {
		t.Error("disabled site was rendered")
	}
}

func TestCustomSSOSuffix(t *testing.T) {
	c := CaddyConfig{SSOSuffix: "sso.lan"}
	c.defaults("127.0.0.1:3001")
	s, err := parseService("box", "x", "x", map[string]string{
		"orch.http.domain": "x.sso.lan,x.auth.home", "orch.http.port": "1",
	}, c)
	if err != nil {
		t.Fatal(err)
	}
	if s.HTTP[0].Auth != "sso" || s.HTTP[1].Auth != "none" {
		t.Errorf("auth = %q/%q", s.HTTP[0].Auth, s.HTTP[1].Auth)
	}
}

func TestParseDur(t *testing.T) {
	cases := map[string]time.Duration{"": time.Minute, "90s": 90 * time.Second, "1500": 1500 * time.Millisecond, "junk": time.Minute, "-5m": time.Minute}
	for in, want := range cases {
		if got := parseDur(in, time.Minute); got != want {
			t.Errorf("parseDur(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestValidateDomain(t *testing.T) {
	d, err := validateDomain(Domain{Domain: " NAS.home ", Port: 5000})
	if err != nil || d.Domain != "nas.home" || d.IP != "127.0.0.1" {
		t.Errorf("got %+v, %v", d, err)
	}
	if _, err := validateDomain(Domain{Domain: "x.home", Port: 1, WakeOnLAN: true, MAC: "nope"}); err == nil {
		t.Error("expected invalid MAC error")
	}
}

func TestNeedsAction(t *testing.T) {
	rep := AgentReport{Services: []AgentService{{Name: "a", Running: true}, {Name: "b"}}}
	if needsAction(Desired{Services: map[string]string{"a": "running", "b": "stopped"}}, rep) {
		t.Error("converged state reported as needing action")
	}
	if !needsAction(Desired{Services: map[string]string{"b": "running"}}, rep) {
		t.Error("stopped service that should run must need action")
	}
	if !needsAction(Desired{Sleep: true}, rep) {
		t.Error("sleep must need action")
	}
}
