package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The workers' part of a reservation is what ClusterInfra.Addresses got at create: the first kamajiWorkerAddrs that
// Reserve handed out. The MetalLB part is never a member (C11), in whatever order the rows come back.
func TestKamajiWorkerPart(t *testing.T) {
	pn := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1", Ranges: []string{"10.0.0.2-10.0.0.254"}}
	reserved, _, herr := freeAddresses(pn, []string{"10.0.0.254", "10.0.0.200"}, kamajiWorkerAddrs+kamajiLBAddrs)
	if herr != nil {
		t.Fatal(herr)
	}
	var rows []PublicIP
	for _, ip := range reserved {
		rows = append(rows, PublicIP{IP: ip, NIC: ReservedNIC, ServerID: "k8s:c1"})
	}
	rand.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	got := kamajiWorkerPart(rows)
	if !slices.Equal(got, reserved[:kamajiWorkerAddrs]) {
		t.Fatalf("workers %v, want %v", got, reserved[:kamajiWorkerAddrs])
	}
	for _, metallb := range reserved[kamajiWorkerAddrs:] {
		if slices.Contains(got, metallb) {
			t.Fatalf("MetalLB address %s counted as a worker", metallb)
		}
	}
}

// A Machine can be deleting while its Node is still Ready and serving. Check the
// actual pool, including selectors and the addresses the gateway will not admit.
func TestLBClusterWorkerDrain(t *testing.T) {
	const old, other = "192.0.2.10", "192.0.2.11"
	nodes := []lbgw.Node{
		{Name: "leaving", Address: old, Drain: &lbgw.DrainHint{Cordoned: true, Ready: true}},
		{Name: "staying", Address: other, Drain: &lbgw.DrainHint{Ready: true, Local: []string{"both"}}},
	}
	accepted := []string{old, other}
	machines := map[string]bool{"leaving": true, "staying": false}
	check := func(when string, want ...string) {
		t.Helper()
		services := []lbgw.Service{{UID: "web"}, {UID: "selected", Nodes: &[]string{old}},
			{UID: "local", ExternalTrafficPolicy: "Local"}, {UID: "both", ExternalTrafficPolicy: "Local"}}
		now := time.Now()
		st := &lbgw.State{Services: services, Nodes: accepted, UpdatedAt: &now}
		before := lbStateDigest(st)
		lbDrainWorkers(st, nodes, machines)
		if services[0].Nodes != nil {
			t.Fatal("a transient drain overwrote the selector a TLS hold will reuse")
		}
		if (before != lbStateDigest(st)) != (len(want) < len(accepted)) {
			t.Fatalf("%s: unexpected change to the state digest", when)
		}
		for _, s := range services {
			s.Ports = []lbgw.Port{{Port: 80, NodePort: 30080}}
			room := lbClusterRoom{nodes: accepted, svcs: []lbClusterSvc{{UID: s.UID}}, has: map[string]lbgw.Service{s.UID: s}}
			spec, _ := room.spec(lbDrainMembers(st))
			pool := spec.Pools[0]
			var got []string
			for _, m := range pool.Members {
				got = append(got, m.Address)
			}
			expect := want
			switch s.UID {
			case "selected":
				expect = []string{old}
			case "local": // no other ready local endpoint
				expect = accepted
			}
			if !slices.Equal(got, expect) {
				t.Errorf("%s: %s members %v, want %v", when, s.UID, got, expect)
			}
		}
	}
	check("deleting before shutdown", other)
	machines["leaving"] = false
	check("cordon alone", old, other)
	machines["leaving"], machines["staying"] = true, true
	check("both leaving", old, other)
	delete(machines, "staying")
	check("unknown alternative", old, other)
	machines["staying"] = false
	nodes[1].Drain.Ready = false
	check("only other node is NotReady", old, other)
	nodes[1].Drain.Ready = true
	accepted = []string{old}
	check("only other address is not a worker", old)
	nodes = nodes[:1]
	check("last worker", old)
}

// An early removal stands only while the controller keeps reporting. A worker stuck in its drain still serves; if
// the staying worker then fails while the controller is silent, no PUT says so. The saved state must not keep the
// pool at the failed worker alone, whoever reads it: a forced pass or the first one after a restart.
func TestLBClusterStaleDrainRestoresPool(t *testing.T) {
	const leaving, staying = "192.0.2.10", "192.0.2.11"
	s := lbgw.Service{UID: "web", ExternalTrafficPolicy: "Local", HealthCheckNodePort: 31000, Ports: []lbgw.Port{{Port: 80, NodePort: 30080, Protocol: "TCP"}}}
	st := &lbgw.State{ID: "c1", Nodes: []string{leaving, staying}, Services: []lbgw.Service{s}}
	lbDrainWorkers(st, []lbgw.Node{
		{Name: "leaving", Address: leaving, Drain: &lbgw.DrainHint{Cordoned: true, Ready: true, Local: []string{s.UID}}},
		{Name: "staying", Address: staying, Drain: &lbgw.DrainHint{Ready: true, Local: []string{s.UID}}},
	}, map[string]bool{"leaving": true, "staying": false})
	members := func(age time.Duration) []string {
		t.Helper()
		at := time.Now().Add(-age)
		st.UpdatedAt = &at
		lb := &loadBalancer{ID: "lb", Cluster: &lbCluster{ID: "c1", Services: []lbClusterSvc{{UID: s.UID, VIP: "203.0.113.9"}}}}
		if err := (&Handler{}).lbClusterDesired(t.Context(), &externalservice.ExternalService{}, &Project{ID: "p1"}, lb, st); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range lb.LBSpec.Pools[0].Members {
			got = append(got, m.Address)
		}
		return got
	}
	if got := members(lbDrainTTL - 10*time.Second); !slices.Equal(got, []string{staying}) {
		t.Fatalf("a removal the controller just renewed: members %v", got)
	}
	fresh := lbStateDigest(st)
	if got := members(lbDrainTTL + time.Second); !slices.Equal(got, []string{leaving, staying}) {
		t.Fatalf("a removal no PUT renewed: members %v", got)
	}
	// The PUT that renews it must start a pass again, and the timer's pass must be due.
	if stale := lbStateDigest(st); stale == fresh {
		t.Fatal("the digest of a removal that ran out is the one of the removal")
	}
}

