package pve

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func lbHTTPRenderSpec() LBSpec {
	return LBSpec{
		Listeners: []LBListener{
			{Port: 80, Protocol: "http", Pool: "web", ConnectionLimit: 250, TimeoutClientData: 1500, Rules: []LBHTTPRule{
				{Host: "shop.example.org", PathPrefix: "/api", Action: "forward", Pool: "api"},
				{Host: "shop.example.org", Path: "/api/closed", Action: "fixed", Status: 503},
				{Host: "shop.example.org", Action: "redirect_https"},
				{PathPrefix: "/", Action: "fixed", Status: 404},
			}},
			{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{"shop", "assets"},
				CertFiles: []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}, Rules: []LBHTTPRule{
					{Path: "/blocked", Action: "fixed", Status: 403},
					{Path: "/ready", Action: "fixed", Status: 200},
					{Host: "shop.example.org", Action: "forward", Pool: "secure-api"},
				}},
			{Port: 8080, Protocol: "http", Pool: "web"},
		},
		Pools: []LBPool{
			{Name: "web", Protocol: "http", SessionPersistence: &LBPersistence{Type: "source_ip", Timeout: 600}},
			{Name: "api", Protocol: "http", SessionPersistence: &LBPersistence{Type: "cookie"},
				HealthCheck: &LBHealthCheck{Type: "http", Path: "/ready", Port: 8081}, ProxyProtocol: true,
				Members: []LBMember{
					{ServerID: "101", Address: "192.0.2.1", Port: 8080, Weight: 3, Stamp: "member-a"},
					{ServerID: "102", Address: "192.0.2.2", Port: 8080, Stamp: "member-b"},
					{ServerID: "103", Address: "192.0.2.3", Port: 8080, Missing: true},
				}},
			{Name: "secure-api", Protocol: "http", SessionPersistence: &LBPersistence{Type: "cookie", Timeout: 1800},
				Members: []LBMember{{ServerID: "101", Address: "192.0.2.1", Port: 8080, Stamp: "member-a"}}},
		},
	}
}

func TestRenderHAProxyHTTPPolicy(t *testing.T) {
	s := lbHTTPRenderSpec()
	cfg := RenderHAProxy(s)
	// Includes overlapping rules, full Host without its port, raw path without the query, both prefix forms,
	// all four fixed responses in serverless backends, and a redirect without drop-query or reflected authority.
	golden(t, "haproxy-http-policy.cfg", cfg)
	if got := RenderHAProxyOn(s, []string{"203.0.113.10"}); got != strings.ReplaceAll(cfg, "\n  bind :", "\n  bind 203.0.113.10:") {
		t.Fatal("paired rendering changed more than the bind addresses")
	}

	// A pending certificate cannot turn the ruled HTTPS port into a plain listener.
	s.Listeners[1].CertFiles = nil
	cfg = RenderHAProxy(s)
	if !strings.Contains(cfg, "\nfrontend l80\n") || strings.Contains(cfg, "\nfrontend l443\n") || strings.Contains(cfg, "\nbackend r-l443-") || strings.Contains(cfg, "\n  bind :443") {
		t.Fatal("pending HTTPS listener was not kept closed")
	}
}

func TestRenderHAProxyRejectsInvalidHTTPPolicy(t *testing.T) {
	for name, change := range map[string]func(*LBSpec){
		"duplicate pool":      func(s *LBSpec) { s.Pools = append(s.Pools, s.Pools[1]) },
		"duplicate frontend":  func(s *LBSpec) { s.Listeners = append(s.Listeners, s.Listeners[0]) },
		"duplicate predicate": func(s *LBSpec) { s.Listeners[0].Rules[1].Path, s.Listeners[0].Rules[1].PathPrefix = "", "/api" },
		"dangling forward":    func(s *LBSpec) { s.Listeners[0].Rules[0].Pool = "missing" },
		"dangling redirect":   func(s *LBSpec) { s.Listeners[1].Port = 8443 },
		"dangling default":    func(s *LBSpec) { s.Listeners[0].Pool = "missing" },
		"bad port":            func(s *LBSpec) { s.Listeners[0].Port = 0 },
		"bad host literal":    func(s *LBSpec) { s.Listeners[0].Rules[0].Host = "shop.example.org:80" },
		"bad path literal":    func(s *LBSpec) { s.Listeners[0].Rules[1].Path = "/api\n  bind :1" },
		"bad status":          func(s *LBSpec) { s.Listeners[0].Rules[1].Status = 201 },
		"mixed cookie scheme": func(s *LBSpec) { s.Listeners[1].Rules[2].Pool = "api" },
	} {
		t.Run(name, func(t *testing.T) {
			s := lbHTTPRenderSpec()
			change(&s)
			if RenderHAProxy(s) != "" || RenderHAProxyOn(s, []string{"203.0.113.10"}) != "" {
				t.Fatal("invalid policy rendered a configuration")
			}
		})
	}
}

