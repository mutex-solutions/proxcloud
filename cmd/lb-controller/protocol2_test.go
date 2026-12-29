package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
)

func udp(port, nodePort int) map[string]any {
	return map[string]any{"protocol": "UDP", "port": float64(port), "nodePort": float64(nodePort)}
}

func annotate(s map[string]any, kv ...string) {
	ann := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		ann[kv[i]] = kv[i+1]
	}
	s["metadata"].(map[string]any)["annotations"] = ann
}

func taint(n map[string]any, key string) map[string]any {
	n["spec"] = map[string]any{"taints": []any{map[string]any{"key": "node.kubernetes.io/unschedulable", "effect": "NoSchedule"}, map[string]any{"key": key, "effect": "NoSchedule"}}}
	return n
}

func ready2(g *gatewayFake) {
	g.answer = func(s lbgw.Service) lbgw.ServiceStatus {
		return lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateReady, Address: "203.0.113.5", IPMode: "VIP"}
	}
}

// Upstream's node rule (k8s.io/cloud-provider controllers/service/controller.go, stableNodeSetPredicates): the
// exclusion label takes a node out unless its value is a false boolean, the cluster autoscaler's taint takes it out,
// a node being deleted is out, and neither a cordon nor NotReady takes a member out.
func TestNodeRuleOfUpstream(t *testing.T) {
	label := func(v string) map[string]any { return map[string]any{excludeLabel: v} }
	deleting := node("w-deleting", "10.0.0.30", nil)
	deleting["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-23T10:00:00Z"
	cordoned := node("w-cordoned", "10.0.0.31", nil)
	cordoned["spec"] = map[string]any{"unschedulable": true, "taints": []any{map[string]any{"key": "node.kubernetes.io/unschedulable", "effect": "NoSchedule"}}}
	items := []map[string]any{
		node("w-plain", "10.0.0.11", nil),
		node("w-empty", "10.0.0.12", label("")),      // ParseBool fails: out
		node("w-true", "10.0.0.13", label("true")),   // out
		node("w-false", "10.0.0.14", label("false")), // in: the label says "do not exclude"
		node("w-zero", "10.0.0.15", label("0")),      // in
		node("w-one", "10.0.0.16", label("1")),       // out
		node("w-word", "10.0.0.17", label("yes")),    // not a boolean: out
		node("w-False", "10.0.0.18", label("False")), // in
		taint(node("w-scaledown", "10.0.0.19", nil), toBeDeletedTaint),
		taint(node("w-othertaint", "10.0.0.20", nil), "example.com/dedicated"),
		deleting,
		cordoned,
		ready(node("w-notready", "10.0.0.32", nil), "False"),
	}
	want := []string{"10.0.0.11", "10.0.0.14", "10.0.0.15", "10.0.0.18", "10.0.0.20", "10.0.0.31", "10.0.0.32"}
	// A controller that just started takes every node upstream's rule lets in, Ready or not.
	nodes, labels, members := readNodes(items, nil)
	if got := addressesOf(nodes); !slices.Equal(got, want) {
		t.Fatalf("members %v, want %v", got, want)
	}
	if labels["10.0.0.14"][excludeLabel] != "false" || len(labels) != len(want) {
		t.Fatalf("labels by address: %v", labels)
	}

	// The two rules together. A node that is new to a running controller waits for its first Ready (ours); once a
	// member it stays through NotReady (upstream's); the taint takes it out at once (upstream's), and when the taint
	// goes it starts over, waiting for Ready again (ours).
	fresh := ready(node("w-new", "10.0.0.40", nil), "False")
	step := func(n map[string]any) bool {
		var out []lbgw.Node
		out, _, members = readNodes([]map[string]any{items[0], n}, members)
		return slices.Contains(addressesOf(out), "10.0.0.40")
	}
	if step(fresh) {
		t.Fatal("a node new to the balancer is a member before it is Ready")
	}
	if !step(ready(fresh, "True")) || !step(ready(fresh, "Unknown")) {
		t.Fatal("a member that went NotReady left: its health check is to decide")
	}
	if step(taint(fresh, toBeDeletedTaint)) {
		t.Fatal("a node the autoscaler is about to delete stayed a member")
	}
	delete(fresh, "spec")
	if step(fresh) {
		t.Fatal("a node whose taint went is a member again before it is Ready: it starts over")
	}
	if !step(ready(fresh, "True")) {
		t.Fatal("a node whose taint went and that is Ready is not a member")
	}
}

func TestCordonPromptsMachineCheck(t *testing.T) {
	w1, w2 := node("w1", "192.0.2.10", nil), node("w2", "192.0.2.11", nil)
	f := &fakeTenant{services: map[string]map[string]any{}, nodes: []map[string]any{w1, w2}}
	web := lbSpec(Class, tcp(80, 30080))
	web["externalTrafficPolicy"], web["healthCheckNodePort"] = "Local", 31000
	f.add("shop", "web", "u-1", "", web)
	f.slices = []map[string]any{{
		"metadata":    map[string]any{"namespace": "shop", "labels": map[string]any{"kubernetes.io/service-name": "web"}},
		"ports":       []any{map[string]any{"name": "p80", "protocol": "TCP", "port": 8080}},
		"addressType": "IPv4", "endpoints": []any{
			map[string]any{"nodeName": "w1", "conditions": map[string]any{"ready": false}},
			map[string]any{"nodeName": "w1", "conditions": map[string]any{"ready": true, "terminating": true}},
			map[string]any{"nodeName": "w1", "conditions": map[string]any{"ready": true, "serving": false}},
			map[string]any{"nodeName": "w2", "conditions": map[string]any{"ready": true}},
		},
	}}
	g := &gatewayFake{}
	ready2(g)
	c := controller{api: f, put: g.put, log: quiet(), interval: time.Minute, resync: time.Minute}
	turn := func() []lbgw.Node {
		t.Helper()
		if err := c.turn(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(g.last.Nodes) != 2 {
			t.Fatalf("cordon alone lost a member: %v", g.last.Nodes)
		}
		return g.last.Nodes
	}
	// A whole old MachineSet can carry the taint before any worker is chosen.
	w1["spec"] = map[string]any{"taints": []any{map[string]any{"key": "node.cluster.x-k8s.io/outdated-revision", "effect": "PreferNoSchedule"}}}
	if n := turn(); n[0].Drain != nil || n[1].Drain != nil {
		t.Fatal("asked for a drain on a revision change alone")
	}
	w1["spec"] = map[string]any{"unschedulable": true} // no revision change for Replace or scale down
	n := turn()
	if a, b := n[0].Drain, n[1].Drain; a == nil || !a.Cordoned || len(a.Local) != 0 || b == nil || b.Cordoned || !b.Ready || !slices.Equal(b.Local, []string{"u-1"}) {
		t.Fatalf("cordon did not send the current candidates: %+v, %+v", a, b)
	}
	web["ports"] = append(list(web["ports"]), tcp(443, 30443))
	if h := turn()[1].Drain; len(h.Local) != 0 {
		t.Fatal("a Local endpoint for only one port cannot take both pools")
	}
	web["ports"] = list(web["ports"])[:1]
	f.slicesErr = errors.New("unavailable")
	if h := turn()[1].Drain; h == nil || !h.Ready || len(h.Local) != 0 {
		t.Fatalf("a failed list must only affect Local Services: %+v", h)
	}
	ready(w2, "Unknown")
	if h := turn()[1].Drain; h == nil || h.Ready || len(h.Local) != 0 {
		t.Fatalf("unconfirmed alternative: %+v", h)
	}
	delete(w1, "spec")
	if n := turn(); n[0].Drain != nil || n[1].Drain != nil {
		t.Fatal("uncordon left drain hints behind")
	}
}

// The portal decides how long a new worker waits (#1508). The controller always sends every node and every selected
// address, and tells for a while who else is Ready.
func TestReadyChangeSendsHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := func(n map[string]any, status string, d time.Duration) map[string]any {
			ready(n, status)["status"].(map[string]any)["conditions"].([]any)[0].(map[string]any)["lastTransitionTime"] = time.Now().Add(d).UTC().Format(time.RFC3339)
			return n
		}
		w1 := at(node("w1", "192.0.2.11", map[string]any{"pool": "a"}), "True", -time.Hour)
		w2 := node("w2", "192.0.2.12", map[string]any{"pool": "a"})
		f := &fakeTenant{services: map[string]map[string]any{}, nodes: []map[string]any{w1}}
		f.add("shop", "web", "u-1", "", lbSpec(Class, tcp(80, 30080)))
		annotate(f.svc("shop", "web"), "proxcloud.io/lb-node-selector", "pool=a")
		g := &gatewayFake{}
		ready2(g)
		c := controller{api: f, put: g.put, log: quiet(), interval: time.Minute, resync: time.Minute}
		turn := func(when string, hints bool, want ...string) {
			t.Helper()
			if err := c.turn(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := addresses(g.last); !slices.Equal(got, want) || !slices.Equal(*g.last.Services[0].Nodes, want) {
				t.Fatalf("%s: nodes %v, selected %v, want %v", when, got, *g.last.Services[0].Nodes, want)
			}
			for _, n := range g.last.Nodes {
				if (n.Drain != nil) != hints {
					t.Fatalf("%s: hints %+v of %s", when, n.Drain, n.Name)
				}
			}
		}
		turn("one worker", false, "192.0.2.11")
		f.nodes = append(f.nodes, at(w2, "True", 0))
		turn("a new worker", true, "192.0.2.11", "192.0.2.12")
		time.Sleep(time.Second)
		at(w2, "False", 0)
		turn("NotReady again", true, "192.0.2.11", "192.0.2.12")
		time.Sleep(joinHints)
		turn("later", false, "192.0.2.11", "192.0.2.12")
		at(w2, "True", time.Hour)
		turn("a clock an hour ahead", false, "192.0.2.11", "192.0.2.12")
		ready(w2, "True")
		turn("no time", false, "192.0.2.11", "192.0.2.12")
		f.nodes = f.nodes[1:]
		turn("the other one is gone", false, "192.0.2.12")
	})
}