// A worker's node ports may be silent for some seconds after its Node is Ready: it joins a pool that somebody else
// serves lbJoinWait later. Every put is a controller's request on the fake clock, on top of the state of the last one.
func TestLBClusterWorkerJoin(t *testing.T) {
	const w1, w2, w3 = "192.0.2.11", "192.0.2.12", "192.0.2.13"
	type cluster struct {
		t        *testing.T
		st       *lbgw.State
		nodes    []lbgw.Node
		deleting map[string]bool
		since    map[string]time.Time
		services []lbgw.Service
	}
	members := func(c *cluster, uid string) (got []string) {
		room := lbClusterRoom{nodes: c.st.Nodes, has: map[string]lbgw.Service{}}
		for _, s := range c.st.Services {
			if s.UID == uid {
				room.svcs, room.has[uid] = []lbClusterSvc{{UID: uid}}, s
			}
		}
		spec, _ := room.spec(lbDrainMembers(c.st))
		for _, m := range spec.Pools[0].Members {
			got = append(got, m.Address)
		}
		return got
	}
	expect := func(c *cluster, when string, want ...string) {
		c.t.Helper()
		if got := members(c, "web"); !slices.Equal(got, want) {
			c.t.Fatalf("%s: members %v, want %v", when, got, want)
		}
	}
	put := func(c *cluster) {
		now := time.Now()
		st := &lbgw.State{ID: "c1", Services: slices.Clone(c.services), UpdatedAt: &now}
		for _, n := range c.nodes {
			st.Nodes = append(st.Nodes, n.Address)
		}
		lbDrainWorkers(st, c.nodes, c.deleting)
		lbJoinWorkers(st, c.st, c.nodes, c.deleting, c.since)
		raw, err := json.Marshal(st) // as the store keeps it
		if err != nil {
			c.t.Fatal(err)
		}
		c.st = &lbgw.State{}
		if err := json.Unmarshal(raw, c.st); err != nil {
			c.t.Fatal(err)
		}
	}
	add := func(c *cluster, name, ip string, readyFor time.Duration) {
		c.nodes = append(c.nodes, lbgw.Node{Name: name, Address: ip, Drain: &lbgw.DrainHint{Ready: true}})
		c.deleting[name], c.since[name] = false, time.Now().Add(-readyFor)
	}
	run := func(name string, f func(t *testing.T, c *cluster)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &cluster{t: t, deleting: map[string]bool{}, since: map[string]time.Time{},
					services: []lbgw.Service{{UID: "web", Ports: []lbgw.Port{{Port: 80, NodePort: 30080}}}}}
				add(c, "w1", w1, time.Hour)
				put(c)
				expect(c, "first state", w1)
				f(t, c)
			})
		})
	}
	run("for 15 s, without another PUT", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, 2*time.Second)
		put(c)
		expect(c, "Ready for 2 s", w1)
		if !slices.Equal(c.st.Nodes, []string{w1, w2}) {
			t.Fatalf("the state lost the worker: %v", c.st.Nodes)
		}
		narrowed := lbStateDigest(c.st)
		time.Sleep(10 * time.Second)
		put(c) // the controller sends a changed state twice
		expect(c, "10 s later", w1)
		if lbStateDigest(c.st) != narrowed {
			t.Error("the same state again starts a pass")
		}
		time.Sleep(5 * time.Second)
		expect(c, "15 s later", w1, w2)
		if lbStateDigest(c.st) == narrowed {
			t.Error("no pass is due at the end of the wait")
		}
		c.since["w2"] = time.Now() // a reboot
		put(c)
		expect(c, "a member whose Ready condition changed", w1, w2)
	})
	run("each worker its own wait", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, 0)
		put(c)
		time.Sleep(14 * time.Second)
		add(c, "w3", w3, 0)
		put(c)
		expect(c, "one second before w2 is due", w1)
		time.Sleep(time.Second)
		expect(c, "w2 is due", w1, w2)
		time.Sleep(14 * time.Second)
		expect(c, "w3 is due", w1, w2, w3)
	})
	run("clocks that differ", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, -time.Hour)
		put(c)
		expect(c, "a time an hour ahead", w1)
		time.Sleep(lbJoinWait)
		expect(c, "15 s after the worker was first sent", w1, w2)
		add(c, "w3", w3, 0)
		delete(c.since, "w3")
		put(c)
		expect(c, "Cluster API has not seen the new worker's Ready", w1, w2)
	})
	run("Ready for long", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, lbJoinWait)
		put(c)
		expect(c, "a node labelled in again", w1, w2)
	})
	run("NotReady before it joined, then the other one leaves", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, 0)
		put(c)
		time.Sleep(time.Second)
		c.nodes[1].Drain.Ready = false
		delete(c.since, "w2")
		put(c)
		expect(c, "w1 serves", w1)
		time.Sleep(11 * time.Second)
		c.nodes = c.nodes[1:]
		put(c)
		expect(c, "w1 is gone", w2)
	})
	run("a selector kept for a held change", func(t *testing.T, c *cluster) {
		c.services[0].Nodes = &[]string{w1, w2}
		add(c, "w2", w2, 0)
		put(c)
		expect(c, "w1 serves", w1)
		c.services = c.st.Services // what lbClusterTLS keeps
		c.nodes = c.nodes[1:]
		put(c)
		expect(c, "w1 is gone", w2)
	})
	run("per Service", func(t *testing.T, c *cluster) {
		ports := c.services[0].Ports
		c.services = append(c.services, lbgw.Service{UID: "new", Ports: ports, Nodes: &[]string{w2}},
			lbgw.Service{UID: "local", Ports: ports, ExternalTrafficPolicy: "Local"},
			lbgw.Service{UID: "both", Ports: ports, ExternalTrafficPolicy: "Local"})
		c.nodes[0].Drain.Local = []string{"both"}
		add(c, "w2", w2, 0)
		put(c)
		for uid, want := range map[string][]string{"web": {w1}, "new": {w2}, "local": {w1, w2}, "both": {w1}} {
			if got := members(c, uid); !slices.Equal(got, want) {
				t.Errorf("%s: members %v, want %v", uid, got, want)
			}
		}
		c.nodes[0].Drain.Local = []string{"both", "local"}
		put(c)
		if got := members(c, "local"); !slices.Equal(got, []string{w1, w2}) {
			t.Errorf("a member was taken out again: %v", got)
		}
	})
	run("beside a worker that leaves", func(t *testing.T, c *cluster) {
		add(c, "w3", w3, time.Hour)
		put(c)
		add(c, "w2", w2, 0)
		c.deleting["w1"] = true
		put(c)
		expect(c, "w1 leaves, w2 waits", w3)
		time.Sleep(lbJoinWait)
		expect(c, "w2 is due", w3, w2)
	})
	// Nobody who serves for sure: the new worker joins at once.
	for name, f := range map[string]func(c *cluster){
		"NotReady":          func(c *cluster) { c.nodes[0].Drain.Ready = false },
		"as new":            func(c *cluster) { c.since["w1"] = time.Now().Add(-10 * time.Second) },
		"no Ready time":     func(c *cluster) { delete(c.since, "w1") },
		"older controller":  func(c *cluster) { c.nodes[0].Drain, c.nodes[1].Drain = nil, nil },
		"pool not known":    func(c *cluster) { c.st = nil },
		"Machines not read": func(c *cluster) { c.deleting, c.since = nil, nil },
	} {
		run("at once: "+name, func(t *testing.T, c *cluster) {
			add(c, "w2", w2, 0)
			f(c)
			put(c)
			expect(c, name, w1, w2)
		})
	}
	run("at once: the only other one leaves", func(t *testing.T, c *cluster) {
		add(c, "w2", w2, 0)
		put(c)
		expect(c, "w1 serves", w1)
		c.deleting["w1"] = true
		put(c)
		expect(c, "w1 leaves", w2)
	})
}

