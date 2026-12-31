package platformlife

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	installVolume  = "00000000-0000-4000-8000-000000000005"
	installCluster = "00000000-0000-4000-8000-000000000006"
)

// installFixture is a site: the portal's committed records, the seed's Argo CD,
// the platform cluster and the voter in it. Argo CD and the controllers act at
// once on an apply or a delete.
type installFixture struct {
	t         *testing.T
	disk      *diskFixture
	keys      *textcrypt.BlobKeys
	bom       *BOM
	in, sec   []byte // committed
	app       map[string]any
	core      map[string]map[string]any // "plural/name"
	created   []string
	applied   []any  // the bootstrap value of each apply
	mode      string // what is wrong on this site
	lose      string // the checkpoint into this phase is lost
	uids      int
	cluster   string
	roomCalls int
}

func newInstallFixture(t *testing.T, mode string) *installFixture {
	t.Helper()
	f := &installFixture{t: t, disk: newDiskFixture(t), keys: testCertKeys(t), bom: vaultBOM(t), mode: mode, cluster: installCluster}
	in, sec := f.disk.in, &Secrets{ID: f.disk.in.ID}
	o := in.Status.Vault.Onboarding
	o.Phase, o.ClaimUID, o.ClaimVersion, o.ClassUID, o.ClaimGiB = vaultClaimPending, diskPVC, "created-rv", diskClass, 16
	in.Status.Vault = nil
	if err := in.PrepareVaultSeal(f.keys, sec, true); err != nil {
		t.Fatal(err)
	}
	in.Status.Vault.Onboarding = o
	in.Status.Phase, in.Status.StoreBootstrapDone = PhaseReady, true
	in.Spec.Vault.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}
	f.commit(in, sec)
	f.core = map[string]map[string]any{"persistentvolumeclaims/raft-bao-" + in.ID + "-0": f.disk.pvc}
	return f
}

func (f *installFixture) commit(in *Installation, sec *Secrets) {
	f.in, f.sec = must(json.Marshal(in)), must(json.Marshal(sec))
}

func (f *installFixture) load() (*Installation, *Secrets) {
	f.t.Helper()
	in, sec := new(Installation), new(Secrets)
	if json.Unmarshal(f.in, in) != nil || json.Unmarshal(f.sec, sec) != nil {
		f.t.Fatal("unreadable records")
	}
	return in, sec
}

// call is one operator request on a portal that remembers nothing.
func (f *installFixture) call() (VaultInstallProgress, error) {
	in, sec := f.load()
	v := &vaultInstall{in: in, sec: sec, bom: f.bom.For(in.Spec), keys: f.keys, seed: f, wl: f,
		es: &externalservice.ExternalService{Config: map[string]any{"provider": "proxmox", "region": "az1", "regions": map[string]any{"az1": map[string]any{}}}},
		room: func(context.Context) error {
			if f.roomCalls++; f.mode == "no room" {
				return VaultInstallStop("no room")
			}
			return nil
		},
		dial: func(_, _, _ []byte) (vaultVoter, error) { return f, nil },
		save: func(_ context.Context, next VaultOnboarding, set pgdoc.M) error {
			if f.lose == next.Phase {
				f.lose = ""
				return ErrVaultPreserved
			}
			saved, _ := f.load()
			if saved.Status.Vault.Onboarding != in.Status.Vault.Onboarding {
				f.t.Fatal("checkpoint from another phase")
			}
			saved.Status.Vault.Onboarding = next
			if w, ok := set["status.vault.workload"].(VaultWorkload); ok {
				saved.Status.Vault.Workload = w
			}
			if c, ok := set["status.components"].([]ComponentStatus); ok {
				saved.Status.Components = c
			}
			f.commit(saved, sec)
			return nil
		}}
	return v.run(f.t.Context())
}

func (f *installFixture) uid() string {
	f.uids++
	return fmt.Sprintf("30000000-0000-4000-8000-%012d", f.uids)
}