// The previous portal speaks protocol 2 and decodes Nodes strictly. Keep the
// selector and final wishes on the retry, not just the list of addresses.
func TestDrainHintRollback(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		var calls atomic.Int32
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(lbgw.ProtocolHeader, "2")
			var old struct {
				Nodes    []struct{ Name, Address string }
				Services []lbgw.Service
				Gone     []lbgw.Gone
			}
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			err := dec.Decode(&old)
			if calls.Add(1) == 1 {
				if err == nil || !strings.Contains(err.Error(), `unknown field "drain"`) {
					t.Errorf("expected a drain hint on the first request: %v", err)
				}
				w.WriteHeader(status)
				return
			}
			if err != nil || len(old.Nodes) != 2 || len(old.Gone) != 1 || old.Gone[0].UID != "old" ||
				len(old.Services) != 1 || old.Services[0].Nodes == nil || !slices.Equal(*old.Services[0].Nodes, []string{old.Nodes[1].Address}) {
				t.Errorf("old portal got %+v (%v)", old, err)
			}
			_ = json.NewEncoder(w).Encode(lbgw.Answer{})
		}))
		g := &gateway{url: ts.URL, dir: gatewayDir(t, ts)}
		req := &lbgw.Request{Nodes: []lbgw.Node{
			{Name: "w1", Address: "192.0.2.10", Drain: &lbgw.DrainHint{Cordoned: true}},
			{Name: "w2", Address: "192.0.2.11", Drain: &lbgw.DrainHint{Ready: true}},
		}, Services: []lbgw.Service{{UID: "web", Ports: []lbgw.Port{{Port: 80, NodePort: 30080}}, Nodes: &[]string{"192.0.2.11"}}}, Gone: []lbgw.Gone{{UID: "old"}}}
		_, err := g.put(t.Context(), req)
		ts.Close()
		if err != nil || calls.Load() != 2 || req.Nodes[0].Drain == nil || req.Nodes[1].Drain == nil {
			t.Fatalf("%d: calls %d, request %+v, error %v", status, calls.Load(), req, err)
		}
	}
}

