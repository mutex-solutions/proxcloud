package platformlife

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

const (
	hostMachine = "6571a0b1c2d3e4f5a6b7c8d9"
	hostTarget  = "203.0.113.80:443"
)

// newHostEnv is a new node pve1 in a cluster with pve2 (off) and pve3, on a site with EVPN.
func newHostEnv(t *testing.T) (*probeEnv, *HostProbe) {
	e := newProbeEnv(t)
	e.members = []map[string]any{{"type": "cluster", "quorate": 1}, {"type": "node", "name": "pve1", "ip": "192.0.2.11", "online": 1},
		{"type": "node", "name": "pve2", "ip": "192.0.2.12", "online": 0}, {"type": "node", "name": "pve3", "ip": "192.0.2.13", "online": 1}}
	e.guest = map[string]string{hostTarget: "open", "192.0.2.11:8006": "none", "192.0.2.13:8006": "none"}
	es := &externalservice.ExternalService{Config: map[string]any{
		"network": map[string]any{"isolation": pve.IsolationEVPN, "defaultZone": "pcm0", "cidrPool": "10.100.0.0/16",
			"zones": map[string]any{"pcm0": map[string]any{"kind": "evpn", "controller": "ctl", "dhcp": false}}},
		"storageProfiles": map[string]any{"std": map[string]any{"storages": map[string]any{"*": "tank"}}},
		// The catalog of this provider names a template of another node for the slug that the new node has too.
		"templates": map[string]any{"ubuntu-2604": map[string]any{"vmid": float64(9100), "node": "pve3"}},
	}}
	return e, &HostProbe{Machine: hostMachine, Node: "pve1", Address: "192.0.2.11", Target: hostTarget, Provider: es, Portal: e.x.Portal, Save: e.x.Save}
}

// pin has the provider name VM 9100 on node as its Ubuntu template.
func (h *HostProbe) pin(node string) {
	h.Provider.Config["templates"] = map[string]any{"ubuntu-2604": map[string]any{"vmid": float64(9100), "node": node}}
}

func TestHostProbePassesOverAnOldPin(t *testing.T) {
	e, h := newHostEnv(t)
	h.pin("pve1")
	RunHostProbe(context.Background(), *h)
	if e.saved.State != ProbePassed || e.saved.Template != 9200 {
		t.Fatalf("probe %+v", e.saved)
	}
}

// A zone has no mark of its owner: the test removes the one it made, and uses none that was there before.
func TestHostProbeZoneIsItsOwn(t *testing.T) {
	zone := pve.ZoneIDFor(probeProject("host-6571a0b1c2d3"))
	e, h := newHostEnv(t)
	e.pve.zones = []pve.SDNZone{{Zone: zone, Type: "evpn"}}
	RunHostProbe(context.Background(), *h)
	if p := e.saved; p.State != ProbeError || !strings.Contains(p.Message, zone+", which the test would make and remove, is there already") ||
		!strings.Contains(p.Message, "If you confirm it was left by the test and contains no vnet") || len(e.pve.zones) != 1 || e.pve.writeCount("") != 0 {
		t.Errorf("there before: %+v, zones %+v, writes %v", p, e.pve.zones, e.pve.writes)
	}

	e, h = newHostEnv(t)
	e.pve.zones = []pve.SDNZone{{Zone: zone, Type: "evpn"}}
	e.pve.vnets = []pve.SDNVnet{{Vnet: "left0", Zone: zone, Alias: pve.OwnershipAlias(probeProject("host-6571a0b1c2d3"), probeNetName)}}
	RunHostProbe(context.Background(), *h)
	if p := e.saved; p.State != ProbePassed || len(p.Left) != 0 || len(e.pve.zones) != 0 || len(e.pve.vnets) != 0 {
		t.Errorf("left by a test that died: %+v, zones %+v, vnets %+v", p, e.pve.zones, e.pve.vnets)
	}

	e, h = newHostEnv(t)
	e.pve.failOnce["POST /cluster/sdn/vnets"] = `{}`
	e.pve.deny = map[string]int{"DELETE /cluster/sdn/zones/" + zone: 500}
	RunHostProbe(context.Background(), *h)
	if p := e.saved; p.State != ProbeError || len(p.Left) != 1 || !strings.Contains(p.Left[0], "The test's SDN zone "+zone) || len(e.pve.zones) != 1 {
		t.Errorf("not removed: %+v, zones %+v", p, e.pve.zones)
	}
}

