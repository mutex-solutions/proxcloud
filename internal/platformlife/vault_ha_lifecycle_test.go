package platformlife

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// newHAInstallFixture is installFixture for an onboarding that began with three voters.
func newHAInstallFixture(t *testing.T, mode string) *installFixture {
	t.Helper()
	f := newInstallFixture(t, mode)
	in, sec := f.load()
	threeHosts(in)
	o := &in.Status.Vault.Onboarding
	o.Replicas, o.Peers = 3, [2]VaultClaimReceipt{{memberUID(1, 1), "rv-1"}, {memberUID(1, 2), "rv-2"}}
	f.commit(in, sec)
	f.core = map[string]map[string]any{}
	pending := must(json.Marshal(f.disk.pvc))
	for i := range vaultHAVoters {
		pvc, req := f.disk.pvc, in.vaultNames().claim(i)
		if i > 0 {
			if pvc = nil; json.Unmarshal(pending, &pvc) != nil {
				t.Fatal("claim")
			}
		}
		meta := pvc["metadata"].(map[string]any)
		meta["name"], meta["labels"], meta["uid"] = req.Name(), req.Labels(), o.claim(i).ClaimUID
		f.core["persistentvolumeclaims/"+req.Name()] = pvc
	}
	return f
}

func (f *installFixture) haNames() vaultNames { return vaultNames{id: f.disk.in.ID, ha: true} }

// ListNodes: a machine that is full, one that takes no pods, and one on each host.
func (f *installFixture) ListNodes(context.Context) (nodes []map[string]any, err error) {
	for i, name := range []string{"full", "cordoned", "machine-0", "machine-1", "machine-2"} {
		zone, cpu := "pve3", "4"
		if i > 1 {
			zone = fmt.Sprint("pve", i-1)
		} else if i == 0 {
			cpu = "499m"
		}
		if f.mode == "no other machine" && zone != "pve1" {
			continue
		}
		n := diskWorker(name, zone)
		n["status"].(map[string]any)["allocatable"] = map[string]any{"cpu": cpu, "memory": "8Gi"}
		n["spec"] = map[string]any{"unschedulable": i == 1}
		nodes = append(nodes, n)
	}
	return nodes, nil
}
func (f *installFixture) ListPodsAllNamespaces(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}

// ReplaceCore gives a pending claim to a machine. The driver makes the disk by the next read.
func (f *installFixture) ReplaceCore(_ context.Context, plural string, obj map[string]any) error {
	name := str(obj, "metadata", "name")
	i := slices.IndexFunc([]int{0, 1, 2}, func(i int) bool { return f.haNames().claim(i).Name() == name })
	if machine := str(obj, "metadata", "annotations", selectedNodeKey); plural != "persistentvolumeclaims" || i < 1 || str(obj, "status", "phase") != "Pending" || machine != fmt.Sprint("machine-", i) {
		f.t.Error("wrong change of", plural, name, machine)
	}
	f.placed = name
	return nil
}
func (f *installFixture) provision(name string) {
	i := slices.IndexFunc([]int{0, 1, 2}, func(i int) bool { return f.haNames().claim(i).Name() == name })
	if i < 1 || f.placed != name || f.mode == "no disk yet" {
		return
	}
	f.placed = ""
	host := fmt.Sprint("pve", i+1)
	if f.mode == "peer on the same host" {
		host = "pve1"
	}
	f.bindTo(f.core["persistentvolumeclaims/"+name], memberUID(2, i), host)
	if f.mode == "peer on another disk" {
		f.core["persistentvolumes/pvc-"+memberUID(1, i)]["spec"].(map[string]any)["csi"].(map[string]any)["volumeHandle"] = "az1/pve2/local-lvm/vm-100-disk-0"
	}
}