// What a protocol 2 controller sends of a Service: its annotations of the prefix proxcloud.io/lb- as they are and no
// other annotation, its affinity, and behind a node selector only the nodes it selects. An annotation of another
// prefix, the upstream controller's too, stays in the cluster and selects nothing.
func TestServiceWireOfProtocol2(t *testing.T) {
	ctx := context.Background()
	f := &fakeTenant{services: map[string]map[string]any{}}
	dns := lbSpec(Class, tcp(53, 30053), udp(53, 30053))
	dns["sessionAffinity"] = "ClientIP"
	dns["sessionAffinityConfig"] = map[string]any{"clientIP": map[string]any{"timeoutSeconds": float64(600)}}
	f.add("kube-system", "dns", "u-1", "2026-11-23T10:00:00Z", dns)
	annotate(f.svc("kube-system", "dns"), "proxcloud.io/lb-node-selector", "pool=edge, public",
		"proxcloud.io/lb-method", "SOURCE_IP", "proxcloud.io/lb-internal", "false", "proxcloud.io/lb-flavor-id", "f1",
		"loadbalancer.example.org/lb-method", "LEAST_CONNECTIONS", "service.beta.kubernetes.io/example-internal-load-balancer", "true",
		"kubectl.kubernetes.io/last-applied-configuration", "{}", "proxcloud.io/owner", "me", "proxcloud.io/lbx", "1")
	web := lbSpec(Class, tcp(80, 30080))
	web["sessionAffinity"] = "None"
	f.add("web", "foreign", "u-2", "2026-11-23T10:01:00Z", web)
	annotate(f.svc("web", "foreign"), "loadbalancer.example.org/node-selector", "pool=core")
	f.add("web", "nowhere", "u-3", "2026-11-23T10:02:00Z", lbSpec(Class, tcp(80, 30081)))
	annotate(f.svc("web", "nowhere"), "proxcloud.io/lb-node-selector", "pool=gone")
	f.add("web", "plain", "u-4", "2026-11-23T10:03:00Z", lbSpec(Class, tcp(80, 30082)))
	f.nodes = []map[string]any{
		node("w1", "10.0.0.11", map[string]any{"pool": "edge", "public": ""}),
		node("w2", "10.0.0.12", map[string]any{"pool": "edge"}),
		node("w3", "10.0.0.13", map[string]any{"pool": "core", "public": "yes"}),
		node("w4", "10.0.0.14", nil),
	}
	g := &gatewayFake{}
	ready2(g)
	c := &controller{api: f, put: g.put, log: quiet()}
	if err := c.turn(ctx); err != nil {
		t.Fatal(err)
	}
	s := g.last.Services
	if len(s) != 4 || len(g.last.Nodes) != 4 {
		t.Fatalf("sent %+v", g.last)
	}
	wantAnn := map[string]string{"proxcloud.io/lb-node-selector": "pool=edge, public", "proxcloud.io/lb-method": "SOURCE_IP",
		"proxcloud.io/lb-internal": "false", "proxcloud.io/lb-flavor-id": "f1"}
	if len(s[0].Annotations) != len(wantAnn) {
		t.Fatalf("annotations sent: %v", s[0].Annotations)
	}
	for k, v := range wantAnn {
		if s[0].Annotations[k] != v {
			t.Errorf("annotation %s = %q", k, s[0].Annotations[k])
		}
	}
	if s[0].SessionAffinity != "ClientIP" || s[0].SessionAffinityTimeout != 600 || len(s[0].Ports) != 2 || s[0].Ports[1].Protocol != "UDP" {
		t.Errorf("dns: %+v", s[0])
	}
	if s[0].Nodes == nil || !slices.Equal(*s[0].Nodes, []string{"10.0.0.11"}) {
		t.Errorf("selector pool=edge, public: %v", s[0].Nodes)
	}
	if s[1].Nodes != nil || s[1].Annotations != nil || s[1].SessionAffinity != "" {
		t.Errorf("a selector of another prefix was read or sent: %+v", s[1])
	}
	if s[2].Nodes == nil || len(*s[2].Nodes) != 0 {
		t.Errorf("a selector that matches no node is an empty list, not none: %v", s[2].Nodes)
	}
	if s[3].Nodes != nil || s[3].Annotations != nil {
		t.Errorf("a Service without annotations: %+v", s[3])
	}
	raw, _ := json.Marshal(s[2])
	if !strings.Contains(string(raw), `"nodes":[]`) {
		t.Errorf("on the wire: %s", raw)
	}
	if raw, _ = json.Marshal(s[3]); strings.Contains(string(raw), "nodes") || strings.Contains(string(raw), "annotations") || strings.Contains(string(raw), "sessionAffinity") {
		t.Errorf("a Service that asks for nothing new is the request of protocol 1: %s", raw)
	}
	// No node behind a Service: upstream's warning, once.
	if got := reasons(f.events); !slices.Contains(got, "nowhere:UnAvailableLoadBalancer") || slices.Contains(got, "plain:UnAvailableLoadBalancer") {
		t.Errorf("events %v", got)
	}
}