func (f *installFixture) GetNamespace(context.Context, string) (map[string]any, error) {
	return f.disk.ns, nil
}
func (f *installFixture) GetCore(_ context.Context, plural, _, name string) (map[string]any, error) {
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) GetClusterScoped(_ context.Context, _, _, plural, name string) (map[string]any, error) {
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) GetCR(_ context.Context, _, _, plural, _, name string) (map[string]any, error) {
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) DryRunCreatePod(context.Context, string, map[string]any) error {
	if f.mode == "admission" {
		return &kamajik8s.APIError{Status: http.StatusForbidden, Message: "policy says no"}
	}
	return nil
}
func (f *installFixture) CreateCoreUID(_ context.Context, plural string, obj map[string]any) (string, error) {
	key := plural + "/" + str(obj, "metadata", "name")
	if f.core[key] != nil {
		return "", errors.New("exists")
	}
	live := maps.Clone(obj)
	live["metadata"] = maps.Clone(obj["metadata"].(map[string]any))
	live["metadata"].(map[string]any)["uid"] = f.uid()
	f.core[key], f.created = live, append(f.created, key)
	if len(f.created) == 1 && f.mode == "lost create" {
		return "", errors.New("connection reset")
	}
	return str(live, "metadata", "uid"), nil
}
func (f *installFixture) DeleteCoreUID(_ context.Context, plural, _, name, uid string) error {
	key := plural + "/" + name
	if str(f.core[key], "metadata", "uid") != uid {
		return errors.New("precondition")
	}
	delete(f.core, key)
	if plural == "pods" {
		if f.unfinished() {
			f.t.Error("restarted the voter before its first start had ended")
		}
		f.pod()
		if f.mode == "new cluster after restart" {
			f.cluster = diskOp
		}
	}
	return nil
}
func (f *installFixture) GetApplication(context.Context, string, string) (map[string]any, error) {
	if f.mode == "foreign application" {
		return map[string]any{}, nil
	}
	return f.app, nil
}
func (f *installFixture) ApplyApplication(_ context.Context, app map[string]any) error {
	values := dig(app, "spec", "source", "helm", "valuesObject")
	bootstrap := dig(values, "bootstrap")
	if bootstrap != true && f.unfinished() {
		f.t.Error("took the first-start file away before the first start had ended")
	}
	f.app, f.applied = app, append(f.applied, bootstrap)
	name := "bao-" + f.disk.in.ID
	volumes := []any{map[string]any{"name": "seal"}}
	if bootstrap == true {
		volumes = append(volumes, map[string]any{"name": "bootstrap"})
	}
	f.core["statefulsets/"+name] = map[string]any{"metadata": map[string]any{"generation": 1.0}, "status": map[string]any{"observedGeneration": 1.0},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": volumes}}}}
	if f.core["pods/"+name+"-0"] != nil {
		return nil // OnDelete
	}
	f.pod()
	f.bind()
	return nil
}

func (f *installFixture) pod() {
	name := "bao-" + f.disk.in.ID
	f.core["pods/"+name+"-0"] = map[string]any{"metadata": map[string]any{"uid": f.uid()}, "spec": dig(f.core["statefulsets/"+name], "spec", "template", "spec"),
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
}

func (f *installFixture) bind() {
	pvc, name := f.disk.pvc, "pvc-"+diskPVC
	meta, handle := pvc["metadata"].(map[string]any), "az1/pve1/local-lvm/vm-9999-"+name
	meta["resourceVersion"] = "bound-rv"
	meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "node-1"
	pvc["spec"].(map[string]any)["volumeName"] = name
	pvc["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": "16Gi"}}
	if f.mode == "other handle" {
		handle = "az1/pve1/local-lvm/vm-100-disk-0"
	}
	pv := boundStorePV(meta, name, installVolume, handle, "16Gi")
	pv["kind"], pv["apiVersion"] = "PersistentVolume", "v1"
	switch f.mode {
	case "other claimRef":
		dig(pv, "spec", "claimRef").(map[string]any)["uid"] = diskClass
	case "replaced claim":
		meta["uid"] = diskClass
	}
	f.core["persistentvolumes/"+name] = pv
}

func (f *installFixture) ActiveCluster(context.Context) (string, error) {
	switch f.mode {
	case "no answer":
		return "", vault.ErrUnavailable
	case "other server":
		return "", vault.ErrIdentity
	}
	return f.cluster, nil
}
func (f *installFixture) VerifyActive(_ context.Context, id string) error {
	if id != f.cluster {
		return vault.ErrIdentity
	}
	return nil
}
func (f *installFixture) WithProvisioner(_ context.Context, role, secret string, use func(string) error) error {
	in, sec := f.load()
	var m vaultBootstrap
	if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
		return err
	}
	if f.mode == "old disk" || role != m.Roles.Provisioner.RoleID || secret != m.Roles.Provisioner.SecretID {
		return vault.ErrInvalid // OpenBao answers 400 to an unknown role
	}
	return use("token")
}

// unfinished: the voter answers, but its first start has not written the control data.
func (f *installFixture) unfinished() bool {
	return f.mode == "no evidence login" || f.mode == "no control data"
}
func (f *installFixture) WithVaultEvidence(_ context.Context, role, secret string, use func(string) error) error {
	in, sec := f.load()
	var m vaultBootstrap
	if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
		return err
	}
	if f.mode == "no evidence login" || role != m.Roles.Evidence.RoleID || secret != m.Roles.Evidence.SecretID {
		return vault.ErrInvalid
	}
	return use("evidence")
}
func (f *installFixture) CaptureRecoveryControl(_ context.Context, token string, last vault.RecoveryControl) (vault.RecoveryControl, error) {
	switch {
	case token != "evidence" || last != (vault.RecoveryControl{}):
		return vault.RecoveryControl{}, vault.ErrDenied
	case f.mode == "no control data":
		return vault.RecoveryControl{}, vault.ErrNotFound
	case f.mode == "other control data":
		return vault.RecoveryControl{}, vault.ErrIdentity
	}
	return vault.RecoveryControl{Version: 1, Ciphertext: "vault:v1:fixture"}, nil
}
func (f *installFixture) CloseIdleConnections() {}