func TestRenderHAProxyCookieOnly(t *testing.T) {
	s := lbHTTPRenderSpec()
	s.Listeners = []LBListener{{Port: 80, Protocol: "http", Pool: "api"}}
	s.Pools = s.Pools[1:2]
	withCookie := RenderHAProxy(s)
	s.Pools[0].SessionPersistence = nil
	withoutCookie := RenderHAProxy(s)
	front := func(cfg string) string {
		f, _, _ := strings.Cut(cfg, "\nbackend p-api\n")
		return f
	}
	if front(withCookie) != front(withoutCookie) || !strings.Contains(withCookie, "\n  cookie PCLB_api insert indirect nocache httponly maxidle 10800s\n") {
		t.Fatal("cookie-only policy must configure affinity without changing the frontend")
	}
}

func TestRenderHAProxyCookieIdentity(t *testing.T) {
	s := lbHTTPRenderSpec()
	cookies := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		var backend string
		for line := range strings.SplitSeq(RenderHAProxy(s), "\n") {
			if name, ok := strings.CutPrefix(line, "backend "); ok {
				backend = name
			}
			if server, ok := strings.CutPrefix(line, "  server "); ok {
				name, _, _ := strings.Cut(server, " ")
				_, token, found := strings.Cut(server, " cookie ")
				if !found || len(token) != 16 {
					t.Fatal("missing server cookie or wrong token length")
				}
				out[backend+"/"+name] = token
			}
		}
		return out
	}
	old := cookies()
	if len(old) != 3 || old["p-api/m101p8080"] == old["p-secure-api/m101p8080"] {
		t.Fatal("missing member rendered or pools share a cookie token")
	}
	slices.Reverse(s.Pools[1].Members)
	slices.Reverse(s.Pools)
	if !maps.Equal(old, cookies()) {
		t.Fatal("reordering pools or members changed cookie tokens")
	}
	m := &s.Pools[1].Members[2]
	m.Address = "192.0.2.5"
	if !maps.Equal(old, cookies()) {
		t.Fatal("changing a resolved address changed cookie tokens")
	}
	m.Stamp = "replacement"
	next := cookies()
	key := "p-api/m101p8080"
	if old[key] == next[key] {
		t.Fatal("replacement member reused an old cookie token")
	}
	old[key] = next[key]
	if !maps.Equal(old, next) {
		t.Fatal("replacement changed other members' tokens")
	}
}

func TestHAProxyHTTPPolicyHealth(t *testing.T) {
	s := lbHTTPRenderSpec()
	const stat = `# pxname,svname,status
l80,FRONTEND,OPEN
l443,FRONTEND,OPEN
l8080,FRONTEND,OPEN
r-l80-1,BACKEND,UP
r-l80-2,BACKEND,UP
r-l80-3,BACKEND,UP
p-api,m101p8080,UP
p-api,m102p8080,DOWN
p-secure-api,m101p8080,UP
`
	got, notLoaded, err := ParseHAProxyStat(stat, s)
	want := []LBMemberHealth{
		{Pool: "api", ServerID: "101", Port: 8080, Status: "UP"},
		{Pool: "api", ServerID: "102", Port: 8080, Status: "DOWN"},
		{Pool: "api", ServerID: "103", Port: 8080},
		{Pool: "secure-api", ServerID: "101", Port: 8080, Status: "UP"},
	}
	if err != nil || len(notLoaded) != 0 || !slices.Equal(got, want) {
		t.Fatalf("health = %v, not loaded = %v, error = %v", got, notLoaded, err)
	}
}