// The Events: upstream's for a changed node set, for no node, for a sync that failed and around the delete; the
// portal's for the annotations, each once while it stands; and the ipMode the portal answers.
func TestEventsOfProtocol2(t *testing.T) {
	ctx := context.Background()
	f := &fakeTenant{services: map[string]map[string]any{}}
	f.add("web", "shop", "u-1", "2026-11-23T10:00:00Z", lbSpec(Class, tcp(80, 30080)))
	annotate(f.svc("web", "shop"), "proxcloud.io/lb-proxy-protocol", "v1", "proxcloud.io/lb-flavor-id", "f1")
	f.nodes = []map[string]any{node("w1", "10.0.0.11", nil)}
	notSupported := lbgw.Event{Type: "Warning", Reason: lbgw.ReasonAnnotationNotSupported, Message: "The load balancer does not obey these annotations: proxcloud.io/lb-flavor-id"}
	events := []lbgw.Event{notSupported}
	g := &gatewayFake{answer: func(s lbgw.Service) lbgw.ServiceStatus {
		return lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateReady, Address: "203.0.113.5", IPMode: "Proxy", Events: events}
	}}
	c := &controller{api: f, put: g.put, log: quiet()}
	turn := func() []string {
		t.Helper()
		n := len(f.events)
		if err := c.turn(ctx); err != nil {
			t.Fatal(err)
		}
		return reasons(f.events[n:])
	}
	if got, want := turn(), []string{"shop:EnsuredLoadBalancer", "shop:AnnotationNotSupported"}; !slices.Equal(got, want) {
		t.Fatalf("first turn: %v, want %v", got, want)
	}
	if ev := f.events[1]; ev["type"] != "Warning" || ev["message"] != notSupported.Message {
		t.Fatalf("the portal's Event: %v", ev)
	}
	// The version is not the controller's to read: the portal said Proxy.
	if ing := ingress(f.svc("web", "shop")); len(ing) != 1 || ing[0].(map[string]any)["ipMode"] != "Proxy" {
		t.Fatalf("ingress %v", ing)
	}
	if got := turn(); len(got) != 0 {
		t.Fatalf("a standing state said again: %v", got)
	}
	// A node joins: said once. The same set again: nothing.
	f.nodes = append(f.nodes, node("w2", "10.0.0.12", nil))
	if got, want := turn(), []string{"shop:UpdatedLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("a node joined: %v", got)
	}
	if ev := f.events[len(f.events)-1]; ev["type"] != "Normal" || ev["message"] != "Updated load balancer with new hosts" {
		t.Fatalf("%v", ev)
	}
	if got := turn(); len(got) != 0 {
		t.Fatalf("an unchanged node set: %v", got)
	}
	// Every node gone: upstream's warning, once; back: a change, said again; and a second change is said again too.
	saved := f.nodes
	f.nodes = nil
	if got, want := turn(), []string{"shop:UnAvailableLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("no node: %v", got)
	}
	if ev := f.events[len(f.events)-1]; ev["type"] != "Warning" || ev["message"] != "There are no available nodes for LoadBalancer" {
		t.Fatalf("%v", ev)
	}
	if got := turn(); len(got) != 0 {
		t.Fatalf("still no node: %v", got)
	}
	f.nodes = saved
	if got, want := turn(), []string{"shop:UpdatedLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("nodes back: %v", got)
	}
	f.nodes = saved[:1]
	if got, want := turn(), []string{"shop:UpdatedLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("a node left: %v", got)
	}
	// The annotation goes and comes back: its Event comes again.
	events = nil
	if got := turn(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	events = []lbgw.Event{notSupported}
	if got, want := turn(), []string{"shop:AnnotationNotSupported"}; !slices.Equal(got, want) {
		t.Fatalf("the Event of an annotation that came back: %v", got)
	}
	// The portal cannot be reached: upstream's word, once, with nothing of the error's text in it.
	g.refusal = errors.New(`Put "https://portal.internal:8444/lb/v1/state": dial tcp 10.1.2.3:8444: i/o timeout`)
	n := len(f.events)
	if err := c.turn(ctx); err == nil {
		t.Fatal("an unreachable gateway is an error")
	}
	_ = c.turn(ctx)
	if got := reasons(f.events[n:]); !slices.Equal(got, []string{"shop:SyncLoadBalancerFailed"}) {
		t.Fatalf("unreachable: %v", got)
	}
	if ev := f.events[n]; ev["type"] != "Warning" || strings.Contains(ev["message"].(string), "10.1.2.3") {
		t.Fatalf("%v", ev)
	}
	g.refusal = nil
	if got, want := turn(), []string{"shop:EnsuredLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("reachable again: %v", got)
	}
	// Deleted: the two Events around the finalizer.
	f.svc("web", "shop")["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-23T11:00:00Z"
	if got, want := turn(), []string{"shop:DeletingLoadBalancer", "shop:DeletedLoadBalancer"}; !slices.Equal(got, want) {
		t.Fatalf("delete: %v", got)
	}
	if f.svc("web", "shop") != nil || len(c.hosts) != 0 {
		t.Fatalf("the Service is still there, or remembered: %v", c.hosts)
	}
}

// gatewayDir is the gateway Secret a controller mounts, for the test's portal.
func gatewayDir(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("lb@proxcloud!pc-c-1=s3cr3t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A portal older than the controller (a portal rolled back to v0.11.0) decodes the request strictly and refuses a
// field it does not know, naming its protocol. The controller then sends it the request protocol 1 had, in the same
// turn and for that request only: the first request a portal that came back gets is the whole one again.
func TestGatewayPutStepsDownForOneRequestOnly(t *testing.T) {
	// v0.11.0's request, as its gateway decodes it (internal/cloud/lbgw/gateway.go at v0.11.0: DisallowUnknownFields).
	type oldService struct {
		UID, Namespace, Name  string
		Ports                 []lbgw.Port
		ExternalTrafficPolicy string
		HealthCheckNodePort   int
		SourceRanges          []string
		ProxyProtocol         bool
		IPFamilies            []string
	}
	var (
		old      = true        // the portal is v0.11.0
		refuse   bool          // the portal of this release refuses the request
		requests int           // since the test last looked
		got      []oldService  // what the old portal took
		whole    *lbgw.Request // what the portal of this release got
	)
	refusal := func(w http.ResponseWriter, msg string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"reason": lbgw.ReasonInvalid, "message": msg})
	}
	ready := func(w http.ResponseWriter, uid string) {
		_ = json.NewEncoder(w).Encode(lbgw.Answer{Services: []lbgw.ServiceStatus{{UID: uid, State: lbgw.StateReady, Address: "203.0.113.5"}}})
	}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if !old {
			w.Header().Set(lbgw.ProtocolHeader, "2")
			whole = &lbgw.Request{}
			if err := json.NewDecoder(r.Body).Decode(whole); err != nil || refuse {
				refusal(w, "lb gateway: a Service needs its uid, and Kubernetes names")
				return
			}
			ready(w, whole.Services[0].UID)
			return
		}
		w.Header().Set(lbgw.ProtocolHeader, "1")
		var req struct {
			Services []oldService
			Nodes    []lbgw.Node
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			refusal(w, "lb gateway: the body is not a state: "+err.Error())
			return
		}
		if len(req.Nodes) > lbgw.MaxNodes {
			refusal(w, "lb gateway: at most 64 nodes")
			return
		}
		got = req.Services
		ready(w, req.Services[0].UID)
	}))
	defer ts.Close()
	g := &gateway{url: ts.URL, dir: gatewayDir(t, ts)}
	req := &lbgw.Request{Services: []lbgw.Service{{UID: "u-1", Ports: []lbgw.Port{{Protocol: "TCP", Port: 80, NodePort: 30080}}, ProxyProtocol: true,
		Annotations: map[string]string{"proxcloud.io/lb-proxy-protocol": "true"}, SessionAffinity: "ClientIP", SessionAffinityTimeout: 600, Nodes: &[]string{"10.0.0.11"}}}}
	put := func() (*lbgw.Answer, error) {
		requests = 0
		return g.put(context.Background(), req)
	}

	// The old portal: served in the turn that finds it, with a second request.
	ans, err := put()
	if err != nil || len(ans.Services) != 1 || ans.Services[0].Address != "203.0.113.5" || requests != 2 {
		t.Fatalf("the old portal: %+v %v after %d requests", ans, err, requests)
	}
	if len(got) != 1 || !got[0].ProxyProtocol || got[0].Ports[0].NodePort != 30080 {
		t.Fatalf("the old portal got %+v", got)
	}
	if req.Services[0].Annotations == nil || req.Services[0].Nodes == nil {
		t.Fatal("the caller's request was changed")
	}
	// A Service that asks for an internal balancer is not sent to that portal at all: it reads no annotation and would
	// give the Service a public address.
	req.Services = append(req.Services, lbgw.Service{UID: "u-2", Ports: []lbgw.Port{{Protocol: "TCP", Port: 80, NodePort: 30081}},
		Annotations: map[string]string{lbgw.InternalAnnotation: "true"}})
	if _, err := put(); err != nil || len(got) != 1 || got[0].UID != "u-1" {
		t.Fatalf("an internal Service reached a portal of protocol 1: %+v %v", got, err)
	}
	if len(req.Services) != 2 {
		t.Fatal("the caller's request was changed")
	}
	// The same rule as the portal's: only a Service without the annotation, or with a false one, is sent. A value
	// that is no boolean may have meant true.
	for value, sent := range map[string]bool{"yes": false, "": false, strings.Repeat("x", 300): false, "false": true, " False ": true} {
		one := protocol1(&lbgw.Request{Services: []lbgw.Service{{UID: "u", Annotations: map[string]string{lbgw.InternalAnnotation: value}}}})
		if (len(one.Services) == 1) != sent {
			t.Errorf("internal %q and a portal of protocol 1: sent %v, want %v", value, len(one.Services) == 1, sent)
		}
	}
	// The old portal refuses the short request too: its refusal is the answer.
	for i := range lbgw.MaxNodes + 1 {
		req.Nodes = append(req.Nodes, lbgw.Node{Address: "10.0.1." + strconv.Itoa(i)})
	}
	var rf *lbgw.Refusal
	if _, err := put(); !errors.As(err, &rf) || rf.Status != http.StatusBadRequest || rf.Message != "lb gateway: at most 64 nodes" || requests != 2 {
		t.Fatalf("refused twice: %v after %d requests", err, requests)
	}
	req.Nodes = nil
	// A request with nothing of protocol 2 that the old portal refuses is not sent a second time.
	plain := &lbgw.Request{Services: []lbgw.Service{}, Nodes: make([]lbgw.Node, lbgw.MaxNodes+1)}
	requests = 0
	if _, err := g.put(context.Background(), plain); !errors.As(err, &rf) || requests != 1 {
		t.Fatalf("the same request went out again: %v after %d requests", err, requests)
	}

	// The portal is back on this release: its first request is the whole one, the internal Service too (this
	// portal refuses it itself).
	old = false
	if _, err := put(); err != nil || requests != 1 {
		t.Fatalf("the portal that came back: %v after %d requests", err, requests)
	}
	if first := whole.Services[0]; len(whole.Services) != 2 || first.Annotations["proxcloud.io/lb-proxy-protocol"] != "true" ||
		first.SessionAffinity != "ClientIP" || first.SessionAffinityTimeout != 600 || first.Nodes == nil || !slices.Equal(*first.Nodes, []string{"10.0.0.11"}) {
		t.Fatalf("the portal that came back was sent the request of protocol 1: %+v", whole.Services)
	}
	// What a portal of this release refuses is not tried again in the shorter form.
	refuse = true
	if _, err := put(); !errors.As(err, &rf) || rf.Status != http.StatusBadRequest || requests != 1 {
		t.Fatalf("a refusal of this release's portal: %v after %d requests", err, requests)
	}
}

