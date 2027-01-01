package platformlife

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	voters    int    // that Argo CD has rendered
	placed    string // the claim whose disk is being made
	saved     []VaultStatus
	lose      string // the checkpoint into this phase is lost
	uids      int
	cluster   string
	roomCalls int
	made      vaultBootstrap // the set as it was first committed
	// what the enrollment leaves outside the installation's records
	users                  S3Key // the writer the store knows; the bucket is there with it
	journal                VaultEvidenceMaterial
	logins, buckets, heads int
	logs                   bytes.Buffer
}

// crash is a portal that dies once, right after the named work was done.
func (f *installFixture) crash(after string) error {
	if f.mode == "crash after "+after {
		f.mode = ""
		return errors.New("private diagnostic")
	}
	return nil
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
	v := &vaultInstall{in: in, sec: sec, bom: f.bom.For(in.Spec), keys: f.keys, seed: f, wl: f, log: slog.New(slog.NewTextHandler(&f.logs, nil)),
		es: &externalservice.ExternalService{Config: map[string]any{"provider": "proxmox", "region": "az1", "regions": map[string]any{"az1": map[string]any{}}}},
		room: func(context.Context) error {
			if f.roomCalls++; f.mode == "no room" {
				return VaultInstallStop("no room")
			}
			return nil
		},
		dial: func(_, _, _ []byte) (vaultVoter, error) { return f, nil },
		usersFree: func(_ context.Context, m vaultBootstrap) error {
			if f.mode == "foreign store user" {
				return VaultInstallStop("already has the user " + m.Writer.AccessKey)
			}
			return f.crash("reading the store")
		},
		login: func(_ context.Context, m vaultTLSIdentity, role vaultAppRole) error {
			saved, stored := f.load()
			if err := saved.enrollVaultProvisioner(f.keys, stored, m, role); err != nil {
				return err
			}
			f.logins++
			f.commit(saved, stored)
			*sec = *stored
			return f.crash("login")
		},
		bucket: func(_ context.Context, m vaultBootstrap) error {
			if f.users != (S3Key{}) && f.users != m.Writer {
				f.t.Fatal("other store keys on a retry")
			}
			f.users = m.Writer
			f.buckets++
			return f.crash("bucket")
		},
		anchored: func(context.Context) bool { return f.mode != "no anchor" },
		genesis: func(_ context.Context, m VaultEvidenceMaterial) error {
			_, stored := f.load()
			if stored.Vault.RuntimeTLS == (vaultCredentialBlob{}) || f.users != m.Writer || !m.valid() {
				f.t.Fatal("journal before the login and the bucket")
			}
			if f.heads == 0 {
				f.heads, f.journal = 1, m
			}
			if f.journal != m {
				f.t.Fatal("other evidence logins on a retry")
			}
			return f.crash("genesis")
		},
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
			f.saved = append(f.saved, *saved.Status.Vault)
			if open := saved.vaultHeld() == nil; open != slices.Contains([]string{vaultRunning, vaultEnrolling, vaultAwaitingCustody}, next.Phase) {
				f.t.Error("settings and runs open at", next.Phase, open)
			}
			if next.Phase == vaultStarting {
				return saved.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &f.made)
			}
			return nil
		}}
	return v.run(f.t.Context())
}

// until sends the same request again up to the phase; each restart takes one more.
func (f *installFixture) until(phase string) VaultInstallProgress {
	f.t.Helper()
	for range 12 { // three voters need more
		p, err := f.call()
		if err != nil {
			f.t.Fatal(p, err)
		}
		if p.Phase == phase {
			return p
		}
	}
	f.t.Fatal("did not reach", phase)
	return VaultInstallProgress{}
}

func (f *installFixture) uid() string {
	f.uids++
	return fmt.Sprintf("30000000-0000-4000-8000-%012d", f.uids)
}

