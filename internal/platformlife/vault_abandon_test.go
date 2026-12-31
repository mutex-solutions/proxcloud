package platformlife

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// abandonFixture is the site of installFixture with what a removal reads and
// deletes. A deleted namespace, then its volume, go one call later each.
type abandonFixture struct {
	*installFixture
	order    []string
	diskNode string
	listErr  bool
}

func (f *abandonFixture) GetApplication(context.Context, string, string) (map[string]any, error) {
	if f.app == nil {
		return nil, nil
	}
	app := maps.Clone(f.app)
	app["metadata"] = maps.Clone(app["metadata"].(map[string]any))
	app["metadata"].(map[string]any)["uid"] = "app-uid"
	return app, nil
}
func (f *abandonFixture) DeleteApplicationUID(_ context.Context, _, name, uid string) error {
	if name != "pc-platform-vault" || uid != "app-uid" {
		f.t.Fatal("deleted another application", name, uid)
	}
	f.app, f.order = nil, append(f.order, "application")
	return nil
}
func (f *abandonFixture) GetNamespace(context.Context, string) (map[string]any, error) {
	return f.disk.ns, nil
}
func (f *abandonFixture) DeleteNamespaceUID(_ context.Context, name, uid string) error {
	if name != FeatureVault || uid != str(f.disk.ns, "metadata", "uid") || f.app != nil {
		f.t.Fatal("deleted the namespace under Argo CD, or another one")
	}
	f.disk.ns["metadata"].(map[string]any)["deletionTimestamp"] = "now"
	f.order = append(f.order, "namespace")
	return nil
}
func (f *abandonFixture) list(plural string) []map[string]any {
	var out []map[string]any
	for key, obj := range f.core {
		if name, ok := strings.CutPrefix(key, plural+"/"); ok {
			obj = maps.Clone(obj)
			obj["metadata"] = maps.Clone(obj["metadata"].(map[string]any))
			obj["metadata"].(map[string]any)["name"] = name
			out = append(out, obj)
		}
	}
	return out
}
func (f *abandonFixture) ReadVolumeInventory(context.Context, [2]string) (*kamajik8s.VolumeInventory, error) {
	if f.listErr {
		return nil, errors.New("page 2 was lost")
	}
	return &kamajik8s.VolumeInventory{Claims: append([]map[string]any{}, f.list("persistentvolumeclaims")...), PVs: append([]map[string]any{}, f.list("persistentvolumes")...)}, nil
}
func (f *abandonFixture) ListSecrets(context.Context, string, string) ([]map[string]any, error) {
	return f.list("secrets"), nil
}
func (f *abandonFixture) ListConfigMaps(context.Context, string, string) ([]map[string]any, error) {
	return f.list("configmaps"), nil
}
func (f *abandonFixture) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return f.list("pods"), nil
}
func (f *abandonFixture) ListServices(context.Context, string) ([]map[string]any, error) {
	return f.list("services"), nil
}
func (f *abandonFixture) ListCRs(_ context.Context, _, _, plural, _, _ string) ([]map[string]any, error) {
	return f.list(plural), nil
}

// settle is what the cluster does between two calls.
func (f *abandonFixture) settle() {
	switch volume := "persistentvolumes/pvc-" + diskPVC; {
	case f.disk.ns != nil && dig(f.disk.ns, "metadata", "deletionTimestamp") != nil:
		pv := f.core[volume]
		f.disk.ns, f.core = nil, map[string]map[string]any{}
		if pv != nil {
			f.core[volume] = pv
		}
	case f.disk.ns == nil && f.core[volume] != nil:
		delete(f.core, volume)
	default:
		f.diskNode = ""
	}
}

func (f *abandonFixture) abandon() (VaultInstallProgress, error) {
	in, sec := f.load()
	return (&vaultAbandon{in: in, sec: sec, seed: f, wl: f,
		disk: func(_ context.Context, volume string) (string, error) {
			if volume != "vm-9999-pvc-"+diskPVC || f.core["persistentvolumes/pvc-"+diskPVC] != nil {
				f.t.Fatal("asked for another disk, or too early", volume)
			}
			return f.diskNode, nil
		},
		users: func(context.Context) error { f.order = append(f.order, "users"); return nil },
		begin: func(context.Context) error {
			in.Status.Vault.Onboarding.Phase = vaultAbandoning
			f.commit(in, sec)
			f.order = append(f.order, "begin")
			return nil
		},
		clear: func(context.Context) error { f.order = append(f.order, "clear"); return nil },
	}).run(f.t.Context())
}

