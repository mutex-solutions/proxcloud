package platformlife

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	lostNode  = "pc-platform-system-pve1"
	otherNode = "pc-platform-system-pve2"
	lostUUID  = "11111111-aaaa-4111-8111-111111111111"
)

// lostSite is a platform with two system machines on two Proxmox nodes. The first one lost its power: its kubelet is
// silent, its VM is stopped, and the object store's pod is on it, with a volume on a storage that both nodes have.
type lostSite struct {
	*platform
	node, other, pv map[string]any
	vm              *fakeVM
	pveErr          error
	between         func()         // runs between the read of the Node and the question to Proxmox
	before          []Installation // older ones in the store
	job             *LostMachines
	changed         []machineChange // since the last look
}

func newLostSite(t *testing.T) *lostSite {
	s := &lostSite{platform: newPlatform(t, RunApply)}
	s.mutate(func(run *Run, in *Installation, _ *Secrets) { in.Status.BOM = &run.BOM })
	node := func(name, zone, ready string) map[string]any {
		n := meta(name, map[string]any{GroupLabel: GroupSystem, "topology.kubernetes.io/region": "lab", "topology.kubernetes.io/zone": zone})
		n["metadata"].(map[string]any)["resourceVersion"] = "7"
		n["spec"] = map[string]any{}
		n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}}
		return n
	}
	s.node, s.other = node(lostNode, "pve1", "Unknown"), node(otherNode, "pve2", "True")
	// As Kubernetes and the cluster chart leave them: the taint of a silent kubelet, the quotes of the chart.
	s.node["spec"] = map[string]any{"providerID": "proxmox://'" + strings.ToUpper(lostUUID) + "'",
		"taints": []any{map[string]any{"key": "node.kubernetes.io/unreachable", "effect": "NoExecute"}}}
	s.wl.put("/api/v1/nodes/"+lostNode, s.node)
	s.wl.put("/api/v1/nodes/"+otherNode, s.other)
	s.pod("objectstore-data")
	stays := meta("elsewhere", nil) // on the other machine, with a volume nobody finds: it says nothing about this one
	stays["metadata"].(map[string]any)["namespace"] = "store-internal"
	stays["spec"] = map[string]any{"nodeName": otherNode, "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "unknown"}}}}
	s.wl.put(seedNS+"store-internal/pods/elsewhere", stays)
	s.pv = s.claim("objectstore-data", "pvc-store", "pve1", "pve2")
	s.vm = &fakeVM{system: true, cfg: map[string]any{"name": lostNode, "tags": "proxcloud;pc-platform;pc-platform-pi-0a1b2c3d", "smbios1": "uuid=" + lostUUID + ",base64=1"}}
	s.pve.vms[130] = s.vm
	s.job = &LostMachines{Store: s, Log: s.r.Log, OnChange: func(_ *Installation, node string, off bool) { s.changed = append(s.changed, machineChange{node, off}) },
		Provider: func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
			if s.pveErr != nil {
				return nil, s.pveErr
			}
			if s.between != nil {
				s.between()
			}
			return s.r.Provider(ctx, id)
		}}
	return s
}

// pod is the object store's, on the lost machine, with these claims.
func (s *lostSite) pod(claims ...string) {
	var volumes []any
	for _, c := range claims {
		volumes = append(volumes, map[string]any{"name": c, "persistentVolumeClaim": map[string]any{"claimName": c}})
	}
	pod := meta("objectstore-0", nil)
	pod["metadata"].(map[string]any)["namespace"] = "store-tenant"
	pod["spec"] = map[string]any{"nodeName": lostNode, "volumes": volumes}
	s.wl.put(seedNS+"store-tenant/pods/objectstore-0", pod)
}