func TestHostProbePasses(t *testing.T) {
	e, h := newHostEnv(t)
	var alias string
	e.pve.onWrite = func(string) { alias = e.vnetAlias }
	RunHostProbe(context.Background(), *h)
	p := e.saved
	if p == nil || p.State != ProbePassed || p.ID != "host-6571a0b1c2d3" || p.Template != 9200 || p.FinishedAt == nil || len(p.Left) != 0 || e.cloneStore != "tank" {
		t.Fatalf("probe %+v, cloned onto %q, writes %v", p, e.cloneStore, e.pve.writes)
	}
	want := []ProbeTarget{{"203.0.113.80", 443, "open", "open"}, {"192.0.2.11", 8006, "closed", "none"}, {"192.0.2.13", 8006, "closed", "none"}}
	if !slices.Equal(p.Targets, want) {
		t.Errorf("targets %+v", p.Targets)
	}
	for _, s := range []string{"203.0.113.80:443 answered", "192.0.2.11:8006, 192.0.2.13:8006 did not", "end on this node"} {
		if !strings.Contains(p.Message, s) {
			t.Errorf("message without %q: %s", s, p.Message)
		}
	}
	if alias != "st:pc-probe-host-6571a0b1c2d3:tenant-path-probe" || len(e.pve.zones) != 0 {
		t.Errorf("network %q, zones left %+v", alias, e.pve.zones)
	}
	e.nothingLeft("host")
	if metal.HostTestEnds < probeDeadline+probeCleanup {
		t.Error("a host's test counts as dead while it can still run")
	}
}

func TestHostProbeFails(t *testing.T) {
	for name, tc := range map[string]struct {
		mut         func(*probeEnv, *HostProbe)
		state, want string
		untouched   bool
	}{
		"target closed":             {func(e *probeEnv, _ *HostProbe) { e.guest[hostTarget] = "none" }, ProbeFailed, hostTarget + ", 192.0.2.11:8006, 192.0.2.13:8006 did not answer", false},
		"target refused":            {func(e *probeEnv, _ *HostProbe) { e.guest[hostTarget] = "refused" }, ProbeFailed, hostTarget + " refused the connection", false},
		"own management port":       {func(e *probeEnv, _ *HostProbe) { e.guest["192.0.2.11:8006"] = "open" }, ProbeFailed, "192.0.2.11:8006 answered", false},
		"management port of member": {func(e *probeEnv, _ *HostProbe) { e.guest["192.0.2.13:8006"] = "refused" }, ProbeFailed, "192.0.2.13:8006 refused the connection", false},
		"apply paused": {func(e *probeEnv, _ *HostProbe) {
			e.pve.editedNode = "pve3"
		}, ProbeError, "node pve3 has a network edit that was saved and not applied", true},
		"SDN busy": {func(_ *probeEnv, h *HostProbe) {
			h.SDNLock = func(ctx context.Context) (context.Context, func(), bool, error) {
				return ctx, nil, false, nil
			}
		}, ProbeError, "another network change is being applied on this site; try again in a moment", true},
		"clone refused": {func(e *probeEnv, _ *HostProbe) {
			e.pve.failOnce["POST /nodes/pve1/qemu/9200/clone"] = `{"errors":{"storage":"no space left"}}`
		}, ProbeError, "cloning the test VM", false},
		"no evpn":     {func(_ *probeEnv, h *HostProbe) { h.Provider.Config["network"].(map[string]any)["isolation"] = "shared" }, ProbeError, "not isolated with EVPN", true},
		"no zone":     {func(_ *probeEnv, h *HostProbe) { h.Provider.Config["network"].(map[string]any)["cidrPool"] = "" }, ProbeError, "no default zone", true},
		"no template": {func(e *probeEnv, _ *HostProbe) { e.pve.templates[0].Node = "pve3" }, ProbeError, "run make servers again", true},
		"old pin, no template": {func(e *probeEnv, h *HostProbe) {
			e.pve.templates[0].Node = "pve3"
			h.pin("pve1")
		}, ProbeError, "run make servers again", true},
		"pin of a template in another pool": {func(e *probeEnv, h *HostProbe) {
			e.pve.templates[0].VMID, e.pve.templates[0].Pool = 9100, "pc-customer"
			h.pin("pve1")
		}, ProbeError, "run make servers again", true},
		"zone made, network refused": {func(e *probeEnv, _ *HostProbe) {
			e.pve.failOnce["POST /cluster/sdn/vnets"] = `{"errors":{"tag":"in use"}}`
		}, ProbeError, "making the test network", false},
		"no member to compare": {func(e *probeEnv, _ *HostProbe) { e.members[3]["online"] = 0 }, ProbeError, "no other member", true},
		"no target":            {func(_ *probeEnv, h *HostProbe) { h.Target = "" }, ProbeError, "testTarget", true},
		"unreadable cluster":   {func(e *probeEnv, _ *HostProbe) { e.pve.failOnce["GET /cluster/status"] = `{}` }, ProbeError, "members could not be read", true},
	} {
		t.Run(name, func(t *testing.T) {
			e, h := newHostEnv(t)
			tc.mut(e, h)
			RunHostProbe(context.Background(), *h)
			if p := e.saved; p == nil || p.State != tc.state || !strings.Contains(p.Message, tc.want) || p.FinishedAt == nil {
				t.Fatalf("probe %+v, want %q", p, tc.want)
			}
			if strings.Contains(e.saved.Message, "no space left") || strings.Contains(e.saved.Message, "in use") {
				t.Error("saved upstream error detail")
			}
			if tc.untouched && e.pve.writeCount("") != 0 {
				t.Errorf("writes before the refusal: %v", e.pve.writes)
			}
			if len(e.saved.Left) != 0 || len(e.pve.vms) != 0 || len(e.pve.vnets) != 0 || len(e.pve.zones) != 0 {
				t.Errorf("left: %v %v %v", e.pve.vms, e.pve.vnets, e.pve.zones)
			}
		})
	}
}