func (f *installFixture) GetNamespace(context.Context, string) (map[string]any, error) {
	return f.disk.ns, nil
}
func (f *installFixture) GetCore(_ context.Context, plural, _, name string) (map[string]any, error) {
	f.provision(name)
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) GetClusterScoped(_ context.Context, _, _, plural, name string) (map[string]any, error) {
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) GetCR(_ context.Context, _, _, plural, _, name string) (map[string]any, error) {
	return f.core[plural+"/"+name], nil
}
func (f *installFixture) MergePatchCR(_ context.Context, _, _, plural, _, name string, _ map[string]any) (map[string]any, error) {
	f.t.Error("changed the template of", plural, name)
	return nil, vault.ErrUnavailable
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
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": volumes, "nodeName": "machine-0"}}}}
	f.peers(dig(values, "haStage"))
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
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": "2026-01-02T03:04:05Z"}}}}
}

func (f *installFixture) bind() { f.bindTo(f.disk.pvc, installVolume, "pve1") }

func (f *installFixture) bindTo(pvc map[string]any, volume, host string) {
	name := "pvc-" + str(pvc, "metadata", "uid")
	meta, handle := pvc["metadata"].(map[string]any), "az1/"+host+"/local-lvm/vm-9999-"+name
	meta["resourceVersion"] = "bound-rv"
	meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "node-1"
	pvc["spec"].(map[string]any)["volumeName"] = name
	pvc["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": "16Gi"}}
	if f.mode == "other handle" {
		handle = "az1/pve1/local-lvm/vm-100-disk-0"
	}
	pv := boundStorePV(meta, name, volume, handle, "16Gi")
	pv["kind"], pv["apiVersion"], pv["spec"].(map[string]any)["nodeAffinity"] = "PersistentVolume", "v1", storeAffinity(host)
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