func TestVaultInstallReachesRunning(t *testing.T) {
	for _, lose := range []string{"", vaultStarting, vaultVerifying, vaultRemovingBootstrap, vaultRunning, "lost create"} {
		t.Run("lost "+lose, func(t *testing.T) {
			f := newInstallFixture(t, lose)
			f.lose = lose
			var material VaultSeal
			lost, p, err := 0, VaultInstallProgress{}, error(nil)
			for range 8 {
				if p, err = f.call(); err != nil {
					lost++
				}
				_, sec := f.load()
				if material.Bootstrap == (vaultCredentialBlob{}) {
					material = *sec.Vault
				}
				if *sec.Vault != material {
					t.Fatal("made new keys")
				}
				if p.Phase == vaultRunning && err == nil {
					break
				}
			}
			if err != nil || p != (VaultInstallProgress{Phase: vaultRunning}) {
				t.Fatal("did not reach running", p, err)
			}
			if want := map[bool]int{true: 1}[slices.Contains([]string{vaultStarting, vaultVerifying, vaultRemovingBootstrap, vaultRunning}, lose)]; lost != want {
				t.Fatal("unexpected refusals", lost)
			}
			in, sec := f.load()
			w := in.Status.Vault.Workload
			if in.recordedVault() == nil || w.ClusterID != installCluster || w.ClaimUID != diskPVC || w.VolumeUID != installVolume || w.NamespaceUID != diskNS {
				t.Fatalf("incomplete workload %+v", w)
			}
			if i := slices.IndexFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }); i < 0 || !in.Status.Components[i].Managed || in.Status.Components[i].AppliedAt == nil || in.Status.Components[i].Digest != f.bom.Feature(FeatureVault).Chart.Digest {
				t.Fatal("component not recorded")
			}
			name := "secrets/bao-" + in.ID
			slices.Sort(f.created)
			if want := []string{name + "-bootstrap", name + "-edge-tls", name + "-seal-" + in.Status.Vault.SealID, name + "-tls"}; !slices.Equal(f.created, want) {
				t.Fatal("unexpected creates", f.created)
			}
			if f.core[name+"-bootstrap"] != nil || mountsBootstrap(f.core["pods/bao-"+in.ID+"-0"]) || f.applied[0] != true || f.applied[len(f.applied)-1] != false {
				t.Fatal("first-start file left", f.applied)
			}
			// What enrolls next opens the runtime with the same identities.
			var m vaultBootstrap
			if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
				t.Fatal(err)
			}
			if err := in.enrollVaultProvisioner(f.keys, sec, vaultTLSIdentity{m.ServerCA.Cert, m.Client.Cert, m.Client.Key}, m.Roles.Provisioner); err != nil {
				t.Fatal("recorded workload does not enroll", err)
			}
			if spec := string(must(json.Marshal(f.app))); strings.Contains(spec, m.Roles.Provisioner.SecretID) || strings.Contains(spec, "PRIVATE KEY") {
				t.Fatal("key in the Argo CD application")
			}
			if _, err := nativeApplication(in, f.bom, f.app); err != nil {
				t.Fatal("the edge cannot enroll on the application this left")
			}
			applied := len(f.applied)
			if p, err := f.call(); err != nil || p.Phase != vaultRunning || len(f.applied) != applied {
				t.Fatal("a finished install changed something", p, err)
			}
		})
	}
}