func TestHostProbeEndsAndNamesLeftovers(t *testing.T) {
	e, h := newHostEnv(t)
	e.pve.agent = false
	p := &TenantProbe{ID: "host-x", Node: "pve1", State: ProbeRunning}
	x, err := h.prepare(context.Background(), p)
	if err != nil || x.Deadline+hostProbeReads != probeDeadline {
		t.Fatalf("%+v, %v", x, err)
	}
	x.Deadline, x.Poll = 50*time.Millisecond, time.Millisecond
	x.Run(context.Background(), p)
	if e.saved.State != ProbeError || !strings.Contains(e.saved.Message, "guest agent") {
		t.Errorf("no agent: %+v", e.saved)
	}
	e.nothingLeft("no agent")

	e, h = newHostEnv(t)
	e.pve.keepVM = true
	RunHostProbe(context.Background(), *h)
	if len(e.saved.Left) != 1 || !strings.Contains(e.saved.Left[0], "qm destroy 120") {
		t.Errorf("leftover not named: %+v", e.saved)
	}
}

func TestHostProbeCleansUpAfterLostAnswer(t *testing.T) {
	const probeID = "host-6571a0b1c2d3"
	zone := pve.ZoneIDFor(probeProject(probeID))
	for _, tc := range []struct {
		name, request, cleanup, step string
		create                       func(*fakePVE)
	}{
		{"zone", "POST /cluster/sdn/zones", "DELETE /cluster/sdn/zones/" + zone, "making the test network", func(f *fakePVE) {
			f.zones = append(f.zones, pve.SDNZone{Zone: zone, Type: "evpn", State: "new"})
		}},
		{"clone", "POST /nodes/pve1/qemu/9200/clone", "DELETE /nodes/pve1/qemu/120", "cloning the test VM", func(f *fakePVE) {
			f.vms[120] = &fakeVM{cfg: map[string]any{"name": ProbeVMName(probeID)}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, h := newHostEnv(t)
			e.pve.failOnce[tc.request] = `{"message":"upstream-detail-marker"}`
			e.pve.onWrite = func(request string) {
				if request == tc.request {
					// The write took effect, but Proxmox answers 500.
					tc.create(e.pve)
					e.pve.onWrite = nil
				}
			}
			for run, want := range []string{ProbeError, ProbePassed} {
				RunHostProbe(context.Background(), *h)
				p := e.saved
				if p.State != want || len(p.Left) != 0 || len(e.pve.zones)+len(e.pve.vnets)+len(e.pve.vms) != 0 {
					t.Errorf("run %d: %+v, zones %v, vnets %v, VMs %v", run+1, p, e.pve.zones, e.pve.vnets, e.pve.vms)
				}
				if run == 0 && (!strings.Contains(p.Message, tc.step) || strings.Contains(p.Message, "upstream-detail-marker") || e.pve.writeCount(tc.cleanup) != 1) {
					t.Errorf("failed write: %+v, writes %v", p, e.pve.writes)
				}
			}
		})
	}
}