// oneCluster is the gateway's credential side for the test's cluster, readyPortal its project side: every Service
// the gateway lets through is served at one address.
// named, when set, receives the protocol the controller named at its last call, as the gateway's store keeps it.
type oneCluster struct{ named *int }

func (oneCluster) Credential(_ context.Context, id string) (*lbgw.Credential, error) {
	sum, now := sha256.Sum256([]byte("s3cr3t")), time.Now()
	return &lbgw.Credential{ID: id, ProjectID: "p1", SecretSHA256: hex.EncodeToString(sum[:]), LastSeenAt: &now}, nil
}

func (c oneCluster) Seen(_ context.Context, _ string, _ time.Time, protocol int) error {
	if c.named != nil {
		*c.named = protocol
	}
	return nil
}

type readyPortal struct {
	calls int
	got   []lbgw.Service
}

func (p *readyPortal) LBClusterState(_ context.Context, _ *lbgw.Credential, services []lbgw.Service, _ []lbgw.Node, _ []lbgw.CertificateData, gone []lbgw.Gone) (*lbgw.Answer, error) {
	p.calls, p.got = p.calls+1, services
	ans := &lbgw.Answer{}
	for _, s := range services {
		ans.Services = append(ans.Services, lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateReady, Address: "203.0.113.5"})
	}
	return ans, nil
}