// A tenant's edit or delete of a cluster's balancer answers 409; its own balancers are untouched by the guard.
func TestLBClusterGuard(t *testing.T) {
	row := func(lb *loadBalancer) *cloud.CloudResource {
		cr := &cloud.CloudResource{Type: cloud.TypeLoadBalancer}
		if err := setLBRow(cr, lb); err != nil {
			t.Fatal(err)
		}
		return cr
	}
	if herr := lbClusterGuard(row(&loadBalancer{ID: "abc", HA: true, Cluster: &lbCluster{ID: "c1"}})); herr == nil || herr.Status != http.StatusConflict {
		t.Fatalf("cluster balancer: %v", herr)
	}
	if herr := lbClusterGuard(row(&loadBalancer{ID: "abc", HA: true})); herr != nil {
		t.Fatalf("tenant balancer: %v", herr)
	}
	id := lbClusterExternalID("c1")
	if id != lbClusterExternalID("c1") || id == lbClusterExternalID("c2") || len(id) != len("lb-")+12 || !pve.LBNameOK("k8s-"+id[3:]) {
		t.Fatalf("external id %q", id)
	}
	if _, err := lbOfRow(row(&loadBalancer{ID: id[3:]})); err != nil {
		t.Fatal(err)
	}
}

// One pool per Service port of the workers' node port in mode tcp, one listener on the Service's own address; policy
// Local is checked over HTTP on healthCheckNodePort.
func TestLBClusterServiceSpec(t *testing.T) {
	w := lbgw.Service{UID: "u", Ports: []lbgw.Port{{Port: 80, NodePort: 30080}, {Port: 443, NodePort: 30443}},
		ExternalTrafficPolicy: "Local", HealthCheckNodePort: 32000, ProxyProtocol: true, SourceRanges: []string{"198.51.100.0/24"}}
	spec := lbClusterServiceSpec(pve.LBSpec{Pools: []pve.LBPool{{Name: "s0-0"}}}, w, "203.0.113.10", []string{"10.0.0.250", "10.0.0.249"})
	if len(spec.Pools) != 3 || len(spec.Listeners) != 2 {
		t.Fatalf("%+v", spec)
	}
	p := spec.Pools[2]
	if !pve.LBNameOK(p.Name) || !strings.HasSuffix(p.Name, "-30443") || p.Name == spec.Pools[1].Name || p.Protocol != "tcp" || !p.ProxyProtocol || p.HealthCheck == nil || p.HealthCheck.Port != 32000 ||
		len(p.Members) != 2 || !p.Members[0].Node || p.Members[0].Port != 30443 || p.Members[1].Address != "10.0.0.249" {
		t.Fatalf("pool %+v", p)
	}
	if l := spec.Listeners[1]; l.VIP != "203.0.113.10" || l.Port != 443 || l.Pool != p.Name || l.SourceRanges[0] != "198.51.100.0/24" {
		t.Fatalf("listener %+v", l)
	}
	w.ExternalTrafficPolicy = "Cluster"
	if spec := lbClusterServiceSpec(pve.LBSpec{}, w, "203.0.113.10", nil); spec.Pools[0].HealthCheck != nil {
		t.Fatal("policy Cluster takes the TCP check on the node port")
	}
	// A pool is named by its Service and its node port, not by its place: the same pool whatever comes before it and
	// whichever of the Service's ports it is, and another Service's pool on another name (drill N3-8).
	other := lbgw.Service{UID: "v", Ports: []lbgw.Port{{Port: 80, NodePort: 31080}}}
	alone := lbClusterServiceSpec(pve.LBSpec{}, lbgw.Service{UID: "u", Ports: w.Ports[1:]}, "203.0.113.10", nil).Pools[0].Name
	after := lbClusterServiceSpec(lbClusterServiceSpec(pve.LBSpec{}, other, "203.0.113.11", nil), w, "203.0.113.10", nil)
	if alone != p.Name || after.Pools[2].Name != p.Name || after.Pools[0].Name == after.Pools[1].Name {
		t.Fatalf("pool names move: %q alone, %q after another Service, was %q", alone, after.Pools[2].Name, p.Name)
	}
}