// claim is a claim with its volume, on a storage that these Proxmox nodes have. It answers the volume.
func (s *lostSite) claim(name, volume string, zones ...string) map[string]any {
	uid := "uid-of-" + volume
	s.wl.put(seedNS+"store-tenant/persistentvolumeclaims/"+name, map[string]any{"metadata": map[string]any{"name": name, "uid": uid},
		"spec": map[string]any{"volumeName": volume}, "status": map[string]any{"phase": "Bound"}})
	pv := map[string]any{"metadata": map[string]any{"name": volume}, "status": map[string]any{"phase": "Bound"},
		"spec": map[string]any{"claimRef": map[string]any{"namespace": "store-tenant", "name": name, "uid": uid}, "nodeAffinity": affinity(zones...)}}
	s.wl.put("/api/v1/persistentvolumes/"+volume, pv)
	return pv
}

// leftover is a volume of an earlier claim of the same name, which its reclaim policy kept.
func (s *lostSite) leftover(volume string, zones ...string) {
	s.wl.put("/api/v1/persistentvolumes/"+volume, map[string]any{"metadata": map[string]any{"name": volume}, "status": map[string]any{"phase": "Released"},
		"spec": map[string]any{"claimRef": map[string]any{"namespace": "store-tenant", "name": "objectstore-data", "uid": "uid-of-" + volume}, "nodeAffinity": affinity(zones...)}})
}

// zone moves a machine to another Proxmox node.
func zone(node map[string]any, name string) {
	node["metadata"].(map[string]any)["labels"].(map[string]any)["topology.kubernetes.io/zone"] = name
}

// startsAt lets the VM start while the platform cluster answers the read of path. Its Node does not change for it.
func (s *lostSite) startsAt(path string) {
	s.wl.onRead = func(read string) {
		if read == path {
			s.pve.mu.Lock()
			s.vm.running = true
			s.pve.mu.Unlock()
		}
	}
}

func (s *lostSite) zones(names ...string) {
	s.pv["spec"].(map[string]any)["nodeAffinity"] = affinity(names...)
}

// affinity is a volume's, as the CSI driver's provisioner writes it: one term for each Proxmox node.
func affinity(names ...string) map[string]any {
	var terms []any
	for _, z := range names {
		terms = append(terms, map[string]any{"matchExpressions": []any{
			map[string]any{"key": "topology.kubernetes.io/region", "operator": "In", "values": []any{"lab"}},
			map[string]any{"key": "topology.kubernetes.io/zone", "operator": "In", "values": []any{z}}}})
	}
	return map[string]any{"required": map[string]any{"nodeSelectorTerms": terms}}
}

// List and Secrets are the store of the job.
func (s *lostSite) List(context.Context) ([]Installation, error) {
	_, in, _ := s.state.snapshot()
	return append(slices.Clone(s.before), Installation{ID: "pi-ffffffff"}, *in), nil // the one before it is saved and not installed
}

func (s *lostSite) Secrets(context.Context, string) (*Secrets, error) {
	_, _, sec := s.state.snapshot()
	return sec, nil
}

// look is one pass of the job: what it told the audit log, and the log.
func (s *lostSite) look(t *testing.T) (changed []machineChange, logged string) {
	t.Helper()
	s.logs.Reset()
	s.changed = nil
	s.job.Pass(context.Background())
	return s.changed, s.logs.String()
}

func (s *lostSite) taints(node string) (out []string) {
	taints, _ := dig(s.wl.obj("/api/v1/nodes/"+node), "spec", "taints").([]any)
	for _, taint := range taints {
		m := taint.(map[string]any)
		out = append(out, str(m, "key")+"="+str(m, "value")+":"+str(m, "effect"))
	}
	return out
}

const (
	unreachable = "node.kubernetes.io/unreachable=:NoExecute"
	marked      = "node.kubernetes.io/out-of-service=proxcloud:NoExecute"
)

func ready(n map[string]any, status string) {
	n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status}}}
}

