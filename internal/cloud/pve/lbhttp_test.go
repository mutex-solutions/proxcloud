package pve

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestLBHTTPRulesJSON(t *testing.T) {
	const rules = `[{"host":"shop.example.org","path":"/api/import","action":"fixed","status":503},` +
		`{"host":"shop.example.org","pathPrefix":"/api","action":"forward","pool":"api"},` +
		`{"host":"shop.example.org","action":"redirect_https"}]`
	var s LBSpec
	if err := json.Unmarshal([]byte(`{"listeners":[{"port":80,"pool":"web","rules":`+rules+`},`+
		`{"port":443,"protocol":"https","pool":"web","certificates":["shop"],"rules":[]},`+
		`{"port":8080,"pool":"web"}],"pools":[{"name":"web"},{"name":"api"}]}`), &s); err != nil {
		t.Fatal(err)
	}
	if !s.HasHTTPPolicy() {
		t.Fatal("rules not detected")
	}
	if msg := s.Validate(); msg != "" {
		t.Fatal(msg)
	}
	if got, err := json.Marshal(s.Listeners[0]); err != nil || string(got) != `{"port":80,"protocol":"http","pool":"web","rules":`+rules+`}` {
		t.Fatalf("rule order, defaults or JSON changed: %s (%v)", got, err)
	}
	s.Listeners = s.Listeners[1:]
	if got, err := json.Marshal(s); err != nil || s.HasHTTPPolicy() || s.Listeners[0].Rules != nil || s.Listeners[1].Rules != nil || strings.Contains(string(got), `"rules"`) {
		t.Fatalf("empty rules changed the legacy shape: %s (%v)", got, err)
	}
}

func lbHTTPTestSpec(rules ...LBHTTPRule) LBSpec {
	return LBSpec{
		Listeners: []LBListener{
			{Port: 80, Protocol: "http", Pool: "web", Rules: rules},
			{Port: 443, Protocol: "https", Pool: "web", Certificates: []string{"shop"}},
		},
		Pools: []LBPool{{Name: "web", Protocol: "http"}, {Name: "api", Protocol: "http"}, {Name: "db", Protocol: "tcp"}},
	}
}

func TestLBHTTPRuleLiterals(t *testing.T) {
	label := strings.Repeat("a", 63)
	host := strings.Repeat(label+".", 3) + label[:61]
	path := "/" + strings.Repeat("x", 199)
	check := func(r LBHTTPRule, want bool) {
		t.Helper()
		r.Action, r.Status = "fixed", 200
		s := lbHTTPTestSpec(r)
		if why := s.CheckHTTPPolicy(); (why == "") != want || strings.Contains(why, "sentinel") {
			t.Errorf("%+v: check = %q, want accepted = %v", r, why, want)
		}
	}
	for _, h := range []string{"a", "a0-b.c2", "1.shop.example.org", host} {
		check(LBHTTPRule{Host: h}, true)
	}
	for _, h := range []string{"Shop.example.org", "192.0.2.1", "::1", "*.example.org", "a.", ".a", "a..b", "a:80", "-a", "a-", "a_b", "é", "sentinel\nx", label + "a.org", host + "a"} {
		check(LBHTTPRule{Host: h, Path: "/"}, false)
	}
	for _, p := range []string{"/", "/api/Test-1._~", "/.config/...", path} {
		check(LBHTTPRule{Path: p}, true)
		check(LBHTTPRule{PathPrefix: p}, true)
	}
	for _, p := range []string{"api", "//", "/a//b", "/.", "/..", "/./x", "/x/../", "/%2f", "/?a=b", "/#", "/x y", "/é", "/sentinel\n", path + "a"} {
		check(LBHTTPRule{Host: "a", Path: p}, false)
		check(LBHTTPRule{Host: "a", PathPrefix: p}, false)
	}
	check(LBHTTPRule{Path: "/api/"}, true)
	check(LBHTTPRule{PathPrefix: "/api/"}, false)
	check(LBHTTPRule{Path: "/a", PathPrefix: "/a"}, false)
	check(LBHTTPRule{}, false)
}