// A Service as a controller of v0.11.0 sends it makes the spec it made before protocol 2, field for field: its
// balancer's config, and so the hash every appliance is compared with, does not change with the portal's upgrade.
func TestLBClusterServiceSpecOfProtocol1IsUnchanged(t *testing.T) {
	w := lbgw.Service{UID: "u", Namespace: "web", Name: "shop", Ports: []lbgw.Port{{Name: "http", Protocol: "TCP", Port: 80, NodePort: 30080}},
		ExternalTrafficPolicy: "Local", HealthCheckNodePort: 32000, ProxyProtocol: true, SourceRanges: []string{"198.51.100.0/24"}, IPFamilies: []string{"IPv4"}}
	nodes := []string{"10.0.0.250", "10.0.0.249"}
	uid := sha256.Sum256([]byte("u"))
	// What v0.11.0's lbClusterServiceSpec wrote, copied from it.
	was := func(w lbgw.Service) pve.LBSpec {
		var out pve.LBSpec
		for _, p := range w.Ports {
			pool := pve.LBPool{Name: "s" + hex.EncodeToString(uid[:4]) + "-" + strconv.Itoa(p.NodePort), Protocol: "tcp", Algorithm: "roundrobin", ProxyProtocol: w.ProxyProtocol}
			if w.ExternalTrafficPolicy == "Local" {
				pool.HealthCheck = &pve.LBHealthCheck{Type: "http", Port: w.HealthCheckNodePort, Path: "/"}
			}
			for _, n := range nodes {
				pool.Members = append(pool.Members, pve.LBMember{Node: true, Address: n, Port: p.NodePort, Weight: 1})
			}
			out.Pools = append(out.Pools, pool)
			out.Listeners = append(out.Listeners, pve.LBListener{Port: p.Port, Pool: pool.Name, SourceRanges: w.SourceRanges, VIP: "203.0.113.10"})
		}
		return out
	}
	for name, change := range map[string]func(*lbgw.Service){
		"local with PROXY": func(*lbgw.Service) {},
		"cluster, plain": func(w *lbgw.Service) {
			w.ExternalTrafficPolicy, w.HealthCheckNodePort, w.ProxyProtocol = "Cluster", 0, false
		},
	} {
		w := w
		change(&w)
		if got, want := lbClusterServiceSpec(pve.LBSpec{}, w, "203.0.113.10", nodes), was(w); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// k8sServices are Services as a protocol 2 controller sends them, after the gateway's checks: a DNS server on TCP 53
// and UDP 53 (one node port for both, as Kubernetes allocates it) with affinity, a selector and policy Local; a game
// server on UDP with every figure an annotation can set; a web Service with the forwarded-for header, a method, a
// limit and the three timeouts; and one with PROXY version 1 and no health check.
func k8sServices() []lbgw.Service {
	return []lbgw.Service{
		{UID: "dns", Ports: []lbgw.Port{{Protocol: "TCP", Port: 53, NodePort: 30053}, {Protocol: "UDP", Port: 53, NodePort: 30053}},
			ExternalTrafficPolicy: "Local", HealthCheckNodePort: 32000, SessionAffinity: "ClientIP", SessionAffinityTimeout: 600,
			Nodes: &[]string{"10.0.0.249", "10.9.9.9"}, SourceRanges: []string{"198.51.100.0/24"}},
		{UID: "game", Ports: []lbgw.Port{{Protocol: "UDP", Port: 27015, NodePort: 31015}}, ExternalTrafficPolicy: "Cluster",
			Annotations: map[string]string{"proxcloud.io/lb-method": "source", "proxcloud.io/lb-connection-limit": "1000",
				"proxcloud.io/lb-health-monitor-delay": "10", "proxcloud.io/lb-health-monitor-timeout": "4", "proxcloud.io/lb-health-monitor-max-retries": "3",
				"proxcloud.io/lb-health-monitor-max-retries-down": "1", "proxcloud.io/lb-proxy-protocol": "v2", "proxcloud.io/lb-timeout-client-data": "30000"}},
		{UID: "web", Ports: []lbgw.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}, ExternalTrafficPolicy: "Cluster",
			Annotations: map[string]string{"proxcloud.io/lb-x-forwarded-for": "true", "proxcloud.io/lb-method": "LEAST_CONNECTIONS",
				"proxcloud.io/lb-connection-limit": "2000", "proxcloud.io/lb-timeout-client-data": "50000",
				"proxcloud.io/lb-timeout-member-connect": "5000", "proxcloud.io/lb-timeout-member-data": "50000",
				"proxcloud.io/lb-health-monitor-delay": "5", "proxcloud.io/lb-health-monitor-timeout": "3",
				"proxcloud.io/lb-health-monitor-max-retries": "1", "proxcloud.io/lb-health-monitor-max-retries-down": "3"}},
		{UID: "mail", Ports: []lbgw.Port{{Protocol: "TCP", Port: 25, NodePort: 30025}}, ExternalTrafficPolicy: "Cluster",
			Annotations: map[string]string{"proxcloud.io/lb-proxy-protocol": "v1", "proxcloud.io/lb-enable-health-monitor": "false"}},
	}
}

// What the Services of k8sServices make of a cluster's balancer, as the two files an appliance gets. The files are
// goldens beside the renderers' own (internal/cloud/pve/testdata), where the container tests hand every one of them
// to the HAProxy and the keepalived of both appliance images (test/integration/lb_keepalived_test.go).
func TestLBClusterServicesOfProtocol2(t *testing.T) {
	vips := []string{"203.0.113.10", "203.0.113.11", "203.0.113.12", "203.0.113.13"}
	var spec pve.LBSpec
	for i, w := range k8sServices() {
		if _, reason, msg := lbgw.CheckService(&w, i, lbgw.Protocol); reason != "" {
			t.Fatalf("%s is refused: %s %s", w.UID, reason, msg)
		}
		spec = lbClusterServiceSpec(spec, w, vips[i], []string{"10.0.0.250", "10.0.0.249"})
	}
	for name, got := range map[string]string{"lb-k8s-services.cfg": pve.RenderClusterHAProxy(spec, vips), "lvs-k8s-services.conf": pve.RenderLVS(spec, vips)} {
		path := "../../cloud/pve/testdata/" + name
		if os.Getenv("UPDATE_GOLDEN") != "" {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s differs:\n--- got\n%s\n--- want\n%s", name, got, want)
		}
	}
	// A spec the tenant API would take too: the mapping writes nothing a validation refuses. Validate clears what
	// only the platform sets, so it runs on a copy with members a tenant may name.
	check := pve.LBSpec{Listeners: slices.Clone(spec.Listeners)}
	for _, p := range spec.Pools {
		p.Members = nil
		if p.HealthCheck != nil {
			hc := *p.HealthCheck
			p.HealthCheck = &hc
		}
		check.Pools = append(check.Pools, p)
	}
	for i := range check.Listeners {
		check.Listeners[i].Port = 1000 + i // two Services may share a port, each on its own address
	}
	if msg := check.Validate(); msg != "" {
		t.Fatalf("the spec of the Services does not pass the balancer's own validation: %s", msg)
	}

	pool := func(suffix string) pve.LBPool {
		t.Helper()
		i := slices.IndexFunc(spec.Pools, func(p pve.LBPool) bool { return strings.HasSuffix(p.Name, suffix) })
		if i < 0 {
			t.Fatalf("no pool %s in %+v", suffix, spec.Pools)
		}
		return spec.Pools[i]
	}
	// TCP 53 and UDP 53: two listeners on one address and port, two pools on one node port, both checked on the
	// health check node port, both with the affinity, and only the selected node that is a worker behind them.
	tcp, udp := pool("-30053"), pool("-30053-udp")
	for _, p := range []pve.LBPool{tcp, udp} {
		if p.HealthCheck == nil || p.HealthCheck.Type != "http" || p.HealthCheck.Port != 32000 || p.SessionPersistence == nil || p.SessionPersistence.Timeout != 600 ||
			len(p.Members) != 1 || p.Members[0].Address != "10.0.0.249" {
			t.Errorf("pool %s: %+v", p.Name, p)
		}
	}
	if tcp.Protocol != "tcp" || udp.Protocol != "udp" || spec.Listeners[0].Protocol != "" || spec.Listeners[1].Protocol != "udp" ||
		spec.Listeners[0].VIP != spec.Listeners[1].VIP || spec.Listeners[0].Port != spec.Listeners[1].Port {
		t.Errorf("the two listeners of port 53: %+v %+v", spec.Listeners[0], spec.Listeners[1])
	}
	rules := pve.LBListenerRules(spec.Listeners[:2], vips)
	if len(rules) != 2 || rules[0].Proto != "tcp" || rules[1].Proto != "udp" || rules[0].Dest != "203.0.113.10" || rules[1].DPort != "53" || rules[1].Source != "198.51.100.0/24" {
		t.Errorf("firewall rules of port 53: %+v", rules)
	}
	// A UDP port takes what UDP has: no PROXY header, no timeout, no rise, a fall of 2 at least.
	game := pool("-31015-udp")
	if game.ProxyProtocol || game.TimeoutMemberData != 0 || game.Algorithm != "source" || game.HealthCheck == nil ||
		*game.HealthCheck != (pve.LBHealthCheck{Type: "udp-connect", Interval: 10, Timeout: 4, Fall: 2}) {
		t.Errorf("game: %+v %+v", game, game.HealthCheck)
	}
	web, mail := pool("-30080"), pool("-30025")
	if web.Protocol != "http" || web.Algorithm != "leastconn" || *web.HealthCheck != (pve.LBHealthCheck{Type: "tcp", Interval: 5, Timeout: 3, Rise: 1, Fall: 3}) ||
		web.TimeoutMemberConnect != 5000 || web.TimeoutMemberData != 50000 {
		t.Errorf("web: %+v %+v", web, web.HealthCheck)
	}
	if !mail.ProxyProtocol || mail.ProxyVersion != 1 || mail.HealthCheck == nil || mail.HealthCheck.Type != "none" {
		t.Errorf("mail: %+v %+v", mail, mail.HealthCheck)
	}
	// A selector that matches no worker leaves a Service without a member, and still with its listener.
	none := lbClusterServiceSpec(pve.LBSpec{}, lbgw.Service{UID: "x", Ports: []lbgw.Port{{Port: 80, NodePort: 30080}}, Nodes: &[]string{}}, "203.0.113.10", []string{"10.0.0.250"})
	if len(none.Listeners) != 1 || len(none.Pools[0].Members) != 0 {
		t.Errorf("an empty selection: %+v", none)
	}
}

// A Compose site with the gateway listener (an endpoint) but no gateway token on its compute provider: a new cluster
// gets no CSI gateway, and so no StorageClass.
func TestComposeListenerWithoutTokenGetsNoStorageClass(t *testing.T) {
	h := &Handler{csiGW: &CSIGateway{Endpoint: csigw.Endpoint{URL: "https://192.0.2.7:8444", CA: "CA"}}}
	compute := &externalservice.ExternalService{Config: map[string]any{}}
	gateway, err := h.kamajiGatewayCSI(kamaji.Config{ChartVersion: "0.1.16"}, compute)
	if err != nil || gateway {
		t.Fatalf("gateway %v %v", gateway, err)
	}
	if classes := kamajiTenantClasses(gateway, kamaji.ClusterDefaults{}, []kamaji.StorageClass{{Name: "local", Storage: "local-lvm"}}); len(classes) != 0 {
		t.Fatalf("classes %v", classes)
	}
}

// A cluster gets the load balancer controller only when every gate holds, and the first one that does not is named:
// that text is what the operator's "Enable load balancer controller" answers, and a create without one is as before.
func TestKamajiLBGate(t *testing.T) {
	k8s := &externalservice.ExternalService{ID: "k8s", Config: map[string]any{"cluster": map[string]any{
		"loadBalancer": map[string]any{"publicNetworkId": "vmbr1", "flavorId": "lb-small"}}}}
	noLB := &externalservice.ExternalService{ID: "k8s-off", Config: map[string]any{"cluster": map[string]any{}}}
	compute := &externalservice.ExternalService{ID: "pve", Config: map[string]any{"network": map[string]any{"publicNetworks": []any{
		map[string]any{"id": "vmbr1", "cidr": "203.0.113.0/24", "gateway": "203.0.113.1", "ranges": []any{"203.0.113.10-203.0.113.20"}}}}}}
	gw := &CSIGateway{Endpoint: csigw.Endpoint{URL: "https://192.0.2.7:8444", CA: "CA"}}
	cfg := func(chart, image string, d kamaji.ClusterDefaults) kamaji.Config {
		return kamaji.Config{ChartVersion: chart, LBControllerImage: image, Defaults: d}
	}
	ok := cfg("0.1.17", "ghcr.io/mutex-solutions/proxcloud-api:v0.11.0", kamaji.ClusterDefaults{})
	for name, tc := range map[string]struct {
		h    *Handler
		cfg  kamaji.Config
		k8s  *externalservice.ExternalService
		proj *Project
		want string // a part of the reason; "" = every gate holds
	}{
		"every gate":       {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, ok, k8s, &Project{ID: "p1"}, ""},
		"project allows":   {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, ok, k8s, &Project{ID: "p1", PublicNetworkIds: []string{"vmbr1"}}, ""},
		"no store":         {&Handler{csiGW: gw}, ok, k8s, &Project{ID: "p1"}, "store"},
		"no gateway URL":   {&Handler{lbGW: &lbgw.Store{}, csiGW: &CSIGateway{}}, ok, k8s, &Project{ID: "p1"}, "PROXCLOUD_CSI_GATEWAY_URL"},
		"no image":         {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, cfg("0.1.17", "", kamaji.ClusterDefaults{}), k8s, &Project{ID: "p1"}, "PROXCLOUD_LB_CONTROLLER_IMAGE"},
		"shared workers":   {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, cfg("0.1.17", "i", kamaji.ClusterDefaults{Shared: &kamaji.SharedWorkers{Pool: "p"}}), k8s, &Project{ID: "p1"}, "sharedWorkers"},
		"chart 0.1.16":     {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, cfg("0.1.16", "i", kamaji.ClusterDefaults{}), k8s, &Project{ID: "p1"}, "0.1.17 or later"},
		"no provider lb":   {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, ok, noLB, &Project{ID: "p1"}, "config.cluster.loadBalancer"},
		"network refused":  {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, ok, k8s, &Project{ID: "p1", PublicNetworkIds: []string{}}, "vmbr1 is not available"},
		"drill chart tag":  {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, cfg("0.1.17-lb.1", "i", kamaji.ClusterDefaults{}), k8s, &Project{ID: "p1"}, ""},
		"malformed pin":    {&Handler{lbGW: &lbgw.Store{}, csiGW: gw}, cfg("latest", "i", kamaji.ClusterDefaults{}), k8s, &Project{ID: "p1"}, "or later"},
		"no CSI component": {&Handler{lbGW: &lbgw.Store{}, csiGW: nil}, ok, k8s, &Project{ID: "p1"}, "PROXCLOUD_CSI_GATEWAY_URL"},
	} {
		got := tc.h.kamajiLBGate(tc.cfg, tc.k8s, compute, tc.proj)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: gate = %q, want %q", name, got, tc.want)
		}
	}
}