// abandonAt is a site whose onboarding stopped in phase.
func abandonAt(t *testing.T, phase string) *abandonFixture {
	f := &abandonFixture{installFixture: newInstallFixture(t, "")}
	in, sec := f.load()
	o := &in.Status.Vault.Onboarding
	steps := []string{vaultClaimPending, vaultStarting, vaultVerifying, vaultRemovingBootstrap, vaultRunning}
	switch i := slices.Index(steps, phase); {
	case i < 0:
		o.Phase = phase
		if o.ClaimUID, o.ClaimVersion = "", ""; phase != vaultClaimIntent {
			o.ClassUID, o.ClaimGiB, f.core = "", 0, map[string]map[string]any{}
		}
		if phase == vaultNSIntent {
			o.NamespaceUID = ""
		}
		f.commit(in, sec)
	case i > 0:
		if i+1 < len(steps) {
			f.lose = steps[i+1]
		}
		for range 6 {
			f.call()
		}
		// The fixture repeats a lost step: go back to the phase that lost its end.
		if in, sec = f.load(); in.Status.Vault.Onboarding.Phase != phase {
			in.Status.Vault.Onboarding.Phase = phase
			f.commit(in, sec)
		}
	}
	f.core["configmaps/kube-root-ca.crt"] = map[string]any{"metadata": map[string]any{}}
	return f
}

var abandonPhases = []string{vaultNSIntent, vaultNamespaceReady, vaultClaimIntent, vaultClaimPending, vaultStarting, vaultVerifying, vaultRemovingBootstrap, vaultRunning}

func (f *abandonFixture) finish() {
	f.t.Helper()
	for range 6 {
		p, err := f.abandon()
		if err != nil {
			f.t.Fatal(err)
		}
		if p.Phase == VaultAbandoned {
			return
		}
		if p.Phase != vaultAbandoning || p.Waiting == "" {
			f.t.Fatal("neither done nor waiting", p)
		}
		f.settle()
	}
	f.t.Fatal("did not end", f.order)
}

func TestVaultAbandonFromEachPhase(t *testing.T) {
	for _, phase := range abandonPhases {
		t.Run(phase, func(t *testing.T) {
			f := abandonAt(t, phase)
			f.diskNode = "pve1"
			in, _ := f.load()
			f.finish()
			want := []string{"begin"}
			if slices.Index(abandonPhases, phase) >= slices.Index(abandonPhases, vaultStarting) {
				want = append(want, "application")
			}
			want = append(want, "namespace")
			if in.Status.Vault.Workload != (VaultWorkload{}) {
				want = append(want, "users")
			}
			if want = append(want, "clear"); !slices.Equal(f.order, want) {
				t.Fatal(f.order)
			}
			if len(f.core) != 0 || f.disk.ns != nil || f.app != nil {
				t.Fatal("left something", f.core)
			}
		})
		// The create never arrived, or the operator removed the object.
		t.Run(phase+" nothing there", func(t *testing.T) {
			f := abandonAt(t, phase)
			f.app, f.disk.ns, f.core = nil, nil, nil
			f.finish()
			if slices.Contains(f.order, "namespace") {
				t.Fatal(f.order)
			}
		})
	}
}