// The taint that lets Kubernetes take the pods and the volumes of a machine away is set only when Proxmox says that this
// machine is off and what runs on it has another one to go to. Every other case is one in which the machine may still
// write, or in which moving gains nothing, and writes nothing.
func TestLostMachineIsMarkedOnlyWhenProxmoxSaysItIsOff(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(s *lostSite)
		want bool
		err  string
	}{
		"stopped, the storage is shared":                                      {func(*lostSite) {}, true, ""},
		"stopped, the volume names no node":                                   {func(s *lostSite) { delete(s.pv["spec"].(map[string]any), "nodeAffinity") }, true, ""},
		"stopped, nothing on it has a volume":                                 {func(s *lostSite) { s.wl.drop(seedNS + "store-tenant/pods/objectstore-0") }, true, ""},
		"cut off or slow: the VM runs":                                        {func(s *lostSite) { s.vm.running = true }, false, ""},
		"the Proxmox node does not answer":                                    {func(s *lostSite) { s.pveErr = errors.New("no route to pve1") }, false, "no route to pve1"},
		"the VM cannot be read":                                               {func(s *lostSite) { s.pve.deny = map[string]int{"GET /nodes/pve1/qemu/130/status/current": 595} }, false, ""},
		"a migration holds the VM":                                            {func(s *lostSite) { s.vm.cfg["lock"] = "migrate" }, false, ""},
		"the VM is suspended to disk":                                         {func(s *lostSite) { s.vm.cfg["lock"] = "suspended" }, false, ""},
		"the VM of that name is another one":                                  {func(s *lostSite) { s.vm.cfg["smbios1"] = "uuid=22222222-aaaa-4222-8222-222222222222" }, false, ""},
		"two VMs of that name":                                                {func(s *lostSite) { s.pve.vms[131] = &fakeVM{system: true, running: true, cfg: s.vm.cfg} }, false, ""},
		"the VM is not this installation's":                                   {func(s *lostSite) { s.vm.cfg["tags"] = "proxcloud" }, false, ""},
		"the Node has no provider id":                                         {func(s *lostSite) { delete(s.node["spec"].(map[string]any), "providerID") }, false, ""},
		"the kubelet still speaks":                                            {func(s *lostSite) { ready(s.node, "False") }, false, ""},
		"the kubelet came back meanwhile":                                     {func(s *lostSite) { s.between = func() { s.node["metadata"].(map[string]any)["resourceVersion"] = "8" } }, false, "409"},
		"the VM starts while the pods are read":                               {func(s *lostSite) { s.startsAt("/api/v1/pods") }, false, ""},
		"the VM starts while the volume is read":                              {func(s *lostSite) { s.startsAt("/api/v1/persistentvolumes/pvc-store") }, false, ""},
		"the volume is on its own Proxmox node":                               {func(s *lostSite) { s.zones("pve1") }, false, ""},
		"the volume is on its own Proxmox node, and so is the second machine": {func(s *lostSite) { s.zones("pve1"); zone(s.other, "pve1") }, true, ""},
		"now on its own Proxmox node, an earlier one of the name was shared, listed first": {func(s *lostSite) { s.zones("pve1"); s.leftover("pvc-a", "pve1", "pve2") }, false, ""},
		"now on its own Proxmox node, an earlier one of the name was shared, listed last":  {func(s *lostSite) { s.zones("pve1"); s.leftover("pvc-z", "pve1", "pve2") }, false, ""},
		"now shared, an earlier one of the name was not, listed first":                     {func(s *lostSite) { s.leftover("pvc-a", "pve1") }, true, ""},
		"now shared, an earlier one of the name was not, listed last":                      {func(s *lostSite) { s.leftover("pvc-z", "pve1") }, true, ""},
		"the volume is of an earlier claim of the name": {func(s *lostSite) {
			s.pv["spec"].(map[string]any)["claimRef"].(map[string]any)["uid"] = "another"
		}, false, ""},
		"the volume is released": {func(s *lostSite) { s.pv["status"] = map[string]any{"phase": "Released"} }, false, ""},
		"the claim is not bound": {func(s *lostSite) {
			s.wl.obj(seedNS + "store-tenant/persistentvolumeclaims/objectstore-data")["status"] = map[string]any{"phase": "Lost"}
		}, false, ""},
		"the claim is not there": {func(s *lostSite) { s.wl.drop(seedNS + "store-tenant/persistentvolumeclaims/objectstore-data") }, false, ""},
		"the volume is ephemeral": {func(s *lostSite) {
			s.wl.obj(seedNS + "store-tenant/pods/objectstore-0")["spec"].(map[string]any)["volumes"] = []any{map[string]any{"name": "data", "ephemeral": map[string]any{}}}
		}, false, ""},
		"two volumes, and no machine reaches both": {func(s *lostSite) {
			third := maps.Clone(s.other)
			third["metadata"] = map[string]any{"name": "pc-platform-system-pve3", "labels": map[string]any{GroupLabel: GroupSystem, "topology.kubernetes.io/region": "lab", "topology.kubernetes.io/zone": "pve3"}}
			s.wl.put("/api/v1/nodes/pc-platform-system-pve3", third)
			s.claim("two", "pvc-two", "pve1", "pve3")
			s.pod("objectstore-data", "two")
		}, false, ""},
		"the volume cannot be found": {func(s *lostSite) { s.wl.drop("/api/v1/persistentvolumes/pvc-store") }, false, ""},
		"no second system machine":   {func(s *lostSite) { s.wl.drop("/api/v1/nodes/" + otherNode) }, false, ""},
		"no volume and no second machine": {func(s *lostSite) {
			s.wl.drop(seedNS + "store-tenant/pods/objectstore-0")
			s.wl.drop("/api/v1/nodes/" + otherNode)
		}, false, ""},
		"the second one is lost too":   {func(s *lostSite) { ready(s.other, "Unknown") }, false, ""},
		"the second one takes no pods": {func(s *lostSite) { s.other["spec"] = map[string]any{"unschedulable": true} }, false, ""},
		"a machine of another group": {func(s *lostSite) {
			s.node["metadata"].(map[string]any)["labels"].(map[string]any)[GroupLabel] = GroupDBaaS
		}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLostSite(t)
			c.edit(s)
			changed, logged := s.look(t)
			if strings.Contains(logged, "not looked for") != (c.err != "") || !strings.Contains(logged, c.err) {
				t.Fatalf("log %q, want %q", logged, c.err)
			}
			want := []string{unreachable}
			if c.want {
				want = append(want, marked)
			}
			if got := s.taints(lostNode); !slices.Equal(got, want) || (len(changed) == 1) != c.want || len(s.taints(otherNode)) != 0 {
				t.Fatalf("taints %v, want %v; changed %+v", got, want, changed)
			}
			if c.want && changed[0] != (machineChange{lostNode, true}) {
				t.Fatalf("changed %+v", changed)
			}
		})
	}
}