// The controller of this image names the portal's own protocol at the gateway, which is what the consoles read to
// tell a controller of an earlier release, and it is one that gets UDP ports served. The portal names this image for
// every cluster it makes, enables or bumps (PROXCLOUD_LB_CONTROLLER_IMAGE: deploy/tests/test_compose_production.py and
// the API's Deployment), so a cluster on the provider's chart is never left with an older one.
func TestControllerNamesThePortalsProtocol(t *testing.T) {
	f := &fakeTenant{services: map[string]map[string]any{}}
	f.add("dns", "infra", "u-1", "2026-11-23T10:00:00Z", lbSpec(Class, udp(53, 30053)))
	f.nodes = []map[string]any{node("w1", "10.0.0.11", nil)}
	named, portal := 0, &readyPortal{}
	ts := httptest.NewTLSServer(&lbgw.Handler{Reg: oneCluster{named: &named}, Portal: portal, Log: quiet()})
	defer ts.Close()
	g := &gateway{url: ts.URL, dir: gatewayDir(t, ts)}
	c := &controller{api: f, put: g.put, log: quiet()}
	if err := c.turn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if named != lbgw.Protocol || named < lbgw.ProtocolUDP {
		t.Fatalf("the controller named protocol %d, the portal speaks %d and serves UDP from %d", named, lbgw.Protocol, lbgw.ProtocolUDP)
	}
	// And the gateway, told so, lets the UDP Service through to the portal.
	if len(portal.got) != 1 || len(portal.got[0].Ports) != 1 || portal.got[0].Ports[0].Protocol != "UDP" || !hasIngress(ingress(f.svc("dns", "infra")), "203.0.113.5") {
		t.Fatalf("the UDP Service: the portal got %+v", portal.got)
	}
}

// The controller against the gateway itself (lbgw.Handler over TLS). A Service that v0.11.0 served with annotations
// this release cannot read keeps its address: a value that is too long, forty names the table does not know, a node
// selector that is too long (obeyed by neither side), and next to them an annotation that is not the load
// balancer's, which is not sent. The Events come once. A state over the body's limit changes nothing and says so;
// the internal annotation is the one that gives the address back.
func TestAnnotationsThatCannotBeReadKeepTheAddress(t *testing.T) {
	ctx := context.Background()
	f := &fakeTenant{services: map[string]map[string]any{}}
	f.add("web", "shop", "u-1", "2026-11-23T10:00:00Z", lbSpec(Class, tcp(80, 30080)))
	f.nodes = []map[string]any{node("w1", "10.0.0.11", map[string]any{"pool": "edge"}), node("w2", "10.0.0.12", map[string]any{"pool": "core"})}
	portal := &readyPortal{}
	ts := httptest.NewTLSServer(&lbgw.Handler{Reg: oneCluster{}, Portal: portal, Log: quiet()})
	defer ts.Close()
	g := &gateway{url: ts.URL, dir: gatewayDir(t, ts)}
	c := &controller{api: f, put: g.put, log: quiet()}
	turn := func() ([]string, error) {
		f.events = nil
		err := c.turn(ctx)
		return reasons(f.events), err
	}
	served := func() bool { return hasIngress(ingress(f.svc("web", "shop")), "203.0.113.5") }
	if got, err := turn(); err != nil || !slices.Equal(got, []string{"shop:EnsuredLoadBalancer"}) || !served() {
		t.Fatalf("a plain Service: %v %v", got, err)
	}

	// Annotations of other prefixes, a request for an internal balancer in another controller's words among them:
	// none leaves the cluster, none is spoken of, and the Service keeps its public address. The guide says so.
	annotate(f.svc("web", "shop"), "loadbalancer.example.org/proxy-protocol", "true", "loadbalancer.example.org/flavor-id", "f1",
		"service.beta.kubernetes.io/example-internal-load-balancer", "true", "example.com/blob", strings.Repeat("x", 200<<10))
	if got, err := turn(); err != nil || len(got) != 0 || !served() || len(portal.got) != 1 || portal.got[0].Annotations != nil {
		t.Fatalf("annotations of other prefixes: events %v %v, served %v, the portal got %+v", got, err, served(), portal.got)
	}

	leftover := []string{
		lbgw.OwnPrefix + lbgw.KnobMethod, strings.Repeat("x", 100<<10),
		lbgw.OwnPrefix + lbgw.KnobNodeSelector, strings.Repeat("pool=edge,", 30),
		lbgw.OwnPrefix + lbgw.KnobConnectionLimit, "500",
		"example.com/blob", strings.Repeat("x", 200<<10),
	}
	for i := range 40 {
		leftover = append(leftover, lbgw.OwnPrefix+"x"+strconv.Itoa(i), "1")
	}
	annotate(f.svc("web", "shop"), leftover...)
	if got, err := turn(); err != nil || !slices.Equal(got, []string{"shop:InvalidAnnotation", "shop:AnnotationNotSupported"}) || !served() {
		t.Fatalf("annotations that cannot be read: %v %v, served %v", got, err, served())
	}
	sent := portal.got[0]
	if len(sent.Annotations) != 43 || len(sent.Annotations[lbgw.OwnPrefix+lbgw.KnobMethod]) != lbgw.MaxAnnotationValue+1 || sent.Nodes != nil {
		t.Errorf("sent %d annotations, the long one with %d characters, nodes %v", len(sent.Annotations), len(sent.Annotations[lbgw.OwnPrefix+lbgw.KnobMethod]), sent.Nodes)
	}
	// As the portal reads what it stored (lbClusterServiceSpec): the annotation that can be read is obeyed.
	if o, reason, _ := lbgw.ServiceOptions(&sent); reason != "" || o.ConnectionLimit != 500 || o.Method != "" {
		t.Errorf("the portal reads %+v %s", o, reason)
	}
	if got, err := turn(); err != nil || len(got) != 0 || !served() {
		t.Fatalf("a turn later: %v %v", got, err)
	}

	// Over the body's limit: the gateway takes nothing, the portal is not called, the address stays.
	calls, big := portal.calls, slices.Clone(leftover)
	for i := range 300 {
		big = append(big, lbgw.OwnPrefix+"y"+strconv.Itoa(i), strings.Repeat("y", lbgw.MaxAnnotationValue))
	}
	annotate(f.svc("web", "shop"), big...)
	if got, err := turn(); err == nil || !slices.Equal(got, []string{"shop:TooLarge"}) || !served() || portal.calls != calls {
		t.Fatalf("over the body limit: %v %v, served %v, portal calls %d", got, err, served(), portal.calls-calls)
	}
	if msg := f.events[0]["message"].(string); !strings.Contains(msg, "the balancer stays as it is") {
		t.Errorf("the Event does not say what happens: %s", msg)
	}

	// The internal annotation, even among the others: no public address.
	annotate(f.svc("web", "shop"), append(slices.Clone(leftover), lbgw.InternalAnnotation, "true")...)
	if got, err := turn(); err != nil || !slices.Equal(got, []string{"shop:InternalNotSupported"}) || served() {
		t.Fatalf("internal: %v %v, served %v", got, err, served())
	}
	// A value that is no boolean is refused too, and the Event names it: the Service had a public address with it.
	annotate(f.svc("web", "shop"), lbgw.InternalAnnotation, "false")
	if got, err := turn(); err != nil || !slices.Equal(got, []string{"shop:EnsuredLoadBalancer"}) || !served() {
		t.Fatalf("internal false: %v %v, served %v", got, err, served())
	}
	annotate(f.svc("web", "shop"), lbgw.InternalAnnotation, "yes")
	if got, err := turn(); err != nil || !slices.Equal(got, []string{"shop:InvalidAnnotation"}) || served() {
		t.Fatalf("internal yes: %v %v, served %v", got, err, served())
	}
	if msg := f.events[0]["message"].(string); !strings.Contains(msg, `proxcloud.io/lb-internal: "yes" is not true or false`) {
		t.Errorf("the Event does not name the value: %s", msg)
	}
	// The cut does not take the "true" off an internal annotation that came with spaces around it: the portal's
	// reader drops them, so what is sent must still say true.
	annotate(f.svc("web", "shop"), lbgw.InternalAnnotation, strings.Repeat(" ", 2*lbgw.MaxAnnotationValue)+"true\n")
	if s := readService(f.svc("web", "shop"), false); !lbgw.Internal(s.wire.Annotations) {
		t.Errorf("an internal Service is sent as %q, which is not true: it would get a public address", s.wire.Annotations[lbgw.InternalAnnotation])
	}
}