// peers is what the cluster does with a stage: a pod for each new voter, on the disk it has.
func (f *installFixture) peers(stage any) {
	name, _ := stage.(string)
	f.voters = max(slices.Index(vaultStages, name), 0) + 1
	for i := 1; i < f.voters; i++ {
		pod := "pods/" + f.haNames().pod(i)
		if f.core[pod] != nil {
			continue
		}
		if str(f.core["persistentvolumeclaims/"+f.haNames().claim(i).Name()], "status", "phase") != "Bound" {
			f.t.Error("started a voter before its disk was there", i)
		}
		machine, since := fmt.Sprint("machine-", i), time.Now().Add(-time.Minute)
		switch f.mode {
		case "peer just started":
			since = time.Now()
		case "peer on the same machine":
			machine = "machine-0"
		case "peer has another cluster":
			f.cluster = diskOp
		}
		f.core[pod] = map[string]any{"metadata": map[string]any{"uid": f.uid()}, "spec": map[string]any{"nodeName": machine},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": since.UTC().Format(time.RFC3339)}}}}
	}
}

func (f *installFixture) RaftServers(_ context.Context, token string) (servers []vault.RaftServer, err error) {
	if token != "evidence" {
		return nil, vault.ErrDenied
	}
	for i := range f.voters {
		if name := f.haNames().pod(i); f.core["pods/"+name] != nil {
			servers = append(servers, vault.RaftServer{NodeID: name, Leader: i == 0, Voter: i == 0 || f.mode != "peer without a vote"})
		}
	}
	if f.mode == "stranger" {
		servers = append(servers, vault.RaftServer{NodeID: "other", Voter: true})
	}
	return servers, nil
}

func (f *installFixture) RaftHealth(context.Context, string) (map[string]bool, error) {
	return map[string]bool{f.haNames().pod(0): f.mode != "first voter silent", f.haNames().pod(1): f.mode != "peer behind", f.haNames().pod(2): f.mode != "third voter behind"}, nil
}

func TestVaultInstallJoinsThreeVoters(t *testing.T) {
	for _, lose := range []string{"", vaultVerifying, vaultRemovingBootstrap, vaultJoining, vaultRunning, vaultEnrolling, vaultAwaitingCustody} {
		t.Run("lost "+lose, func(t *testing.T) {
			f := newHAInstallFixture(t, "")
			f.lose = lose
			var p VaultInstallProgress
			for range 12 {
				if p, _ = f.call(); p.Phase == vaultAwaitingCustody && p.Waiting == "" {
					break
				}
			}
			in, _ := f.load()
			w, names := in.Status.Vault.Workload, in.vaultNames()
			if p.Phase != vaultAwaitingCustody || in.completeVault() == nil || in.vaultHeld() != nil || f.logins != 1 || f.heads != 1 {
				t.Fatalf("not complete %+v %+v", p, w)
			}
			for i, m := range w.members() {
				if want := fmt.Sprintf("az1/pve%d/local-lvm/vm-9999-pvc-%s", i+1, in.Status.Vault.Onboarding.claim(i).ClaimUID); m.VolumeHandle != want || m.ClaimUID != in.Status.Vault.Onboarding.claim(i).ClaimUID {
					t.Error("disk of voter", i, m)
				}
			}
			// One voter more with each commit, and nothing open before the third.
			var stages []string
			for _, s := range f.saved {
				if s.Workload.HAStage != "" && !slices.Contains(stages, s.Workload.HAStage) {
					stages = append(stages, s.Workload.HAStage)
				}
				if s.Onboarding.Phase == vaultRunning && s.Workload.HAStage != vaultStageThree {
					t.Error("went on without the third voter")
				}
			}
			if !slices.Equal(stages, vaultStages) {
				t.Error("stages", stages)
			}
			want := []string{names.bootstrap(), names.edgeTLS(), names.seal(in.Status.Vault.SealID), names.tls(0), names.tls(1), names.tls(2)}
			for i := range want {
				want[i] = "secrets/" + want[i]
			}
			slices.Sort(want)
			if slices.Sort(f.created); !slices.Equal(f.created, want) {
				t.Error("Secrets", f.created)
			}
			for i := range vaultHAVoters {
				if data, _ := f.core["secrets/"+names.tls(i)]["data"].(map[string]any); len(data) != 3 || data["ca.crt"] == nil {
					t.Error("voter", i, "cannot check the one it joins")
				}
			}
			values := dig(f.app, "spec", "source", "helm", "valuesObject")
			if fmt.Sprintf("%v %v %v", dig(values, "replicas"), dig(values, "haStage"), dig(values, "bootstrap")) != "3 complete false" || f.core["secrets/"+names.bootstrap()] != nil {
				t.Error("last render", values)
			}
			before, applied := string(f.in), len(f.applied)
			if _, err := f.call(); err != nil || string(f.in) != before || len(f.applied) != applied {
				t.Error("a finished install changed something", err)
			}
		})
	}
}

func TestVaultInstallHoldsAtJoining(t *testing.T) {
	for mode, tc := range map[string]struct {
		says     string
		refused  bool
		rendered int
	}{
		"no other machine":         {"Waiting for a machine for the voter bao-", false, 1},
		"no disk yet":              {"on the machine machine-1", false, 1},
		"peer without a vote":      {"does not count it as a voter yet", false, 2},
		"peer behind":              {"has not caught up", false, 2},
		"peer just started":        {"less than 30 seconds", false, 2},
		"first voter silent":       {"has not heard from it", false, 1},
		"peer has another cluster": {"not the recorded Vault cluster", true, 2},
		"peer on the same machine": {"shares its machine", true, 2},
		"peer on the same host":    {"is on the Proxmox host pve1", true, 1},
		"peer on another disk":     {"not the one the platform's storage driver makes", true, 1},
		"stranger":                 {"has the member other", true, 1},
	} {
		t.Run(mode, func(t *testing.T) {
			f := newHAInstallFixture(t, mode)
			var p VaultInstallProgress
			var err error
			for range 6 {
				p, err = f.call()
			}
			in, _ := f.load()
			w := in.Status.Vault.Workload
			if p.Phase != vaultJoining || w.HAStage != vaultStageSeed || w.Peers != [2]VaultMember{} || in.vaultHeld() == nil || f.voters != tc.rendered {
				t.Fatal("did not hold", p, err, w.HAStage, f.voters)
			}
			var stop VaultInstallStop
			if errors.As(err, &stop) != tc.refused || !strings.Contains(p.Waiting+string(stop), tc.says) {
				t.Fatal("wrong reason", p.Waiting, err)
			}
			if f.logins+f.buckets+f.heads != 0 || slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }) {
				t.Fatal("enrolled or recorded an unfinished set")
			}
			// What only took time goes on with the same request.
			if f.mode = ""; tc.refused {
				return
			}
			delete(f.core, "pods/"+f.haNames().pod(1))
			for range 8 {
				p, err = f.call()
			}
			if err != nil || p.Phase != vaultAwaitingCustody {
				t.Fatal("did not go on", p, err)
			}
		})
	}
	// Three voters whose second disk is gone or another one stop as well.
	f := newHAInstallFixture(t, "peer behind")
	for range 4 {
		f.call()
	}
	f.core["persistentvolumeclaims/"+f.haNames().claim(1).Name()]["metadata"].(map[string]any)["uid"] = diskClass
	if _, err := f.call(); err == nil || !strings.Contains(err.Error(), "gone or was replaced") {
		t.Fatal("joined on a replaced claim", err)
	}
}