// A Service the balancer refuses while it stands gives up its address like one that went: kept for the cluster when
// the Service asks so and the cluster has room, given back otherwise. Here the Service's config outgrew the
// balancer (20 ports to 64 nodes), which is the one refusal a Service that has an address can get from the row.
func TestLBClusterRefusedServiceKeepsItsAddress(t *testing.T) {
	big := lbgw.Service{UID: "big", Namespace: "web", Name: "big", ExternalTrafficPolicy: "Cluster"}
	for i := range lbgw.MaxPorts {
		big.Ports = append(big.Ports, lbgw.Port{Protocol: "TCP", Port: 8000 + i, NodePort: 30000 + i})
	}
	var nodes []string
	for i := range lbgw.MaxNodes {
		nodes = append(nodes, "10.0.1."+strconv.Itoa(i+1))
	}
	const vip = "203.0.113.9"
	var drain map[string][]string
	var joining map[string]map[string]time.Time
	run := func(keep string, kept int) *lbCluster {
		t.Helper()
		s := big
		if keep != "" {
			s.Annotations = map[string]string{lbgw.OwnPrefix + lbgw.KnobKeepAddress: keep}
		}
		lb := &loadBalancer{ID: "x", PublicNetworkID: "vmbr1", Cluster: &lbCluster{ID: "c1", Services: []lbClusterSvc{{UID: "big", VIP: vip, State: lbgw.StateReady}}}}
		for i := range kept {
			lb.Cluster.Kept = append(lb.Cluster.Kept, "203.0.113."+strconv.Itoa(100+i))
		}
		now := time.Now()
		st := &lbgw.State{ID: "c1", Services: []lbgw.Service{s}, Nodes: nodes, DrainMembers: drain, Joining: joining, UpdatedAt: &now}
		if err := (&Handler{}).lbClusterDesired(t.Context(), &externalservice.ExternalService{}, &Project{ID: "p1"}, lb, st); err != nil {
			t.Fatal(err)
		}
		if got := lb.Cluster.Services[0]; got.State != lbgw.StateRefused || got.Reason != lbgw.ReasonTooLarge || got.VIP != "" || len(lb.VIPs) != 0 {
			t.Fatalf("keep %q: the Service is %+v, addresses %v", keep, got, lb.VIPs)
		}
		return lb.Cluster
	}
	if c := run("true", 0); !slices.Equal(c.Kept, []string{vip}) || len(c.Releasing) != 0 {
		t.Errorf("asked to keep: kept %v, given back %v", c.Kept, c.Releasing)
	}
	if c := run("", 0); len(c.Kept) != 0 || !slices.Equal(c.Releasing, []string{vip}) {
		t.Errorf("not asked: kept %v, given back %v", c.Kept, c.Releasing)
	}
	if c := run("false", 0); len(c.Kept) != 0 || !slices.Equal(c.Releasing, []string{vip}) {
		t.Errorf("asked not to: kept %v, given back %v", c.Kept, c.Releasing)
	}
	// Nor may a worker that waits to join: the config is measured with it in, as it will be.
	joining = map[string]map[string]time.Time{big.UID: {}}
	for _, ip := range nodes[1:] {
		joining[big.UID][ip] = time.Now().Add(time.Minute)
	}
	if c := run("false", 0); !slices.Equal(c.Releasing, []string{vip}) {
		t.Errorf("a Service that cannot fit got in while workers wait: %+v", c)
	}
	// A temporarily smaller pool must not make room for a Service that cannot fit once the drain ends.
	drain = map[string][]string{big.UID: nodes[:1]}
	if c := run("true", lbgw.MaxKeptAddresses); len(c.Kept) != lbgw.MaxKeptAddresses || slices.Contains(c.Kept, vip) || !slices.Equal(c.Releasing, []string{vip}) {
		t.Errorf("the cluster keeps %d already: kept %v, given back %v", lbgw.MaxKeptAddresses, c.Kept, c.Releasing)
	}
}