// The taint goes with the first sign that the machine is back: until then no pod starts on it. One the operator set stays.
func TestMarkOfALostMachineIsTakenAway(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(s *lostSite)
		want []string
	}{
		"still off":                         {func(*lostSite) {}, []string{unreachable, marked}},
		"the VM runs again":                 {func(s *lostSite) { s.vm.running = true }, []string{unreachable}},
		"the node is Ready":                 {func(s *lostSite) { ready(s.node, "True"); s.pveErr = errors.New("not asked") }, []string{unreachable}},
		"Proxmox does not answer":           {func(s *lostSite) { s.pveErr = errors.New("away") }, []string{unreachable, marked}},
		"the volume can no longer go there": {func(s *lostSite) { s.zones("pve1") }, []string{unreachable, marked}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLostSite(t)
			if _, logged := s.look(t); !slices.Contains(s.taints(lostNode), marked) {
				t.Fatalf("not marked: %v, %s", s.taints(lostNode), logged)
			}
			c.edit(s)
			changed, _ := s.look(t)
			if back := len(c.want) == 1; back != slices.Equal(changed, []machineChange{{lostNode, false}}) {
				t.Errorf("changed %+v", changed)
			}
			if got := s.taints(lostNode); !slices.Equal(got, c.want) {
				t.Fatalf("taints %v, want %v", got, c.want)
			}
		})
	}
	s := newLostSite(t)
	theirs := map[string]any{"key": outOfServiceTaint, "value": "nodeshutdown", "effect": "NoExecute"}
	s.node["spec"].(map[string]any)["taints"] = []any{theirs}
	for _, status := range []string{"Unknown", "True"} {
		ready(s.node, status)
		if changed, logged := s.look(t); len(changed) != 0 || len(s.taints(lostNode)) != 1 {
			t.Fatalf("the operator's taint with Ready %s: %v, %+v, %s", status, s.taints(lostNode), changed, logged)
		}
	}
}