func TestVaultInstallReachesCustody(t *testing.T) {
	phases := []string{vaultStarting, vaultVerifying, vaultRemovingBootstrap, vaultRunning, vaultEnrolling, vaultAwaitingCustody}
	for _, lose := range append([]string{"", "lost create", "crash after reading the store", "crash after login", "crash after bucket", "crash after genesis"}, phases...) {
		t.Run("lost "+lose, func(t *testing.T) {
			f := newInstallFixture(t, lose)
			f.lose = lose
			var material VaultSeal
			lost, p, err := 0, VaultInstallProgress{}, error(nil)
			for range 8 {
				if p, err = f.call(); err != nil {
					lost++
				}
				in, sec := f.load()
				if material.Bootstrap == (vaultCredentialBlob{}) {
					material = *sec.Vault
				}
				if in.Status.Vault.Onboarding.Phase != vaultAwaitingCustody && sec.Vault.Bootstrap != material.Bootstrap {
					t.Fatal("made new keys")
				}
				if p.Phase == vaultAwaitingCustody && err == nil {
					break
				}
			}
			if err != nil || p != (VaultInstallProgress{Phase: vaultAwaitingCustody}) {
				t.Fatal("did not reach the custody", p, err)
			}
			if want := map[bool]int{true: 1}[slices.Contains(phases, lose) || strings.HasPrefix(lose, "crash")]; lost != want {
				t.Fatal("unexpected refusals", lost)
			}
			// The operator reads a fixed text, so the log must say which step failed and why.
			if step, ok := strings.CutPrefix(lose, "crash after "); ok && step != "reading the store" {
				if logs := f.logs.String(); !strings.Contains(logs, "step="+step+" ") || !strings.Contains(logs, "private diagnostic") || !strings.Contains(logs, f.disk.in.ID) {
					t.Fatal("cause not logged:", logs)
				}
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
			// One login, one set of store keys and one first record, whatever was lost.
			var identity vaultTLSIdentity
			var login vaultAppRole
			if in.openVaultCredential(f.keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &identity) != nil || !identity.matches(w, time.Now()) || in.openVaultCredential(f.keys, vaultLoginPurpose, sec.Vault.Provisioner, &login) != nil {
				t.Fatal("the login does not open the recorded workload")
			}
			if f.logins != 1 || f.heads != 1 || f.buckets < 1 || login != f.made.Roles.Provisioner || f.users != f.made.Writer || f.journal.EvidenceSecretID != f.made.Roles.Evidence.SecretID || f.journal.SnapshotSecretID != f.made.Roles.Snapshot.SecretID || f.journal.Reader != f.made.Reader {
				t.Fatal("not enrolled once from the sealed set", f.logins, f.buckets, f.heads)
			}
			// What stays is for the recovery kit and for new certificates.
			var kept vaultBootstrap
			if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &kept); err != nil {
				t.Fatal(err)
			}
			if kept.Roles.BreakGlass != f.made.Roles.BreakGlass || kept.Roles.Provisioner != (vaultAppRole{}) || kept.Roles.Evidence != (vaultAppRole{}) || kept.Roles.Snapshot != (vaultAppRole{}) || kept.Writer != (S3Key{}) || kept.Reader != (S3Key{}) || kept.Client.Key != nil || kept.Server.Key != nil {
				t.Fatal("wrong bootstrap material left")
			}
			if spec := string(must(json.Marshal(f.app))); strings.Contains(spec, login.SecretID) || strings.Contains(spec, "PRIVATE KEY") {
				t.Fatal("key in the Argo CD application")
			}
			if _, err := nativeApplication(in, f.bom, f.app, ""); err != nil {
				t.Fatal("the edge cannot enroll on the application this left")
			}
			before, applied := [2]string{string(f.in), string(f.sec)}, len(f.applied)
			if p, err := f.call(); err != nil || p.Phase != vaultAwaitingCustody || len(f.applied) != applied || before != [2]string{string(f.in), string(f.sec)} {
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
		"foreign store user":        vaultRunning, "other stored login": vaultEnrolling,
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
			if mode == "other stored login" {
				f.mode = "no anchor"
				f.until(vaultEnrolling)
				in, sec := f.load()
				sec.Vault.Provisioner = must(in.sealVaultCredential(f.keys, vaultLoginPurpose, vaultAppRole{RoleID: diskNS, SecretID: diskOp}))
				f.commit(in, sec)
			}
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
			enrolls := phase == vaultRunning || phase == vaultEnrolling
			if recorded := in.Status.Vault.Workload != (VaultWorkload{}); recorded != (enrolls || phase == vaultRemovingBootstrap) {
				t.Fatal("wrong workload record")
			}
			if f.heads != 0 || phase == vaultRunning && (f.logins != 0 || f.buckets != 0) {
				t.Fatal("enrolled in spite of the stop")
			}
			if !enrolls && slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }) {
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
	// The operator makes the continuity scope, for which he needs the cluster ID.
	f = newInstallFixture(t, "no anchor")
	if p := f.until(vaultEnrolling); !strings.Contains(p.Waiting, installCluster) || f.heads != 0 {
		t.Fatal("did not wait for the continuity scope", p)
	}
	f.mode = ""
	if p, err := f.call(); err != nil || p.Phase != vaultAwaitingCustody || f.logins != 1 {
		t.Fatal("did not go on with the scope", p, err)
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
	if p, err := f.call(); err != nil || p.Phase != vaultAwaitingCustody {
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
	if got := raftMemberProblem(v, nodes, full); !strings.Contains(got, "a has 500m and 3072 MiB (100m and 0 MiB missing), b has 1900m and 1024 MiB (0m and 256 MiB missing). 110m of CPU and 256 MiB of memory must also stay free") {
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

	// The border: a voter with its edge (600m, 1280 MiB) and a pod of an update (110m, 256 MiB).
	one := []map[string]any{node("a")}
	if got := raftMemberProblem(v, one, []map[string]any{pod("a", "1290m", "2560Mi", "Running")}); got != "" {
		t.Error("exact room", got)
	}
	for _, c := range [][3]string{{"1291m", "2560Mi", "a has 709m and 1536 MiB (1m and 0 MiB missing)"}, {"1290m", "2561Mi", "a has 710m and 1535 MiB (0m and 1 MiB missing)"}, {"1400m", "1Gi", "(110m and 0 MiB missing)"}} {
		if got := raftMemberProblem(v, one, []map[string]any{pod("a", c[0], c[1], "Running")}); !strings.Contains(got, c[2]) || !strings.Contains(got, "must also stay free") {
			t.Error(c, got)
		}
	}
	// The room may be on another machine, also on one too small for a voter.
	for _, other := range []string{"1890m", "1000m"} {
		if got := raftMemberProblem(v, []map[string]any{node("a"), node("b")}, []map[string]any{pod("a", "1400m", "1Gi", "Running"), pod("b", other, "1Gi", "Running")}); got != "" {
			t.Error("room on the other machine", other, got)
		}
	}
}