// A node selector's terms: spaces around a term as OCCM drops them (StringToMap, its test " k1=v1, k2 "), and around
// "=" too, where OCCM's reading matches no node.
func TestParseSelector(t *testing.T) {
	for in, want := range map[string]map[string]string{
		"pool=edge,public":       {"pool": "edge", "public": ""},
		" pool=edge, public ":    {"pool": "edge", "public": ""},
		" pool = edge , public ": {"pool": "edge", "public": ""},
		"pool= edge":             {"pool": "edge"},
		"pool =edge":             {"pool": "edge"},
		"a=b=c":                  {"a": "b=c"},
		"public=":                {"public": ""},
		"":                       {},
		" , ":                    {},
		"pool=edge,":             {"pool": "edge"},
		"a=b,,c":                 {"a": "b", "c": ""},
		// A term with "=" and no key stays, under a key no node label has.
		" = edge":      {"": "edge"},
		"=edge":        {"": "edge"},
		"=":            {"": ""},
		"pool=edge,=x": {"pool": "edge", "": "x"},
	} {
		if got := parseSelector(in); !maps.Equal(got, want) {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}

// Which nodes a selector annotation leaves behind a Service. A term with an empty key selects no node, alone or next
// to a term that matches, where it was dropped and a selector made only of such terms selected every node. The
// controls read as before: a term with a key, spaces around "=", a trailing comma, an empty value, no selector.
func TestSelectorSelects(t *testing.T) {
	nodes := map[string]map[string]any{
		"edge":      {"pool": "edge"},
		"edge-zone": {"pool": "edge", "zone": "a"},
		"core":      {"pool": "core", "zone": ""},
		"bare":      nil,
	}
	all := []string{"bare", "core", "edge", "edge-zone"}
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"=edge", nil},
		{" = edge", nil},
		{"=", nil},
		{"pool=edge,=x", nil},
		{"=x,pool=edge", nil},
		{"pool=edge", []string{"edge", "edge-zone"}},
		{"pool = edge, zone", []string{"edge-zone"}},
		{"pool=edge,", []string{"edge", "edge-zone"}},
		{"zone=", []string{"core", "edge-zone"}},
		{"zone", []string{"core", "edge-zone"}},
		{"pool=gone", nil},
		// No selector: the turn does not narrow the nodes (len(sel) == 0).
		{"", all},
		{" , ", all},
	} {
		sel := parseSelector(tc.in)
		var got []string
		for _, name := range all {
			if len(sel) == 0 || selects(sel, nodes[name]) {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q selects %v, want %v", tc.in, got, tc.want)
		}
	}
}

// A Service whose selector is one term with an empty key is sent with no node, not with every node, and says
// UnAvailableLoadBalancer; the Service next to it without a selector keeps every node.
func TestEmptySelectorKeyOfProtocol2(t *testing.T) {
	f := &fakeTenant{services: map[string]map[string]any{}}
	f.add("web", "typo", "u-1", "2026-11-23T10:00:00Z", lbSpec(Class, tcp(80, 30080)))
	annotate(f.svc("web", "typo"), "proxcloud.io/lb-node-selector", "=edge")
	f.add("web", "plain", "u-2", "2026-11-23T10:01:00Z", lbSpec(Class, tcp(80, 30081)))
	f.nodes = []map[string]any{node("w1", "10.0.0.11", map[string]any{"pool": "edge"}), node("w2", "10.0.0.12", nil)}
	g := &gatewayFake{}
	ready2(g)
	c := &controller{api: f, put: g.put, log: quiet()}
	if err := c.turn(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := g.last.Services
	if len(s) != 2 || len(g.last.Nodes) != 2 {
		t.Fatalf("sent %+v", g.last)
	}
	if s[0].Nodes == nil || len(*s[0].Nodes) != 0 {
		t.Errorf("a selector with an empty key: nodes %v, want an empty list", s[0].Nodes)
	}
	if s[1].Nodes != nil {
		t.Errorf("a Service without a selector: nodes %v", *s[1].Nodes)
	}
	if got := reasons(f.events); !slices.Contains(got, "typo:UnAvailableLoadBalancer") || slices.Contains(got, "plain:UnAvailableLoadBalancer") {
		t.Errorf("events %v", got)
	}
}

// spec.loadBalancerIP is sent to a portal of protocol 2, which decides: the controller says nothing of its own about
// it, and says what the portal says, once. A portal of protocol 1 is not sent the field (it would refuse the whole
// request), and the controller then says what it always said (TestTurn). A text too long for an address is not sent
// as it is.
func TestLoadBalancerIPOfProtocol2(t *testing.T) {
	ctx := context.Background()
	f := &fakeTenant{services: map[string]map[string]any{}}
	kept := lbSpec(Class, tcp(80, 30080))
	kept["loadBalancerIP"] = "203.0.113.5"
	f.add("web", "kept", "u-1", "2026-11-23T10:00:00Z", kept)
	other := lbSpec(Class, tcp(80, 30081))
	other["loadBalancerIP"] = "203.0.113.99"
	f.add("web", "other", "u-2", "2026-11-23T10:01:00Z", other)
	long := lbSpec(Class, tcp(80, 30082))
	long["loadBalancerIP"] = strings.Repeat("9", 4000)
	f.add("web", "long", "u-3", "2026-11-23T10:02:00Z", long)
	f.nodes = []map[string]any{node("w1", "10.0.0.11", nil)}
	ignored := lbgw.Event{Type: "Warning", Reason: lbgw.ReasonLoadBalancerIPIgnored, Message: "spec.loadBalancerIP 203.0.113.99 is not an address this cluster keeps"}
	g := &gatewayFake{answer: func(s lbgw.Service) lbgw.ServiceStatus {
		st := lbgw.ServiceStatus{UID: s.UID, State: lbgw.StateReady, Address: "203.0.113.5", IPMode: "VIP"}
		if s.UID != "u-1" {
			st.Address, st.Events = "203.0.113.6", []lbgw.Event{ignored}
		}
		return st
	}}
	c := &controller{api: f, put: g.put, log: quiet()}
	for range 2 {
		if err := c.turn(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := []string{g.last.Services[0].LoadBalancerIP, g.last.Services[1].LoadBalancerIP, g.last.Services[2].LoadBalancerIP}; !slices.Equal(got, []string{"203.0.113.5", "203.0.113.99", "invalid"}) {
		t.Fatalf("sent %q", got)
	}
	want := []string{"kept:EnsuredLoadBalancer", "other:EnsuredLoadBalancer", "other:LoadBalancerIPIgnored", "long:EnsuredLoadBalancer", "long:LoadBalancerIPIgnored"}
	if got := reasons(f.events); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if msg := f.events[2]["message"]; msg != ignored.Message {
		t.Fatalf("the Service is told %q, want the portal's words", msg)
	}
	// What a portal of protocol 1 is sent holds nothing of it.
	raw, err := json.Marshal(protocol1(g.last))
	if err != nil || strings.Contains(string(raw), "loadBalancerIP") || len(protocol1(g.last).Services) != 3 {
		t.Fatalf("protocol 1 request: %s, %v", raw, err)
	}
}

// A portal of protocol 1 reads no annotation. A Service whose internal annotation is no boolean is kept out of its
// request like one that says true, loses the address it had there, and is told the value.
func TestInternalThatIsNoBooleanAndAPortalOfProtocol1(t *testing.T) {
	ctx := context.Background()
	f := &fakeTenant{services: map[string]map[string]any{}}
	f.add("web", "shop", "u-1", "2026-11-23T10:00:00Z", lbSpec(Class, tcp(80, 30080)))
	annotate(f.svc("web", "shop"), lbgw.InternalAnnotation, "yes")
	f.svc("web", "shop")["status"] = map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": "203.0.113.5", "ipMode": "VIP"}}}}
	f.svc("web", "shop")["metadata"].(map[string]any)["finalizers"] = []any{Finalizer}
	g := &gatewayFake{}
	c := &controller{api: f, log: quiet(), put: func(_ context.Context, req *lbgw.Request) (*lbgw.Answer, error) {
		return g.put(ctx, protocol1(req))
	}}
	if err := c.turn(ctx); err != nil {
		t.Fatal(err)
	}
	if len(g.last.Services) != 0 || len(ingress(f.svc("web", "shop"))) != 0 || !slices.Equal(reasons(f.events), []string{"shop:" + lbgw.ReasonInvalidAnnotation}) ||
		!strings.Contains(f.events[0]["message"].(string), `"yes" is not true or false`) {
		t.Fatalf("sent %+v, ingress %v, events %v", g.last.Services, ingress(f.svc("web", "shop")), f.events)
	}
}