// Only a platform whose installed release says so gets its volumes moved: an upgrade of the portal alone starts nothing.
// Up to 0.16.1 the platform's volume driver can format a disk right after it was attached. A taint that is there
// is taken away whatever the release.
func TestLostMachineOfAnotherRelease(t *testing.T) {
	for name, edit := range map[string]func(in *Installation){
		"0.16.1":                           func(in *Installation) { in.Status.BOM = &BOMRef{Release: "0.16.1", SHA256: previousSHA256["0.16.1"]} },
		"0.17.1":                           func(in *Installation) { in.Status.BOM = &BOMRef{Release: "0.17.1", SHA256: previousSHA256["0.17.1"]} },
		"a release this build cannot know": func(in *Installation) { in.Status.BOM = &BOMRef{Release: "0.99.0", SHA256: strings.Repeat("0", 64)} },
		"an upgrade that has not finished": func(in *Installation) { in.Status.TargetBOM = &BOMRef{Release: "0.99.0"} },
	} {
		t.Run(name, func(t *testing.T) {
			s := newLostSite(t)
			s.mutate(func(_ *Run, in *Installation, _ *Secrets) { edit(in) })
			if changed, logged := s.look(t); len(changed) != 0 || !slices.Equal(s.taints(lostNode), []string{unreachable}) || !strings.Contains(logged, "release does not move") {
				t.Fatalf("%+v, taints %v, log %q", changed, s.taints(lostNode), logged)
			}
			s = newLostSite(t)
			s.look(t)
			s.mutate(func(_ *Run, in *Installation, _ *Secrets) { edit(in) })
			s.vm.running = true
			if changed, _ := s.look(t); !slices.Equal(changed, []machineChange{{lostNode, false}}) || !slices.Equal(s.taints(lostNode), []string{unreachable}) {
				t.Fatalf("not taken away: %+v, taints %v", changed, s.taints(lostNode))
			}
		})
	}
	prev, err := Previous()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append(prev, must(Current())) {
		if c := compBOM(b.BOM, ClusterWorkload, "proxmox-csi"); c != nil && c.EvictAfterSeconds > 0 && c.Chart.Version == "0.5.15" {
			t.Errorf("%s moves volumes with the driver that can format a disk", b.BOM.Release)
		}
	}
}

// Platforms that do not answer hold up no other one, neither the taint nor its end.
func TestLostMachinesOfOnePlatformDoNotWaitForAnother(t *testing.T) {
	s := newLostSite(t)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // takes the connection and says nothing
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	_, in, _ := s.state.snapshot()
	for _, id := range []string{"pi-00000001", "pi-00000002"} {
		stalled, seed := *in, *in.Status.Seed
		seed.APIServer = "https://" + silent.Addr().String()
		stalled.ID, stalled.Status.Seed = id, &seed
		s.before = append(s.before, stalled)
	}
	s.job.limit = 3 * time.Second
	var at time.Duration
	started, record := time.Now(), s.job.OnChange
	s.job.OnChange = func(in *Installation, node string, off bool) { at = time.Since(started); record(in, node, off) }
	for _, off := range []bool{true, false} {
		s.vm.running = !off
		started = time.Now()
		changed, logged := s.look(t)
		if !slices.Equal(changed, []machineChange{{lostNode, off}}) || at >= s.job.limit {
			t.Fatalf("off %v: %+v after %s, %s", off, changed, at, logged)
		}
		if took := time.Since(started); took > 3*s.job.limit {
			t.Fatalf("the pass took %s", took)
		}
	}
}

// Each platform has a goroutine of its own, which the scheduler's guard does not see: a panic there must not end the portal.
func TestLostMachinesSurvivesAPanic(t *testing.T) {
	s := newLostSite(t)
	s.between = func() { panic("boom") }
	if changed, logged := s.look(t); len(changed) != 0 || !strings.Contains(logged, "boom") {
		t.Fatalf("%+v, %s", changed, logged)
	}
}

