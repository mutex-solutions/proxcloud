package pve

import (
	"net/http"
	"strings"
	"testing"
)

func TestRunnerSiteTopologyEvidence(t *testing.T) {
	const cidr, gateway, deny = "10.35.2.0/24", "10.35.2.1", "203.0.113.8/32"
	good := fakeRoutes{
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("path") == "/access" {
				w.Write([]byte(`{"data":{"/access":{"Sys.Audit":1}}}`))
			} else {
				w.Write([]byte(`{"data":{"/sdn/zones":{"SDN.Audit":1}}}`))
			}
		},
		"GET /api2/json/access/acl":                         say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/zones":                  say(`{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1"}]}`),
		"GET /api2/json/cluster/sdn/vnets":                  say(`{"data":[{"vnet":"pcrunnet","zone":"pcrunzon","digest":"stable"}]}`),
		"GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets": say(`{"data":[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","gateway":"10.35.2.1","snat":1}]}`),
		"GET /api2/json/cluster/status":                     say(`{"data":[{"name":"pve1","type":"node","ip":"203.0.113.8"}]}`),
		"GET /api2/json/nodes/pve1/network":                 say(`{"data":[{"iface":"vmbr0","address":"203.0.113.8"}]}`),
		"GET /api2/json/cluster/firewall/options":           say(`{"data":{"enable":1}}`),
		"GET /api2/json/nodes":                              say(`{"data":[{"node":"pve1","status":"online"}]}`),
		"GET /api2/json/nodes/pve1/firewall/options":        say(`{"data":{"nftables":1}}`),
		"GET /api2/json/cluster/firewall/groups":            say(`{"data":[]}`),
		"GET /api2/json/cluster/firewall/ipset":             say(`{"data":[]}`),
		"GET /api2/json/cluster/resources":                  say(`{"data":[]}`),
		"GET /api2/json/cluster/firewall/rules":             say(`{"data":[]}`),
	}
	for _, tc := range []struct{ name, path, body string }{
		{name: "qualified shape"},
		{"missing ACL visibility", "GET /api2/json/access/permissions", `{"data":null}`},
		{"DHCP enabled", "GET /api2/json/cluster/sdn/zones", `{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1","dhcp":"dnsmasq"}]}`},
		{"shared runner zone", "GET /api2/json/cluster/sdn/vnets", `{"data":[{"vnet":"pcrunnet","zone":"pcrunzon","digest":"stable"},{"vnet":"tenant","zone":"pcrunzon","digest":"tenant"}]}`},
		{"unapplied subnet", "GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets", `{"data":[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","gateway":"10.35.2.1","snat":1,"pending":{}}]}`},
		{"bridge collides", "GET /api2/json/nodes/pve1/network", `{"data":[{"iface":"pcrunnet","address":"203.0.113.8"}]}`},
		{"unreviewed node address", "GET /api2/json/nodes/pve1/network", `{"data":[{"iface":"vmbr0","address":"8.8.4.4"}]}`},
		{"nftables disabled", "GET /api2/json/nodes/pve1/firewall/options", `{"data":{"nftables":0}}`},
		{"unknown cluster rules", "GET /api2/json/cluster/firewall/rules", `{"data":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := fakeRoutes{}
			for k, v := range good {
				routes[k] = v
			}
			if tc.path != "" {
				routes[tc.path] = say(tc.body)
			}
			routes["GET /api2/json/cluster/sdn/vnets/tenant/subnets"] = say(`{"data":[{"cidr":"10.99.0.0/24"}]}`)
			_, client := fakePVE(t, routes)
			proof, err := client.RunnerTopologyEvidence(t.Context(), "pve1", cidr, gateway, deny)
			if tc.path == "" && (err != nil || len(proof) != 64) || tc.path != "" && (err == nil || proof != "") {
				t.Fatalf("got %q, %v", proof, err)
			}
		})
	}
}

func TestRunnerSiteManagerVersionIsPerNodeAndUnique(t *testing.T) {
	for _, body := range []string{`{"data":null}`, `{"data":[{"Package":"pve-manager","Version":"9.2.99"},{"Package":"pve-manager","Version":"9.2.99"}]}`, `{"data":[{"Package":"pve-manager","Version":"9.2.99"}]}`} {
		_, c := fakePVE(t, fakeRoutes{"GET /api2/json/nodes/runner1/apt/versions": say(body)})
		version, err := c.RunnerManagerVersion(t.Context(), "runner1")
		if strings.Count(body, "pve-manager") == 1 && (err != nil || version != "9.2.99") || strings.Count(body, "pve-manager") != 1 && err == nil {
			t.Fatalf("got %q, %v for %s", version, err, body)
		}
	}
}

func TestRunnerSiteRequiresQuorumOrStandaloneProof(t *testing.T) {
	for _, tc := range []struct {
		data string
		pass bool
	}{
		{`[{"type":"node","name":"pve1","online":1}]`, true},
		{`[{"type":"cluster","name":"site","quorate":1,"nodes":2},{"type":"node","name":"pve1","online":1},{"type":"node","name":"pve2","online":1}]`, true},
		{`[{"type":"cluster","name":"site","quorate":0,"nodes":1},{"type":"node","name":"pve1","online":1}]`, false},
		{`[{"type":"cluster","name":"site","quorate":1,"nodes":2},{"type":"node","name":"pve1","online":1}]`, false},
	} {
		_, c := fakePVE(t, fakeRoutes{"GET /api2/json/cluster/status": say(`{"data":` + tc.data + `}`)})
		if err := c.RunnerClusterReady(t.Context(), "pve1"); (err == nil) != tc.pass {
			t.Fatalf("qualification for %s: %v", tc.data, err)
		}
	}
}