func TestVaultInstallStops(t *testing.T) {
	for mode, phase := range map[string]string{
		"no room": vaultClaimPending, "admission": vaultClaimPending, "foreign application": vaultClaimPending, "other namespace": vaultClaimPending,
		"foreign secret": vaultStarting,
		"other handle":   vaultVerifying, "other claimRef": vaultVerifying, "replaced claim": vaultVerifying, "old disk": vaultVerifying, "other server": vaultVerifying, "other control data": vaultVerifying,
		"new cluster after restart": vaultRemovingBootstrap,
	} {
		t.Run(mode, func(t *testing.T) {
			f := newInstallFixture(t, mode)
			switch mode {
			case "other namespace":
				f.disk.ns["metadata"].(map[string]any)["uid"] = diskClass
			case "foreign secret":
				f.core["secrets/bao-"+f.disk.in.ID+"-tls"] = map[string]any{"type": "Opaque", "metadata": map[string]any{"uid": f.uid()}, "data": map[string]any{"tls.crt": "eA=="}}
			}
			var err error
			for range 4 {
				if _, err = f.call(); err != nil {
					break
				}
			}
			var stop VaultInstallStop
			in, _ := f.load()
			if !errors.As(err, &stop) || in.Status.Vault.Onboarding.Phase != phase {
				t.Fatal("did not stop there", in.Status.Vault.Onboarding.Phase, err)
			}
			if recorded := in.Status.Vault.Workload != (VaultWorkload{}); recorded != (phase == vaultRemovingBootstrap) {
				t.Fatal("wrong workload record")
			}
			if slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }) {
				t.Fatal("unproven component recorded")
			}
			if phase == vaultClaimPending && (len(f.created) != 0 || len(f.applied) != 0) {
				t.Fatal("left something behind", f.created)
			}
		})
	}
	f := newInstallFixture(t, "no answer")
	if p, err := f.call(); err != nil || p.Phase != vaultVerifying || !strings.Contains(p.Waiting, "private address") {
		t.Fatal("a voter that starts is not a refusal", p, err)
	}
	in, sec := f.load()
	in.Status.Vault.Onboarding.Phase = vaultClaimIntent
	f.commit(in, sec)
	if _, err := f.call(); err == nil {
		t.Fatal("went on from an uncertain claim")
	}
}

// A restart during the first start leaves a disk that OpenBao never opens again.
func TestVaultInstallWaitsForTheWholeFirstStart(t *testing.T) {
	f := newInstallFixture(t, "")
	for _, f.mode = range []string{"no evidence login", "no control data"} {
		for range 2 {
			p, err := f.call()
			if in, _ := f.load(); err != nil || p.Phase != vaultVerifying || !strings.Contains(p.Waiting, "control data") || in.Status.Vault.Onboarding.Phase != vaultVerifying || in.Status.Vault.Workload != (VaultWorkload{}) {
				t.Fatal("did not wait with nothing recorded", f.mode, p, err)
			}
		}
	}
	f.mode = ""
	if p, err := f.call(); err != nil || p.Phase != vaultRemovingBootstrap {
		t.Fatal("did not restart after the last request", p, err)
	}
	if p, err := f.call(); err != nil || p.Phase != vaultRunning {
		t.Fatal("did not go on after the last request", p, err)
	}
}

// Keys that an earlier build stored have no recovery login.
func TestVaultInstallRefusesKeysOfAnEarlierBuild(t *testing.T) {
	for _, phase := range []string{vaultStarting, vaultVerifying, vaultRemovingBootstrap} {
		f := newInstallFixture(t, "")
		in, sec := f.load()
		m, err := in.prepareVaultBootstrap(f.keys, sec, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		m.Roles.Recovery = vaultAppRole{}
		if sec.Vault.Bootstrap, err = in.sealVaultCredential(f.keys, vaultBootstrapPurpose, m); err != nil {
			t.Fatal(err)
		}
		in.Status.Vault.Onboarding.Phase = phase
		f.commit(in, sec)
		var stop VaultInstallStop
		if p, err := f.call(); !errors.As(err, &stop) || !strings.Contains(err.Error(), "recovery login") || p.Phase != phase {
			t.Error("no clear refusal", phase, p, err)
		}
		if len(f.created) != 0 || len(f.applied) != 0 {
			t.Error("created something first", phase, f.created, f.applied)
		}
	}
}

func TestVaultRaftMemberRoom(t *testing.T) {
	node := func(name string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "labels": map[string]any{GroupLabel: GroupSystem}},
			"status": map[string]any{"allocatable": map[string]any{"cpu": "2", "memory": "4Gi"}, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	}
	pod := func(node, cpu, memory, phase string) map[string]any {
		return map[string]any{"spec": map[string]any{"nodeName": node, "containers": []any{map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": cpu, "memory": memory}}}}}, "status": map[string]any{"phase": phase}}
	}
	v := &VaultSpec{Enabled: true}
	nodes := []map[string]any{node("a"), node("b")}
	full := []map[string]any{pod("a", "1500m", "1Gi", "Running"), pod("b", "100m", "3Gi", "Running")}
	if got := raftMemberProblem(v, nodes, full); !strings.Contains(got, "a has 500m and 3072 MiB, b has 1900m and 1024 MiB") {
		t.Error("no machine has both", got)
	}
	full[0]["status"] = map[string]any{"phase": "Succeeded"}
	if got := raftMemberProblem(v, nodes, full); got != "" {
		t.Error("counted a finished pod", got)
	}
	nodes[0]["spec"] = map[string]any{"unschedulable": true}
	if raftMemberProblem(v, nodes, full) == "" || raftMemberProblem(v, nodes[:1], nil) == "" {
		t.Error("used a cordoned machine")
	}
}