// An operator finds in the log why a lost machine was left alone: once, and not at every look.
func TestLostMachineLeftAloneIsSaidOnce(t *testing.T) {
	s := newLostSite(t)
	s.vm.running = true
	for i, want := range []string{"Proxmox does not say", "", "no other system machine reaches the volume of pod store-tenant/objectstore-0", "", "no route to pve1", "", ""} {
		switch i {
		case 2:
			s.zones("pve1")
		case 4:
			s.zones("pve1", "pve2")
			s.pveErr = errors.New("no route to pve1")
		case 6:
			ready(s.node, "True")
		}
		if _, logged := s.look(t); (want == "") != (logged == "") || !strings.Contains(logged, want) || strings.Count(logged, "\n") > 1 {
			t.Fatalf("look %d: %q, want %q", i, logged, want)
		}
	}
}

// The other VMs of the pool are not read: their Proxmox node can be the slow one.
func TestLostMachineReadsNoOtherVM(t *testing.T) {
	s := newLostSite(t)
	s.pve.vms[140] = &fakeVM{system: true, running: true, cfg: map[string]any{"name": otherNode, "tags": s.vm.cfg["tags"]}}
	var read []string
	s.pve.onRead = func(path string) { read = append(read, path) }
	if changed, logged := s.look(t); len(changed) != 1 || !slices.Contains(read, "/nodes/pve1/qemu/130/status/current") ||
		slices.ContainsFunc(read, func(path string) bool { return strings.Contains(path, "/qemu/140/") }) {
		t.Fatalf("%+v, read %v, %s", changed, read, logged)
	}
}

// A site whose machines all answer costs one read and asks Proxmox nothing.
func TestLostMachinesAsksProxmoxOnlyForALostOne(t *testing.T) {
	s := newLostSite(t)
	ready(s.node, "True")
	s.pveErr = errors.New("asked")
	if changed, logged := s.look(t); logged != "" || len(changed) != 0 {
		t.Fatalf("%+v, %s", changed, logged)
	}
}

// The components that leave a lost machine early carry it in the pod of every chart they are, as the BOM says.
// Nothing with a volume has it. (An apply of an earlier BOM renders none: TestRenderGoldenOfPreviousBOMs.)
func TestEvictAfterIsInThePods(t *testing.T) {
	helm := helmBin(t)
	b, in := embedded(t), renderInput()
	pods := map[string][]string{
		"cilium": {"cilium-operator"}, "cert-manager": {"cert-manager", "cert-manager-cainjector", "cert-manager-webhook"},
		"argocd": {"argocd-redis", "argocd-repo-server", "argocd-server"}, "kamaji": {"kamaji"},
		"cnpg": {"cnpg-cloudnative-pg"}, barmanCloud: {"barman-cloud-plugin-barman-cloud"},
		"mariadb-operator": {"mariadb-operator", "mariadb-operator-webhook"}, "proxmox-csi": {"proxmox-csi-proxmox-csi-plugin-controller"},
	}
	if len(evictable) != len(pods) {
		t.Errorf("evictable components: %v, want %d", evictable, len(pods))
	}
	seconds := func(obj map[string]any) (out []any) {
		tolerations, _ := dig(obj, "spec", "template", "spec", "tolerations").([]any)
		for _, tol := range tolerations {
			if s := dig(tol, "tolerationSeconds"); s != nil {
				if dig(tol, "operator") != "Exists" || dig(tol, "effect") != "NoExecute" {
					t.Errorf("%s: wrong eviction toleration %v", str(obj, "metadata", "name"), tol)
				}
				out = append(out, dig(tol, "key"), s)
			}
		}
		return out
	}
	for name := range pods {
		c := *comp(t, b, ClusterWorkload, name)
		if c.EvictAfterSeconds != 30 {
			t.Errorf("%s: evictAfterSeconds %d", name, c.EvictAfterSeconds)
		}
		p, err := componentPart(b, c, in)
		if err != nil {
			t.Fatal(err)
		}
		app, err := renderApplication(b, in, c, p, map[string]bool{})
		if err != nil {
			t.Fatal(err)
		}
		objs := byKindName(t, helm, pinnedChart(t, c.Chart), c.Name, c.Namespace, dig(app, "spec", "source", "helm", "valuesObject"))
		if name == "cilium" {
			// A Helm list replaces the chart defaults. The operator must still start before the node is Ready,
			// but the original effect-less not-ready toleration would also tolerate NoExecute forever.
			tols, _ := dig(objs["Deployment/cilium-operator"], "spec", "template", "spec", "tolerations").([]any)
			var startup []string
			for _, tol := range tols {
				if dig(tol, "tolerationSeconds") == nil {
					rule := tol.(map[string]any)
					startup = append(startup, str(rule, "key")+":"+str(rule, "effect"))
				}
			}
			if !slices.Equal(startup, []string{"node-role.kubernetes.io/control-plane:", "node-role.kubernetes.io/master:",
				"node.kubernetes.io/not-ready:NoSchedule", "node.cloudprovider.kubernetes.io/uninitialized:", "node.cilium.io/agent-not-ready:"}) {
				t.Errorf("Cilium operator startup tolerations: %v", startup)
			}
		}
		var with []string
		for key, obj := range objs {
			if got := seconds(obj); len(got) != 0 {
				with = append(with, strings.TrimPrefix(key, "Deployment/"))
				if !slices.Equal(got, []any{"node.kubernetes.io/not-ready", 30, "node.kubernetes.io/unreachable", 30}) {
					t.Errorf("%s: tolerations %v", key, got)
				}
				volumes, _ := dig(obj, "spec", "template", "spec", "volumes").([]any)
				if slices.ContainsFunc(volumes, func(v any) bool { return dig(v, "persistentVolumeClaim") != nil }) {
					t.Errorf("%s has a volume", key)
				}
			}
		}
		if slices.Sort(with); !slices.Equal(with, pods[name]) {
			t.Errorf("%s: pods %v, want %v", name, with, pods[name])
		}
	}
}