func TestVaultAbandonStopsAtWhatIsNotOurs(t *testing.T) {
	set := func(obj map[string]any, value any, path ...string) {
		for _, k := range path[:len(path)-1] {
			obj = obj[k].(map[string]any)
		}
		obj[path[len(path)-1]] = value
	}
	object := map[string]any{"metadata": map[string]any{"uid": "x"}}
	for name, tc := range map[string]struct {
		phase  string
		change func(*abandonFixture)
	}{
		"replaced namespace": {vaultRunning, func(f *abandonFixture) { set(f.disk.ns, diskClass, "metadata", "uid") }},
		"namespace of another try": {vaultNSIntent, func(f *abandonFixture) {
			set(f.disk.ns, diskClass, "metadata", "labels", "proxcloud.io/vault-operation")
		}},
		"claim before the intent": {vaultNamespaceReady, func(f *abandonFixture) {
			f.core["persistentvolumeclaims/raft-bao-"+f.disk.in.ID+"-0"] = f.disk.pvc
		}},
		"claim in an unanswered namespace": {vaultNSIntent, func(f *abandonFixture) {
			f.core["persistentvolumeclaims/raft-bao-"+f.disk.in.ID+"-0"] = f.disk.pvc
		}},
		"unanswered claim with a node": {vaultClaimIntent, func(f *abandonFixture) {
			set(f.disk.pvc, "n", "metadata", "annotations", "volume.kubernetes.io/selected-node")
		}},
		"unanswered claim that is bound": {vaultClaimIntent, func(f *abandonFixture) { f.bind() }},
		"unanswered claim of another try": {vaultClaimIntent, func(f *abandonFixture) {
			set(f.disk.pvc, diskClass, "metadata", "annotations", "proxcloud.io/vault-operation")
		}},
		"replaced claim": {vaultVerifying, func(f *abandonFixture) { set(f.disk.pvc, diskClass, "metadata", "uid") }},
		"second claim": {vaultRunning, func(f *abandonFixture) {
			f.core["persistentvolumeclaims/data"] = map[string]any{"metadata": map[string]any{"uid": "x", "namespace": FeatureVault}}
		}},
		"claim on another volume": {vaultVerifying, func(f *abandonFixture) { set(f.disk.pvc, "old-disk", "spec", "volumeName") }},
		"other disk": {vaultVerifying, func(f *abandonFixture) {
			set(f.core["persistentvolumes/pvc-"+diskPVC], "az1/pve1/local-lvm/vm-100-disk-0", "spec", "csi", "volumeHandle")
		}},
		"released volume of the namespace": {vaultRunning, func(f *abandonFixture) {
			f.core["persistentvolumes/old"] = map[string]any{"metadata": map[string]any{}, "spec": map[string]any{"claimRef": map[string]any{"namespace": FeatureVault, "uid": "x"}}}
		}},
		"unlabelled Secret":           {vaultRunning, func(f *abandonFixture) { f.core["secrets/bao-"+f.disk.in.ID+"-mine"] = object }},
		"other ConfigMap":             {vaultRunning, func(f *abandonFixture) { f.core["configmaps/notes"] = object }},
		"other pod":                   {vaultRunning, func(f *abandonFixture) { f.core["pods/debug"] = object }},
		"other Service":               {vaultRunning, func(f *abandonFixture) { f.core["services/web"] = object }},
		"other StatefulSet":           {vaultRunning, func(f *abandonFixture) { f.core["statefulsets/db"] = object }},
		"other Deployment":            {vaultRunning, func(f *abandonFixture) { f.core["deployments/web"] = object }},
		"pod before the voter":        {vaultClaimPending, func(f *abandonFixture) { f.core["pods/bao-"+f.disk.in.ID+"-0"] = object }},
		"application before the keys": {vaultClaimPending, func(f *abandonFixture) { f.app = map[string]any{"metadata": map[string]any{}} }},
		"foreign application": {vaultRunning, func(f *abandonFixture) {
			set(f.app, "pi-ffffffff", "metadata", "labels", "proxcloud.io/platform-installation")
		}},
		"incomplete inventory": {vaultRunning, func(f *abandonFixture) { f.listErr = true }},
	} {
		t.Run(name, func(t *testing.T) {
			f := abandonAt(t, tc.phase)
			tc.change(f)
			before := string(f.in)
			p, err := f.abandon()
			var stop VaultInstallStop
			if !errors.As(err, &stop) || p.Phase != tc.phase || len(f.order) != 0 || string(f.in) != before {
				t.Fatal("went on", p, err, f.order)
			}
		})
	}
}

func TestVaultAbandonClosesTheWorkload(t *testing.T) {
	in, sec := abandonAt(t, vaultRunning).load()
	if in.recordedVault() == nil {
		t.Fatal("fixture has no workload")
	}
	in.Status.Vault.Onboarding.Phase = vaultAbandoning
	if in.recordedVault() != nil {
		t.Fatal("a Vault that is being removed can still be published")
	}
	if p, err := (&vaultInstall{in: in, sec: sec}).run(t.Context()); err == nil {
		t.Fatal("a removal went on as an install", p)
	}
}

func TestVaultAbandonRemovesBackupUsers(t *testing.T) {
	in, _ := vaultSealFixture(t)
	in.Status.StoreBootstrapDone = true
	in.Status.Vault = &VaultStatus{SealID: "generation-1"}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	var users []string
	remove := func(_ context.Context, cfg client.ObjectStoreConfig, user string) error {
		if cfg.AdminAccessKey != "root" || cfg.AdminSecretKey != "root-secret" || !strings.HasSuffix(cfg.AdminURL, ":9444") {
			t.Error("wrong store")
		}
		users = append(users, user)
		return nil
	}
	root := S3Key{AccessKey: "root", SecretKey: "root-secret"}
	if err := in.removeVaultBackupUsers(t.Context(), root, remove); err != nil || !slices.Equal(users, []string{"pc-vault-write-" + in.ID, "pc-vault-read-" + in.ID}) {
		t.Fatal(users, err)
	}
	if in.removeVaultBackupUsers(t.Context(), root, func(context.Context, client.ObjectStoreConfig, string) error { return errors.New("down") }) == nil {
		t.Fatal("a user that stays was taken for removed")
	}
}