func TestLBHTTPRuleGraph(t *testing.T) {
	forward := LBHTTPRule{Action: "forward", Path: "/api", Pool: "api"}
	fixed := LBHTTPRule{Action: "fixed", PathPrefix: "/api", Status: 403}
	redirect := LBHTTPRule{Action: "redirect_https", Host: "shop.example.org"}
	s := lbHTTPTestSpec(forward, fixed, redirect)
	s.Listeners[1].Rules = []LBHTTPRule{forward}
	for i := 3; i < 16; i++ {
		s.Listeners[0].Rules = append(s.Listeners[0].Rules, LBHTTPRule{Path: fmt.Sprintf("/%d", i), Action: "fixed", Status: 404})
	}
	if msg := s.Validate(); msg != "" {
		t.Fatal(msg)
	}
	s.Listeners[0].Rules = append(s.Listeners[0].Rules, LBHTTPRule{Path: "/extra", Action: "fixed", Status: 200})
	if s.CheckHTTPPolicy() == "" || s.Validate() == "" {
		t.Error("accepted 17 rules")
	}
	for _, r := range []LBHTTPRule{
		{Path: "/"}, {Path: "/", Action: "sentinel"},
		{Path: "/", Action: "forward"}, {Path: "/", Action: "forward", Pool: "missing"},
		{Path: "/", Action: "forward", Pool: "db"}, {Path: "/", Action: "forward", Pool: "api", Status: 200},
		{Path: "/", Action: "redirect_https"}, {Host: "a", Action: "redirect_https", Status: 308},
		{Host: "a", Action: "redirect_https", Pool: "web"}, {Path: "/", Action: "fixed"},
		{Path: "/", Action: "fixed", Status: 302}, {Path: "/", Action: "fixed", Status: 200, Pool: "api"},
	} {
		if why := lbHTTPTestSpec(r).CheckHTTPPolicy(); why == "" || strings.Contains(why, "sentinel") {
			t.Errorf("%+v: expected a safe refusal, got %q", r, why)
		}
	}
	for name, change := range map[string]func(*LBSpec){
		"same conditions": func(s *LBSpec) { s.Listeners[0].Rules[1].Path, s.Listeners[0].Rules[1].PathPrefix = "/api", "" },
		"no default":      func(s *LBSpec) { s.Listeners[0].Pool = "" },
		"wrong default":   func(s *LBSpec) { s.Listeners[0].Pool = "db" },
		"duplicate pool":  func(s *LBSpec) { s.Pools = append(s.Pools, s.Pools[1]) },
		"bad pool name":   func(s *LBSpec) { s.Pools[1].Name, s.Listeners[0].Rules[0].Pool = "bad_name", "bad_name" },
		"tcp rules": func(s *LBSpec) {
			s.Listeners[0] = LBListener{Port: 80, Protocol: "tcp", Pool: "db", Rules: []LBHTTPRule{fixed}}
		},
		"no https":         func(s *LBSpec) { s.Listeners = s.Listeners[:1] },
		"wrong https port": func(s *LBSpec) { s.Listeners[1].Port = 8443 },
		"https redirect":   func(s *LBSpec) { s.Listeners[1].Rules = []LBHTTPRule{redirect} },
	} {
		s := lbHTTPTestSpec(forward, fixed, redirect)
		change(&s)
		if s.CheckHTTPPolicy() == "" || s.Validate() == "" {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestLBHTTPCookies(t *testing.T) {
	forward := LBHTTPRule{Action: "forward", Path: "/", Pool: "api"}
	for _, scheme := range []string{"http", "https"} {
		for _, timeout := range []int{0, 1, 86400} {
			s := lbHTTPTestSpec()
			s.Listeners = s.Listeners[:1]
			l := &s.Listeners[0]
			if scheme == "https" {
				l.Protocol, l.Certificates = scheme, []string{"shop"}
			}
			s.Pools[1].SessionPersistence = &LBPersistence{Type: "cookie", Timeout: timeout}
			l.Pool = "api"
			if !s.HasHTTPPolicy() || s.Validate() != "" || lbCookieSecure(s, "api") != (scheme == "https") {
				t.Errorf("default cookie pool on %s, timeout %d", scheme, timeout)
			}
			l.Pool, l.Rules = "web", []LBHTTPRule{forward}
			if s.Validate() != "" || lbCookieSecure(s, "api") != (scheme == "https") {
				t.Errorf("forward-only cookie pool on %s, timeout %d", scheme, timeout)
			}
		}
	}
	for name, change := range map[string]func(*LBSpec){
		"unused":                 func(s *LBSpec) { s.Listeners[0].Rules = nil },
		"mixed defaults":         func(s *LBSpec) { s.Pools[0].SessionPersistence = &LBPersistence{Type: "cookie"} },
		"mixed default and rule": func(s *LBSpec) { s.Listeners[1].Pool = "api" },
		"mixed rules":            func(s *LBSpec) { s.Listeners[1].Rules = []LBHTTPRule{forward} },
		"unknown cookie type":    func(s *LBSpec) { s.Pools[1].SessionPersistence.Type = "http_cookie" },
		"negative":               func(s *LBSpec) { s.Pools[1].SessionPersistence.Timeout = -1 },
		"over a day":             func(s *LBSpec) { s.Pools[1].SessionPersistence.Timeout = 86401 },
		"tcp": func(s *LBSpec) {
			s.Pools[1].Protocol = "tcp"
			s.Listeners[0] = LBListener{Port: 80, Protocol: "tcp", Pool: "api"}
		},
	} {
		s := lbHTTPTestSpec(forward)
		s.Pools[1].SessionPersistence = &LBPersistence{Type: "cookie"}
		change(&s)
		if s.CheckHTTPPolicy() == "" || s.Validate() == "" {
			t.Errorf("accepted cookie: %s", name)
		}
	}
}

func TestLBHTTPPolicyPreservesResolvedSpec(t *testing.T) {
	s := lbHTTPTestSpec(LBHTTPRule{Action: "forward", Host: "shop.example.org", Pool: "api"})
	s.Listeners[0].VIP = "192.0.2.1"
	s.Listeners[1].CertFiles = []string{strings.Repeat("a", 64)}
	s.Pools[1].Members = []LBMember{{Address: "192.0.2.2", Node: true, Port: 8080, Stamp: "created"}}
	for i := len(s.Pools); i <= lbMaxPools; i++ {
		s.Pools = append(s.Pools, LBPool{Name: fmt.Sprintf("p%d", i), Protocol: "tcp"})
	}
	before, _ := json.Marshal(s)
	if why := s.CheckHTTPPolicy(); why != "" {
		t.Fatal(why)
	}
	if after, _ := json.Marshal(s); string(before) != string(after) {
		t.Error("checking a resolved spec changed it")
	}
	s.Listeners[0].Rules = nil
	s.Pools[0].SessionPersistence = &LBPersistence{Type: "source_ip"}
	s.Pools[0].Name = "legacy_name"
	if s.HasHTTPPolicy() || s.CheckHTTPPolicy() != "" {
		t.Error("applied HTTP policy checks to a legacy spec")
	}
	s.Pools[0].SessionPersistence.Type = "http_cookie"
	if s.HasHTTPPolicy() {
		t.Error("recognized an unsupported persistence type as cookie")
	}
}

func TestLBHTTPFits(t *testing.T) {
	if LBHTTPFits("") || !LBHTTPFits(strings.Repeat("a", LBMaxConfig)) || LBHTTPFits(strings.Repeat("a", LBMaxConfig+1)) {
		t.Error("wrong raw configuration limit")
	}
	// A slash takes three bytes on the wire, a space takes one. The file name counts too.
	room := 64<<10 - len("content=&file="+url.QueryEscape(haproxyConfig+".new"))
	config := strings.Repeat("/", room/3) + strings.Repeat(" ", room%3)
	if len(config)+1 >= LBMaxConfig || !LBHTTPFits(config) || LBHTTPFits(config+"a") {
		t.Error("wrong form-encoded configuration limit")
	}
}