// Drill Q1-3 of v0.11.1-rc.1: a Service that named an address its cluster does not keep got two Warnings
// LoadBalancerIPIgnored with two texts, the first before it had its pool address ("is not an address this cluster
// keeps") and the second once it had it ("An address is taken when the Service gets its address, not after"), which
// reads as if it had been named too late. "Not kept" is asked before "has an address": one text for the whole life
// of that Service, and the late text only for an address the cluster does keep.
func TestLBClusterAddressEventsNotKeptComesFirst(t *testing.T) {
	kept := []string{"203.0.113.30"}
	said := func(want string, status lbgw.ServiceStatus) string {
		t.Helper()
		evs := lbClusterAddressEvents(kept, &lbgw.Service{UID: "a", LoadBalancerIP: want}, status)
		switch len(evs) {
		case 0:
			return ""
		case 1:
			if evs[0].Type != "Warning" || evs[0].Reason != lbgw.ReasonLoadBalancerIPIgnored {
				t.Fatalf("event %+v", evs[0])
			}
			return evs[0].Message
		}
		t.Fatalf("%d events for one loadBalancerIP: %+v", len(evs), evs)
		return ""
	}
	building, ready := lbgw.ServiceStatus{State: lbgw.StateBuilding}, lbgw.ServiceStatus{State: lbgw.StateReady, Address: "203.0.113.13"}

	// An address the cluster does not keep: the same words before the Service has its address and after.
	before, after := said("203.0.113.77", building), said("203.0.113.77", ready)
	if before == "" || before != after {
		t.Fatalf("a not-kept address: %q before the Service had its address, %q after: want one text", before, after)
	}
	if !strings.Contains(before, "spec.loadBalancerIP 203.0.113.77 is not an address this cluster keeps") || strings.Contains(before, "203.0.113.13") ||
		strings.Contains(before, "not after") {
		t.Fatalf("a not-kept address: %q", before)
	}
	// An address the cluster keeps: taken in silence by a Service without one, and named too late by one that has
	// another, which is the one case the late text is for.
	if msg := said("203.0.113.30", building); msg != "" {
		t.Fatalf("a kept address named in time: %q", msg)
	}
	if msg := said("203.0.113.30", ready); !strings.Contains(msg, "the Service has 203.0.113.13") || !strings.Contains(msg, "not after") {
		t.Fatalf("a kept address named by a Service that has another: %q", msg)
	}
	// The Service's own address, no address, and a Service that is refused: nothing to say.
	for name, msg := range map[string]string{
		"its own address": said("203.0.113.13", ready), "no address named": said("", ready),
		"a refused Service": said("203.0.113.77", lbgw.ServiceStatus{State: lbgw.StateRefused}),
	} {
		if msg != "" {
			t.Fatalf("%s: %q", name, msg)
		}
	}
}

