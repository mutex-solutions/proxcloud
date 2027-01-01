package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// UPDATE_CONFIG takes every layer 4 option, stores it in the row as it was sent, and still reads a body from before
// v0.11.1. What no appliance serves yet is a 400 that says so.
func TestLBSpecOfRequest(t *testing.T) {
	body := func(js string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(js), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	old, err := lbSpecOfRequest(body(`{"listeners":[{"port":80,"pool":"web"},{"port":5432,"pool":"db","sourceRanges":["198.51.100.7"]}],
		"pools":[{"name":"web","members":[{"serverId":"101","port":8080}]},
		         {"name":"db","protocol":"tcp","algorithm":"leastconn","proxyProtocol":true,"healthCheck":{"type":"http","port":8008,"path":"/ready"},"members":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if l := old.Listeners; l[0].Protocol != "http" || l[1].Protocol != "tcp" || old.Pools[0].Protocol != "http" || old.Pools[1].ProxyVersion != 0 {
		t.Fatalf("a body from before v0.11.1 read as %+v", old)
	}
	got, err := lbSpecOfRequest(body(`{"listeners":[{"port":443,"protocol":"tcp","pool":"web","connectionLimit":2000,"timeoutClientData":50000}],
		"pools":[{"name":"web","algorithm":"source","proxyProtocol":true,"proxyVersion":1,"timeoutMemberConnect":5000,"timeoutMemberData":50000,
		  "sessionPersistence":{"type":"source_ip","timeout":3600},
		  "healthCheck":{"type":"https","port":8443,"path":"/healthz","interval":5,"timeout":3,"rise":1,"fall":3},
		  "members":[{"serverId":"101","port":8443,"weight":2}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := pve.LBSpec{
		Listeners: []pve.LBListener{{Port: 443, Protocol: "tcp", Pool: "web", ConnectionLimit: 2000, TimeoutClientData: 50000}},
		Pools: []pve.LBPool{{Name: "web", Protocol: "tcp", Algorithm: "source", ProxyProtocol: true, ProxyVersion: 1, TimeoutMemberConnect: 5000, TimeoutMemberData: 50000,
			SessionPersistence: &pve.LBPersistence{Type: "source_ip", Timeout: 3600},
			HealthCheck:        &pve.LBHealthCheck{Type: "https", Port: 8443, Path: "/healthz", Interval: 5, Timeout: 3, Rise: 1, Fall: 3},
			Members:            []pve.LBMember{{ServerID: "101", Port: 8443, Weight: 2}}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("spec %+v\nwant %+v", got, want)
	}
	// The row holds what was asked, under the names of the request.
	row, err := json.Marshal(loadBalancer{ID: "a", LBSpec: got})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"protocol":"tcp"`, `"connectionLimit":2000`, `"timeoutClientData":50000`, `"proxyVersion":1`, `"timeoutMemberConnect":5000`,
		`"timeoutMemberData":50000`, `"sessionPersistence":{"type":"source_ip","timeout":3600}`, `"interval":5,"timeout":3,"rise":1,"fall":3`} {
		if !strings.Contains(string(row), key) {
			t.Errorf("the row lacks %s: %s", key, row)
		}
	}
	// A tenant names certificates by id; the files on an appliance are the platform's to name.
	tlsSpec, err := lbSpecOfRequest(body(`{"listeners":[{"port":443,"protocol":"https","pool":"web","certificates":["c1","c2"],"certFiles":["x"]}],"pools":[{"name":"web","members":[]}]}`))
	if err != nil || !reflect.DeepEqual(tlsSpec.Listeners[0].Certificates, []string{"c1", "c2"}) || tlsSpec.Listeners[0].CertFiles != nil || tlsSpec.Pools[0].Protocol != "http" {
		t.Errorf("an https listener: %+v %v", tlsSpec, err)
	}
	for name, c := range map[string]struct{ body, say string }{
		"udp over tcp":     {`{"listeners":[{"port":53,"protocol":"udp","pool":"dns"}],"pools":[{"name":"dns","protocol":"tcp","members":[]}]}`, "a udp listener needs a udp pool"},
		"udp with PROXY":   {`{"listeners":[{"port":53,"protocol":"udp","pool":"dns"}],"pools":[{"name":"dns","proxyProtocol":true,"members":[]}]}`, "UDP has no PROXY protocol"},
		"tls, no cert":     {`{"listeners":[{"port":443,"protocol":"tls","pool":"web"}],"pools":[{"name":"web","members":[]}]}`, "a tls listener needs a certificate"},
		"https over tcp":   {`{"listeners":[{"port":443,"protocol":"https","pool":"web","certificates":["c1"]}],"pools":[{"name":"web","protocol":"tcp","members":[]}]}`, "an https listener needs an http pool"},
		"a file named":     {`{"listeners":[{"port":443,"protocol":"https","pool":"web","certificates":["../c1"]}],"pools":[{"name":"web","members":[]}]}`, "a certificate is named by its id"},
		"mismatch":         {`{"listeners":[{"port":80,"protocol":"http","pool":"db"}],"pools":[{"name":"db","protocol":"tcp","members":[]}]}`, "an http listener needs an http pool"},
		"a limit in words": {`{"listeners":[{"port":80,"pool":"web","connectionLimit":"many"}],"pools":[{"name":"web","members":[]}]}`, "expected shape"},
		"a limit too high": {`{"listeners":[{"port":80,"pool":"web","connectionLimit":20001}],"pools":[{"name":"web","members":[]}]}`, "connection limit must be 1 to 20000"},
	} {
		_, err := lbSpecOfRequest(body(c.body))
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest || !strings.Contains(he.Msg, c.say) {
			t.Errorf("%s: %v, want a 400 that says %q", name, err, c.say)
		}
	}
}

// Rules and cookies are read exactly: a key the typed decoder would drop, fold or read as empty is a 400 that does not
// repeat the input. Everything else in the body reads as it did.
func TestLBHTTPShape(t *testing.T) {
	const sentinel = "private-input.example.org"
	read := func(js string) (pve.LBSpec, error) {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(js), &m); err != nil {
			t.Fatal(err)
		}
		return lbSpecOfRequest(m)
	}
	rule := func(r string) string {
		return `{"listeners":[{"port":80,"pool":"web","rules":[` + r + `]}],"pools":[{"name":"web"}]}`
	}
	cookie := func(c string) string {
		return `{"listeners":[{"port":80,"pool":"web"}],"pools":[{"name":"web","sessionPersistence":` + c + `}]}`
	}
	got, err := read(`{"listeners":[{"port":80,"pool":"web","rules":[{"host":"shop.example.org","pathPrefix":"/api","action":"forward","pool":"web"},{"path":"/off","action":"fixed","status":503}]}],
		"pools":[{"name":"web","sessionPersistence":{"type":"cookie","timeout":1800}}]}`)
	if err != nil || !reflect.DeepEqual(got.Listeners[0].Rules, []pve.LBHTTPRule{{Host: "shop.example.org", PathPrefix: "/api", Action: "forward", Pool: "web"}, {Path: "/off", Action: "fixed", Status: 503}}) ||
		*got.Pools[0].SessionPersistence != (pve.LBPersistence{Type: "cookie", Timeout: 1800}) {
		t.Fatalf("a policy read as %+v %v", got, err)
	}
	for name, body := range map[string]string{
		"no cookie time":    cookie(`{"type":"cookie"}`),
		"none":              cookie(`null`),
		"source_ip, as was": cookie(`{"type":"source_ip","other":null}`),
		"empty rules":       rule(``),
		"timeouts merged":   `{"listeners":[{"port":80,"pool":"web"}],"pools":[{"name":"web","SessionPersistence":{"Timeout":7},"sessionPersistence":{"type":"source_ip"}}]}`,
		"pools merged":      `{"listeners":[{"port":80,"pool":"web"}],"Pools":[{"other":1}],"pools":[{"name":"web"}]}`,
		"unknown elsewhere": `{"Listeners":[{"Port":80,"pool":"web","other":1}],"pools":[{"name":"web","other":null}]}`,
	} {
		if _, err := read(body); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"unknown rule key":     rule(`{"path":"/","action":"fixed","status":404,"` + sentinel + `":1}`),
		"rule key in capitals": rule(`{"Path":"/","action":"fixed","status":404}`),
		"null condition":       rule(`{"host":null,"path":"/","action":"fixed","status":404}`),
		"empty host":           rule(`{"host":"","path":"/test","action":"fixed","status":404}`),
		"empty path":           rule(`{"host":"shop.example.org","path":"","action":"fixed","status":404}`),
		"empty pathPrefix":     rule(`{"host":"shop.example.org","pathPrefix":"","action":"fixed","status":404}`),
		"host of a wrong type": rule(`{"host":["` + sentinel + `"],"action":"fixed","status":404}`),
		"status as text":       rule(`{"path":"/","action":"fixed","status":"404"}`),
		"status in parts":      rule(`{"path":"/","action":"fixed","status":404.5}`),
		"both paths":           rule(`{"path":"/","pathPrefix":"","action":"fixed","status":404}`),
		"no action":            rule(`{"path":"/","pool":"web"}`),
		"action of a list":     rule(`{"path":"/","action":["fixed"],"status":404}`),
		"unknown action":       rule(`{"path":"/","action":"` + sentinel + `"}`),
		"forward, zero status": rule(`{"path":"/","action":"forward","pool":"web","status":0}`),
		"fixed, empty pool":    rule(`{"path":"/","action":"fixed","status":404,"pool":""}`),
		"redirect, empty pool": rule(`{"host":"shop.example.org","action":"redirect_https","pool":""}`),
		"rule of text":         rule(`"` + sentinel + `"`),
		"rules null":           `{"listeners":[{"port":80,"pool":"web","rules":null}],"pools":[{"name":"web"}]}`,
		"Rules":                `{"listeners":[{"port":80,"pool":"web","Rules":[{"path":"/","action":"fixed","status":404}]}],"pools":[{"name":"web"}]}`,
		"a long s in rules":    `{"listeners":[{"port":80,"pool":"web","ruleſ":[{"path":"/","action":"fixed","status":404}]}],"pools":[{"name":"web"}]}`,
		"rules in Listeners":   `{"Listeners":[{"port":80,"pool":"web","rules":[{"path":"/","action":"fixed","status":404}]}],"pools":[{"name":"web"}]}`,
		"unknown cookie key":   cookie(`{"type":"cookie","` + sentinel + `":1}`),
		"cookie time null":     cookie(`{"type":"cookie","timeout":null}`),
		"cookie time as text":  cookie(`{"type":"cookie","timeout":"1800"}`),
		"cookie Type":          cookie(`{"Type":"cookie"}`),
		"cookie Timeout":       cookie(`{"type":"cookie","Timeout":5}`),
		"SessionPersistence":   `{"listeners":[{"port":80,"pool":"web"}],"pools":[{"name":"web","SessionPersistence":{"type":"cookie"}}]}`,
		"cookie in Pools":      `{"listeners":[{"port":80,"pool":"web"}],"Pools":[{"name":"web","sessionPersistence":{"type":"cookie"}}]}`,
		"two sessions":         `{"listeners":[{"port":80,"pool":"web"}],"pools":[{"name":"web","SessionPersistence":{"Timeout":7},"sessionPersistence":{"type":"cookie"}}]}`,
		"a later null session": `{"listeners":[{"port":80,"pool":"web"}],"pools":[{"name":"web","sessionPersistence":{"type":"cookie"},"ſessionPersistence":null}]}`,
		"two pool lists":       `{"listeners":[{"port":80,"pool":"web"}],"Pools":[{"sessionPersistence":{"timeout":7}}],"pools":[{"name":"web","sessionPersistence":{"type":"cookie"}}]}`,
		"two listener lists":   `{"Listeners":[{"sourceRanges":["192.0.2.0/24"]}],"listeners":[{"port":80,"pool":"web","rules":[{"path":"/","action":"fixed","status":404}]}],"pools":[{"name":"web"}]}`,
		"host not a name":      rule(`{"host":"*.` + sentinel + `","action":"fixed","status":404}`), // LBSpec.Validate still runs
	} {
		_, err := read(body)
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusBadRequest || strings.Contains(he.Msg, sentinel) {
			t.Errorf("%s: %v, want a 400 without the input", name, err)
		}
	}
}

// With the offer closed a listener keeps any of its rules in the order they had; all else is new.
func TestLBHTTPAdds(t *testing.T) {
	a, b, c := pve.LBHTTPRule{Host: "a.example.org", Action: "forward", Pool: "web"}, pve.LBHTTPRule{Path: "/b", Action: "fixed", Status: 404}, pve.LBHTTPRule{PathPrefix: "/c", Action: "fixed", Status: 503}
	edited := b
	edited.Status = 403
	spec := func(port int, protocol string, cookie *pve.LBPersistence, rules ...pve.LBHTTPRule) pve.LBSpec {
		return pve.LBSpec{Listeners: []pve.LBListener{{Port: port, Protocol: protocol, Pool: "web", Rules: rules}}, Pools: []pve.LBPool{{Name: "web", Protocol: "http", SessionPersistence: cookie}}}
	}
	hour := &pve.LBPersistence{Type: "cookie", Timeout: 3600}
	old := spec(80, "http", hour, a, b, c)
	members := spec(80, "http", hour, a, b, c)
	members.Pools[0].Members = []pve.LBMember{{ServerID: "101", Port: 80}}
	renamed := spec(80, "http", hour)
	renamed.Listeners[0].Pool, renamed.Pools[0].Name = "api", "api"
	for name, tc := range map[string]struct {
		next pve.LBSpec
		want bool
	}{
		"unchanged":           {spec(80, "http", hour, a, b, c), false},
		"middle removed":      {spec(80, "http", hour, a, c), false},
		"one kept":            {spec(80, "http", hour, b), false},
		"all removed":         {spec(80, "http", nil), false},
		"listener removed":    {pve.LBSpec{}, false},
		"members changed":     {members, false},
		"source_ip instead":   {spec(80, "http", &pve.LBPersistence{Type: "source_ip"}, a), false},
		"reordered":           {spec(80, "http", hour, c, a), true},
		"edited":              {spec(80, "http", hour, a, edited), true},
		"inserted":            {spec(80, "http", hour, a, edited, c), true},
		"twice":               {spec(80, "http", hour, a, a), true},
		"moved to a port":     {spec(81, "http", nil, a), true},
		"moved to a protocol": {spec(80, "https", nil, a), true},
		"cookie retimed":      {spec(80, "http", &pve.LBPersistence{Type: "cookie"}), true},
		"cookie to https":     {spec(443, "https", hour), true},
		"cookie pool renamed": {renamed, true},
	} {
		if got := lbHTTPAdds(old, tc.next); got != tc.want {
			t.Errorf("%s: adds = %v, want %v", name, got, tc.want)
		}
	}
	if !lbHTTPAdds(spec(80, "http", nil), spec(80, "http", hour)) {
		t.Error("a first cookie is not new")
	}
}

// A rule whose certificate expired may stay and shift up by a removal. Put on the other side of a rule, it is asked
// about again: ahead of a catch-all it would begin to send clients to that certificate.
func TestLBHTTPUncoveredReorder(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	valid := pve.LBCertificate{DNSNames: []string{"shop.example.org"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	expired := valid
	expired.NotAfter = now.Add(-time.Minute)
	all := pve.LBHTTPRule{PathPrefix: "/", Action: "fixed", Status: 403}
	edited := all
	edited.Status = 404
	off := pve.LBHTTPRule{Path: "/off", Action: "fixed", Status: 503}
	redirect := pve.LBHTTPRule{Host: "shop.example.org", Action: "redirect_https"}
	forward := pve.LBHTTPRule{Host: "shop.example.org", Action: "forward", Pool: "web"}
	// n is the named rule, a the catch-all, e the catch-all edited, o another rule.
	for name, tc := range map[string]struct {
		old, next string
		refused   bool
	}{
		"unchanged":             {"ano", "ano", false},
		"shifted by a removal":  {"aon", "on", false},
		"others reordered":      {"aon", "oan", false},
		"promoted":              {"an", "na", true},
		"catch-all put behind":  {"aon", "ona", true},
		"promoted over an edit": {"an", "ne", true},
	} {
		for protocol, named := range map[string]pve.LBHTTPRule{"http": redirect, "https": forward} {
			spec := func(order string) pve.LBSpec {
				var rules []pve.LBHTTPRule
				for _, r := range order {
					rules = append(rules, map[rune]pve.LBHTTPRule{'n': named, 'a': all, 'e': edited, 'o': off}[r])
				}
				if protocol == "https" {
					return pve.LBSpec{Listeners: []pve.LBListener{{Port: 443, Protocol: "https", Certificates: []string{"shop"}, Rules: rules}}}
				}
				return pve.LBSpec{Listeners: []pve.LBListener{{Port: 80, Protocol: "http", Rules: rules}, {Port: 443, Protocol: "https", Certificates: []string{"shop"}}}}
			}
			old, next := spec(tc.old), spec(tc.next)
			if why := lbHTTPUncovered(old, next, map[string]*lbCertificate{"shop": {LBCertificate: expired, Sealed: "present"}}, now); (why != "") != tc.refused {
				t.Errorf("%s, %s: %q, want refused %v", name, protocol, why, tc.refused)
			}
			if why := lbHTTPUncovered(old, next, map[string]*lbCertificate{"shop": {LBCertificate: valid, Sealed: "present"}}, now); why != "" {
				t.Errorf("%s, %s with a valid certificate: %q", name, protocol, why)
			}
		}
	}
}

func TestLBUpdateConfigRejectsInvalidExpected(t *testing.T) {
	for _, tc := range []struct{ name, baseline string }{
		{"null", `null`},
		{"array", `[]`},
		{"empty object", `{}`},
		{"omits pools", `{"listeners":null}`},
		{"omits listeners", `{"pools":[]}`},
		{"extra key", `{"listeners":[],"pools":[],"status":"ACTIVE"}`},
		{"not a list", `{"listeners":{},"pools":[]}`},
		{"null entry", `{"listeners":[],"pools":[null]}`},
		{"invalid port", `{"listeners":[{"port":65536,"pool":"web"}],"pools":[{"name":"web","protocol":"http","algorithm":"roundrobin","members":null}]}`},
		{"wrong field type", `{"listeners":[],"pools":[{"name":"web","protocol":"http","algorithm":"roundrobin","members":[{"serverId":101,"port":8080}]}]}`},
		{"unknown nested field", `{"listeners":[],"pools":[{"name":"web","protocol":"http","algorithm":"roundrobin","members":[{"serverId":"101","port":8080,"weigth":2}]}]}`},
		{"missing members", `{"listeners":[],"pools":[{"name":"web","protocol":"http","algorithm":"roundrobin"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data map[string]any
			if err := json.Unmarshal([]byte(`{"listeners":[],"pools":[],"expected":`+tc.baseline+`}`), &data); err != nil {
				t.Fatal(err)
			}
			h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
				t.Error("invalid baseline reached the Proxmox client factory")
				return nil, errors.New("not to be reached")
			}}
			err := h.pveLBUpdateConfig(t.Context(), &externalservice.ExternalService{}, &Project{}, &cloud.CloudResource{}, data)
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusBadRequest || !strings.Contains(he.Msg, "expected") {
				t.Fatalf("got %v, want a 400 identifying expected", err)
			}
		})
	}
}

func TestLBExpectedConfigReadShape(t *testing.T) {
	// A legacy listener's protocol can be absent. Certificate and member fields belong in the read baseline,
	// even though desired input validation clears them before Proxmox is consulted.
	const listeners = `[{"pool":"web","port":80},{"pool":"web","port":443,"protocol":"https","certificates":["c1"],"certFiles":["c1.pem"]}]`
	const pools = `[{"name":"web","protocol":"http","algorithm":"roundrobin","members":[{"serverId":"101","port":8080,"weight":1,"address":"10.0.0.23","stamp":"123","missing":true}]}]`
	decode := func(raw string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	live := decode(`{"id":"abc","status":"ACTIVE","listeners":` + listeners + `,"pools":` + pools + `}`)
	row := &cloud.CloudResource{Data: map[string]any{lbDataKey: live}}
	for _, tc := range []struct {
		name, expected string
		match          bool
	}{
		{"as read", `{"pools":` + pools + `,"listeners":` + listeners + `}`, true},
		{"listener order", `{"listeners":[{"pool":"web","port":443,"protocol":"https","certificates":["c1"],"certFiles":["c1.pem"]},{"pool":"web","port":80}],"pools":` + pools + `}`, false},
		{"defaulted field", `{"listeners":` + strings.Replace(listeners, `"port":80`, `"port":80,"protocol":"http"`, 1) + `,"pools":` + pools + `}`, false},
		{"cert file", `{"listeners":` + strings.Replace(listeners, `"c1.pem"`, `"c2.pem"`, 1) + `,"pools":` + pools + `}`, false},
		{"member address", `{"listeners":` + listeners + `,"pools":` + strings.Replace(pools, `"10.0.0.23"`, `"10.0.0.24"`, 1) + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline, err := lbExpectedConfig(map[string]any{"expected": decode(tc.expected)})
			if err != nil {
				t.Fatal(err)
			}
			err = lbCheckExpected(row, baseline)
			if tc.match {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				var he *httpx.HTTPError
				if !errors.As(err, &he) || he.Status != http.StatusConflict {
					t.Fatalf("expected a conflict, got %v", err)
				}
			}
		})
	}
}

func TestLBMemberVM(t *testing.T) {
	vm := func(pool, tags string) pve.ClusterResource { return pve.ClusterResource{Pool: pool, Tags: tags} }
	stamped := pve.CreatedTag(100)
	cases := []struct {
		name   string
		vm     pve.ClusterResource
		listed bool
		id     string
		stamp  string
		ok     bool
	}{
		{"own server, new member", vm("p-a", stamped), true, "7", "", true},
		{"own server, same stamp", vm("p-a", stamped), true, "7", "100", true},
		{"another project's server", vm("p-b", stamped), true, "7", "", false},
		{"no such server", vm("", ""), false, "7", "", false},
		{"the appliance itself", vm("p-a", stamped), true, "9", "", false},
		{"another balancer's appliance", vm("p-a", stamped+";"+pve.LBTag("x")), true, "7", "", false},
		{"template", pve.ClusterResource{Pool: "p-a", Template: 1}, true, "7", "", false},
		{"vmid reused in the project", vm("p-a", pve.CreatedTag(200)), true, "7", "100", false},
		{"dead node keeps its member", pve.ClusterResource{Pool: "p-a", NodeDown: true}, true, "7", "100", true},
	}
	for _, c := range cases {
		if _, ok := lbMemberVM(c.vm, c.listed, "p-a", c.id, "9", c.stamp); ok != c.ok {
			t.Errorf("%s: got %v", c.name, ok)
		}
	}
}

func TestLBMemberIP(t *testing.T) {
	lb := &loadBalancer{NetworkID: "vnet1", PrivateIP: "10.0.1.12", PrivatePrefix: 24}
	row := func(project, network, nic, ip string) []PublicIP {
		return []PublicIP{{ProjectID: project, NetworkID: network, NIC: nic, IP: ip}}
	}
	if got := lbMemberIP(row("a", "vnet1", "net0", "10.0.1.5"), "a", lb); got != "10.0.1.5" {
		t.Fatalf("own address refused: %q", got)
	}
	for name, held := range map[string][]PublicIP{
		"another project's row": row("b", "vnet1", "net0", "10.0.1.5"),
		"another network":       row("a", "vnet2", "net0", "10.0.1.5"),
		"a public NIC":          row("a", "vnet1", "net1", "10.0.1.5"),
		"outside the subnet":    row("a", "vnet1", "net0", "10.0.2.5"),
		"garbage":               row("a", "vnet1", "net0", "10.0.1.5\nserver x"),
	} {
		if got := lbMemberIP(held, "a", lb); got != "" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func TestLBOwnerOf(t *testing.T) {
	saved := loadBalancer{ID: "a", Name: "saved", ServerID: "7"}
	building := loadBalancer{ID: "b", Name: "building"}
	server := func(tag string) *cloud.CloudResource {
		data := map[string]any{}
		if tag != "" {
			data["loadBalancerId"] = tag
		}
		return &cloud.CloudResource{Type: cloud.TypeServer, Data: map[string]any{"server": data}}
	}
	balancers := []loadBalancer{saved, building}
	cases := []struct {
		name   string
		server *cloud.CloudResource
		id     string
		owner  string
	}{
		{"the saved balancer's VM", server("a"), "7", "saved"},
		{"sampled before the balancer's row knows its VM", server("b"), "8", "building"},
		{"tag with no balancer row left", server("gone"), "8", ""},
		{"a disk on a VM with no row yet", nil, "7", "saved"},
		{"a new server on the balancer's old vmid", server(""), "7", ""},
		{"a tenant's server", server(""), "9", ""},
		{"nothing known", nil, "9", ""},
	}
	for _, c := range cases {
		got := ""
		if lb := lbOwnerOf(c.server, c.id, balancers); lb != nil {
			got = lb.Name
		}
		if got != c.owner {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
}

// A row with no id must not match what an untagged VM's tag reads, so it owns nothing and a delete refuses it.
func TestLBRowWithNoID(t *testing.T) {
	for name, data := range map[string]map[string]any{
		"no data":  nil,
		"empty":    {lbDataKey: map[string]any{}},
		"blank id": {lbDataKey: map[string]any{"id": "", "name": "x", "serverId": "7"}},
	} {
		cr := &cloud.CloudResource{ExternalID: "lb-x", Type: cloud.TypeLoadBalancer, Data: data}
		if lb, err := lbOfRow(cr); err == nil {
			t.Errorf("%s: read as %+v", name, lb)
		}

		untagged := &cloud.CloudResource{Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{}}}
		if lb := lbOwnerOf(untagged, "9", lbsOfRows([]cloud.CloudResource{*cr})); lb != nil {
			t.Errorf("%s: owns an untagged server", name)
		}

		reached := false
		h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
			reached = true
			return nil, errors.New("not to be reached")
		}}
		if err := h.pveDeleteLoadBalancer(context.Background(), nil, &Project{}, cr); err == nil || reached {
			t.Errorf("%s: delete went on to the cluster: %v", name, err)
		}
	}
	if lb, err := lbOfRow(&cloud.CloudResource{Data: map[string]any{lbDataKey: map[string]any{"id": "a"}}}); err != nil || lb.ID != "a" {
		t.Fatalf("good row: %+v, %v", lb, err)
	}
}

func TestLBStopWhileDisabled(t *testing.T) {
	server := &cloud.CloudResource{Type: cloud.TypeServer}
	disk := &cloud.CloudResource{Type: cloud.TypeVolume}
	disabled, enabled := &Project{Status: StatusDisabled}, &Project{Status: StatusEnabled}
	invoke := map[string]any{"action": "stop"}
	cases := []struct {
		name   string
		proj   *Project
		cr     *cloud.CloudResource
		action string
		data   map[string]any
		want   bool
	}{
		{"suspended, stop", disabled, server, "STOP", nil, true},
		{"suspended, stop through INVOKEACTION", disabled, server, "INVOKEACTION", invoke, true},
		{"suspended, set password", disabled, server, "SET_PASSWORD", nil, false},
		{"suspended, its disk", disabled, disk, "DETACH", nil, false},
		{"not suspended, stop", enabled, server, "STOP", nil, false},
	}
	for _, c := range cases {
		if got := lbStopWhileDisabled(c.proj, c.cr, c.action, c.data); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

// A row is never written older than it was read: the update would be dropped, and nobody told. The replica that wrote it
// last can have a clock that is ahead of this one's.
func TestLBRowKeepsALaterStamp(t *testing.T) {
	ahead := time.Now().UTC().Add(time.Minute)
	cr := &cloud.CloudResource{UpdatedAt: &ahead}
	if err := setLBRow(cr, &loadBalancer{ID: "abc"}); err != nil || cr.UpdatedAt.Before(ahead) {
		t.Fatalf("written as of %v (%v), read as of %v", cr.UpdatedAt, err, ahead)
	}
	behind := time.Now().UTC().Add(-time.Minute)
	cr.UpdatedAt = &behind
	if err := setLBRow(cr, &loadBalancer{ID: "abc"}); err != nil || time.Since(*cr.UpdatedAt) > 30*time.Second {
		t.Fatalf("written as of %v (%v), want now", cr.UpdatedAt, err)
	}
}