// A three-voter onboarding that cannot go on is taken back like any other.
func TestVaultAbandonThreeVoters(t *testing.T) {
	for _, mode := range []string{"claims", "lost answer", "peer behind", ""} {
		t.Run(mode, func(t *testing.T) {
			f := &abandonFixture{installFixture: newHAInstallFixture(t, mode)}
			in, sec := f.load()
			o := &in.Status.Vault.Onboarding
			switch mode {
			case "claims":
			case "lost answer":
				o.Phase, o.ClaimUID, o.ClaimVersion, o.Peers = vaultClaimIntent, "", "", [2]VaultClaimReceipt{}
				f.commit(in, sec)
			default:
				for range 8 {
					f.call()
				}
			}
			asked := map[string]bool{}
			run := func() (VaultInstallProgress, error) {
				in, sec := f.load()
				return (&vaultAbandon{in: in, sec: sec, seed: f, wl: f,
					disk:  func(_ context.Context, volume string) (string, error) { asked[volume] = true; return "", nil },
					users: func(context.Context) error { return nil },
					begin: func(context.Context) error {
						in.Status.Vault.Onboarding.Phase = vaultAbandoning
						f.commit(in, sec)
						return nil
					},
					clear: func(context.Context) error { return nil },
				}).run(t.Context())
			}
			f.core["persistentvolumeclaims/other"] = map[string]any{"metadata": map[string]any{"uid": "x", "namespace": FeatureVault}}
			if _, err := run(); err == nil || f.disk.ns == nil {
				t.Fatal("deleted a claim that is not ours")
			}
			delete(f.core, "persistentvolumeclaims/other")
			var p VaultInstallProgress
			var err error
			for range 3 {
				if p, err = run(); err != nil {
					t.Fatal(err)
				}
				if f.disk.ns != nil && dig(f.disk.ns, "metadata", "deletionTimestamp") != nil {
					f.disk.ns, f.core = nil, map[string]map[string]any{}
				}
			}
			if p.Phase != VaultAbandoned {
				t.Fatal("did not end", p)
			}
			if want := map[bool]int{true: 3}[mode == "" || mode == "peer behind"]; len(asked) != want {
				t.Fatal("disks looked for:", asked)
			}
		})
	}
}