// The order in which a balancer's room is handed out: what serves, as it serves; then what a Service that has an
// address asks instead, and one that was not seen to serve; then the Services without an address. A Service the
// state does not name has no turn. And a turn takes nothing from what has room: the Service that asks for more
// than is left keeps what it had.
func TestLBClusterTurns(t *testing.T) {
	svc := func(uid string, ports int) lbgw.Service {
		s := lbgw.Service{UID: uid}
		for i := range ports {
			s.Ports = append(s.Ports, lbgw.Port{Protocol: "TCP", Port: 8000 + i, NodePort: 30000 + i})
		}
		return s
	}
	svcs := []lbClusterSvc{{UID: "new"}, {UID: "changed", VIP: "203.0.113.1"}, {UID: "gone", VIP: "203.0.113.2"}, {UID: "same", VIP: "203.0.113.3"}, {UID: "unseen", VIP: "203.0.113.4"}}
	now := map[string]lbgw.Service{"changed": svc("changed", 1), "same": svc("same", 1)}
	want := map[string]lbgw.Service{"new": svc("new", 1), "changed": svc("changed", lbgw.MaxPorts), "same": svc("same", 1), "unseen": svc("unseen", 1)}
	var got []string
	for _, turn := range lbClusterTurns(svcs, now, want) {
		got = append(got, fmt.Sprintf("%s:%d", svcs[turn.at].UID, len(turn.svc.Ports)))
	}
	if order := []string{"changed:1", "same:1", "changed:20", "unseen:1", "new:1"}; !slices.Equal(got, order) {
		t.Errorf("turns %v, want %v", got, order)
	}
	var nodes []string
	for i := range lbgw.MaxNodes {
		nodes = append(nodes, "10.0.1."+strconv.Itoa(i+1))
	}
	room := &lbClusterRoom{nodes: nodes, svcs: svcs, has: map[string]lbgw.Service{}}
	if why := room.take(now["changed"]) + room.take(now["same"]); why != "" {
		t.Fatal(why)
	}
	spec, vips := room.spec(nil)
	if why := room.take(want["changed"]); why != lbClusterSizeMessage || len(room.has["changed"].Ports) != 1 {
		t.Errorf("twenty ports to 64 nodes: %q, the Service has %d ports", why, len(room.has["changed"].Ports))
	}
	if after, _ := room.spec(nil); !reflect.DeepEqual(after, spec) || !slices.Equal(vips, []string{"203.0.113.1", "203.0.113.3"}) {
		t.Errorf("a turn that got no room changed the spec: %+v, addresses %v", after, vips)
	}
}