func TestValidateEvictAfter(t *testing.T) {
	for name, c := range map[string]struct {
		component string
		seconds   int
		ok        bool
	}{
		"as shipped": {"cnpg", 30, true}, "none": {"cnpg", 0, true}, "too short": {"cnpg", 5, false}, "longer than the default": {"cnpg", 600, false},
		"a store": {objectStoreTenant, 30, false}, "backup store": {objectStoreInternal, 30, false}, "registry": {FeatureRegistry, 30, false},
		"etcd": {"kamaji-etcd", 30, false}, "address allocator": {"metallb", 30, false},
	} {
		b := embedded(t)
		comp(t, b, ClusterWorkload, c.component).EvictAfterSeconds = c.seconds
		if err := b.Validate(); (err == nil) != c.ok || (err != nil && !strings.Contains(err.Error(), "evictAfterSeconds")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The plan names the controllers a move restarts for it, in a row of its own: their charts stay.
func TestPlanNamesWhatEvictAfterRestarts(t *testing.T) {
	kept, ok := Lookup(previousSHA256["0.17.1"])
	if !ok {
		t.Fatal("this build does not embed the 0.17.1 BOM")
	}
	row := func(from, to *BOM) *PlanChange {
		rows := Classify(from, to)
		if i := slices.IndexFunc(rows, func(c PlanChange) bool { return c.Name == evictRow }); i >= 0 {
			return &rows[i]
		}
		return nil
	}
	last, ok := Lookup(previousSHA256["0.18.1"])
	if !ok {
		t.Fatal("this build does not embed the 0.18.1 BOM")
	}
	if got := row(kept.BOM, last.BOM); got == nil || got.To != "cnpg, barman-cloud, proxmox-csi, mariadb-operator" {
		t.Fatalf("0.17.1 to 0.18.1: %+v", got)
	}
	got := row(last.BOM, embedded(t))
	if got == nil || got.To != "cilium, cert-manager, argocd, kamaji" || got.Class != ClassChart || got.Stage != stageWorkloadPlatform || got.Blocking != "" || !strings.Contains(got.Impact, "replaced once") {
		t.Fatalf("0.18.1 to this build: %+v", got)
	}
	if got := row(embedded(t), embedded(t)); got != nil {
		t.Fatalf("no move: %+v", got)
	}
}