// haRestart is three running voters. A deleted pod comes back from the new
// template, and counts again after settle.
type haRestart struct {
	vaultSpaceCluster
	vaultSiteClient
	t       *testing.T
	names   vaultNames
	pods    [3]map[string]any
	leader  int
	health  [3]bool
	refuse  bool
	drained bool // a drain has taken another voter since the last look
	changes []string
}

func newHARestart(t *testing.T, in *Installation, old ...int) *haRestart {
	f := &haRestart{t: t, names: in.vaultNames(), health: [3]bool{true, true, true}}
	for i := range f.pods {
		f.pods[i] = f.pod(i, map[bool]string{true: "old", false: "new"}[slices.Contains(old, i)], true)
	}
	return f
}

func (f *haRestart) pod(i int, revision string, ready bool) map[string]any {
	return map[string]any{"metadata": map[string]any{"uid": fmt.Sprint(revision, "-", i), "labels": map[string]any{"controller-revision-hash": revision}}, "spec": map[string]any{"nodeName": fmt.Sprint("machine-", i)},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": map[bool]string{true: "True", false: "False"}[ready], "lastTransitionTime": "2026-01-02T03:04:05Z"}}}}
}
func (f *haRestart) index(pod string) int {
	i := slices.Index(func() []string { p := f.names.haPods(); return p[:] }(), pod)
	if i < 0 {
		f.t.Fatal("another pod", pod)
	}
	return i
}
func (f *haRestart) settle() {
	for i := range f.pods {
		f.pods[i], f.health[i] = f.pod(i, str(f.pods[i], "metadata", "labels", "controller-revision-hash"), true), true
	}
}
func (f *haRestart) GetCore(_ context.Context, _, _, name string) (map[string]any, error) {
	return f.pods[f.index(name)], nil
}
func (f *haRestart) GetCR(context.Context, string, string, string, string, string) (map[string]any, error) {
	return map[string]any{"metadata": map[string]any{"generation": 2.0}, "status": map[string]any{"observedGeneration": 2.0, "updateRevision": "new"}}, nil
}
func (f *haRestart) EvictPod(_ context.Context, ns, name, uid string) error {
	i := f.index(name)
	if f.drained {
		return &kamajik8s.APIError{Status: http.StatusTooManyRequests, Message: "Cannot evict pod as it would violate the pod's disruption budget."}
	}
	for k, p := range f.pods {
		if condition(p, "Ready") != "True" || !f.health[k] {
			f.t.Error("took a second voter down")
		}
	}
	if ns != FeatureVault || uid != str(f.pods[i], "metadata", "uid") || i == f.leader {
		f.t.Error("evicted the active voter or another object", name)
	}
	f.pods[i], f.changes = f.pod(i, "new", false), append(f.changes, fmt.Sprint("restart ", i))
	return nil
}
func (f *haRestart) StepDown(_ context.Context, token string) error {
	if token != "evidence" {
		return vault.ErrDenied
	}
	if f.refuse {
		return vault.ErrDenied
	}
	f.changes = append(f.changes, fmt.Sprint("step down ", f.leader))
	f.leader = (f.leader + 1) % 3
	return nil
}
func (f *haRestart) RaftServers(context.Context, string) (s []vault.RaftServer, err error) {
	for i, name := range f.names.haPods() {
		s = append(s, vault.RaftServer{NodeID: name, Voter: true, Leader: i == f.leader})
	}
	return s, nil
}
func (f *haRestart) RaftHealth(context.Context, string) (map[string]bool, error) {
	h := map[string]bool{}
	for i, name := range f.names.haPods() {
		h[name] = f.health[i]
	}
	return h, nil
}
func (f *haRestart) WithVaultEvidence(_ context.Context, _, _ string, use func(string) error) error {
	return use("evidence")
}
func (f *haRestart) WithVaultSnapshot(context.Context, string, string, func(string) error) error {
	return vault.ErrDenied
}
func (f *haRestart) CloseIdleConnections() {}

func (f *haRestart) runtime() vaultEvidenceRuntime {
	return vaultEvidenceRuntime{Client: f, Roles: f, Workload: f}
}

func TestVaultRestartOneVoterAtATime(t *testing.T) {
	in, _, _, _ := haWorkloadFixture(t)
	f := newHARestart(t, in, 0, 1, 2)
	step := func(snapshot bool) (VaultInstallProgress, bool) {
		t.Helper()
		p, err := f.runtime().restartVoter(t.Context(), in, &snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return p, snapshot
	}
	if _, needed := step(true); !needed || len(f.changes) != 0 {
		t.Fatal("changed a voter before the snapshot", f.changes)
	}
	for i := 0; ; i++ {
		p, _ := step(false)
		if p.Phase == vaultRestarted {
			break
		}
		if i > 10 || p.Waiting == "" {
			t.Fatal("does not end", p)
		}
		if strings.Contains(p.Waiting, " restarts on ") { // the new pod is not back: nothing more may change
			for _, health := range [3]bool{false, true} {
				at := len(f.changes)
				if p, _ := step(false); len(f.changes) != at || !strings.Contains(p.Waiting, "No other voter is restarted") {
					t.Fatal("went on", p)
				}
				last := f.index(strings.Fields(p.Waiting)[2])
				f.pods[last], f.health[last] = f.pod(last, "new", !health), health // ready but behind, then the other way round
			}
			f.settle()
		}
	}
	if want := []string{"restart 1", "restart 2", "step down 0", "restart 0"}; !slices.Equal(f.changes, want) {
		t.Fatal(f.changes)
	}

	// A drain that takes a voter after the look at all three gets the only disruption.
	f = newHARestart(t, in, 1)
	f.drained = true
	if p, _ := step(false); p.Phase != vaultRestarting || !strings.Contains(p.Waiting, "another voter is being evicted") || len(f.changes) != 0 {
		t.Fatal("took a second voter down", p, f.changes)
	}
	f.drained = false
	if step(false); !slices.Equal(f.changes, []string{"restart 1"}) {
		t.Fatal("did not go on after the drain", f.changes)
	}
	f.settle()

	// A set that runs the applied chart is left alone, also without a new snapshot.
	f.changes = nil
	if p, needed := step(true); p.Phase != vaultRestarted || needed || len(f.changes) != 0 {
		t.Fatal(p, needed, f.changes)
	}
	f = newHARestart(t, in, 0)
	f.refuse = true
	no := false
	if _, err := f.runtime().restartVoter(t.Context(), in, &no); VaultRefusal(err, nil) == nil || len(f.changes) != 0 {
		t.Fatal("restarted a voter that keeps its role", err, f.changes)
	}
	f = newHARestart(t, in, 0, 1)
	if f.health[2] = false; len(f.changes) != 0 {
		t.Fatal(f.changes)
	}
	if p, _ := step(false); len(f.changes) != 0 || !strings.Contains(p.Waiting, in.vaultNames().pod(2)) {
		t.Fatal("restarted with two healthy voters", p, f.changes)
	}
	voters, err := f.runtime().voters(t.Context(), in)
	if err != nil || len(voters) != 3 {
		t.Fatal(voters, err)
	}
	want := `{"name":"bao-` + in.ID + `-peer-2-2","machine":"machine-2","host":"pve3","leader":false,"ready":true,"voter":true,"healthy":false}`
	if got := string(must(json.Marshal(voters[2]))); got != want {
		t.Error(got)
	}
}

// The record of the chart moves on only when no voter is left on the old one.
func TestVaultChartWaitsForEachVoter(t *testing.T) {
	in, _, _, _ := haWorkloadFixture(t)
	for _, tc := range []struct {
		old        []int
		down, want int
	}{{nil, -1, -1}, {[]int{0, 1, 2}, -1, 0}, {[]int{2}, -1, 2}, {nil, 1, 1}} {
		f, want := newHARestart(t, in, tc.old...), ""
		if tc.want >= 0 {
			want = in.vaultNames().pod(tc.want)
		}
		if tc.down >= 0 {
			f.pods[tc.down] = f.pod(tc.down, "new", false)
		}
		if pod, err := oldVaultPod(t.Context(), in, f); err != nil || pod != want {
			t.Error(tc, pod, err)
		}
	}
}
