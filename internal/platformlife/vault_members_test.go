package platformlife

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func memberUID(kind, i int) string { return fmt.Sprintf("40000000-0000-4000-8000-%011x%d", kind, i) }

func threeHosts(in *Installation) {
	g := in.group(GroupSystem)
	g.Count, g.Nodes = 3, []string{"pve1", "pve2", "pve3"}
	in.Spec.Vault.Replicas = 3
}

// haWorkloadFixture turns the one-voter fixture into a complete three-voter one.
func haWorkloadFixture(t *testing.T) (*Installation, *Secrets, *textcrypt.BlobKeys, vaultInventory) {
	t.Helper()
	in, sec, keys, inv := vaultWorkloadFixture(t)
	old, single := in.vaultNames(), in.Status.Vault.Workload
	threeHosts(in)
	in.Status.Vault.Onboarding.Replicas = 3
	w := &in.Status.Vault.Workload
	w.HAStage, w.VolumeHandle = vaultStageThree, "site/pve1/local/fixture"
	names := in.vaultNames()
	clone := func(o map[string]any) (c map[string]any) {
		if json.Unmarshal(must(json.Marshal(o)), &c) != nil {
			t.Fatal("clone")
		}
		return c
	}
	pvc, pv := inv["persistentvolumeclaims/vault/"+old.claim(0).Name()], inv["/v1/persistentvolumes/pvc-"+single.ClaimUID]
	seal := inv["secrets/vault/"+old.seal(in.Status.Vault.SealID)]
	seal["metadata"].(map[string]any)["name"] = names.seal(in.Status.Vault.SealID)
	inv["secrets/vault/"+names.seal(in.Status.Vault.SealID)] = seal
	delete(inv, "persistentvolumeclaims/vault/"+old.claim(0).Name())
	for i := range vaultHAVoters {
		if i > 0 {
			w.Peers[i-1] = VaultMember{memberUID(1, i), memberUID(2, i), fmt.Sprintf("site/pve%d/local/fixture", i+1)}
		}
		m, req := w.members()[i], names.claim(i)
		c, p := clone(pvc), clone(pv)
		meta := c["metadata"].(map[string]any)
		meta["name"], meta["uid"], meta["labels"] = req.Name(), m.ClaimUID, req.Labels()
		c["spec"].(map[string]any)["volumeName"] = "pvc-" + m.ClaimUID
		p["metadata"].(map[string]any)["name"], p["metadata"].(map[string]any)["uid"] = "pvc-"+m.ClaimUID, m.VolumeUID
		dig(p, "spec", "claimRef").(map[string]any)["name"], dig(p, "spec", "claimRef").(map[string]any)["uid"] = req.Name(), m.ClaimUID
		dig(p, "spec", "csi").(map[string]any)["volumeHandle"] = m.VolumeHandle
		inv["persistentvolumeclaims/vault/"+req.Name()], inv["/v1/persistentvolumes/pvc-"+m.ClaimUID] = c, p
	}
	return in, sec, keys, inv
}

// A record and a credential as the release before three voters wrote them.
func TestVaultOneVoterRecordStaysReadable(t *testing.T) {
	in, _, keys, _ := vaultWorkloadFixture(t)
	w := in.Status.Vault.Workload
	stored := fmt.Sprintf(`{"host":%q,"address":%q,"sizeGiB":16,"clusterId":%q,"namespaceUid":%q,"claimUid":%q,"volumeUid":%q,"volumeHandle":%q,"sealSecretUid":%q,"serverCaSha256":%q,"clientCertSha256":%q}`,
		w.Host, w.Address, w.ClusterID, w.NamespaceUID, w.ClaimUID, w.VolumeUID, w.VolumeHandle, w.SealSecretUID, w.ServerCASum, w.ClientCertSum)
	in.Status.Vault.Workload = VaultWorkload{}
	if err := json.Unmarshal([]byte(stored), &in.Status.Vault.Workload); err != nil || in.Status.Vault.Workload != w {
		t.Fatal("stored record changed", err)
	}
	if sum := sha256.Sum256([]byte(stored)); vaultWorkloadDigest(in) != hex.EncodeToString(sum[:]) {
		t.Fatal("stored evidence no longer matches its workload")
	}
	for _, replicas := range []int{0, 1} {
		in.Spec.Vault.Replicas = replicas
		for _, purpose := range []string{vaultTLSPurpose, vaultLoginPurpose} {
			aad := must(json.Marshal([]any{purpose, in.ID, in.ServiceID, in.Status.Vault.SealID, w.Host, w.Address, 16, w.ClusterID, w.NamespaceUID, w.ClaimUID,
				w.VolumeUID, w.VolumeHandle, w.SealSecretUID, w.ServerCASum, w.ClientCertSum}))
			id, blob, err := keys.Seal([]byte(`{"RoleID":"a"}`), aad)
			if err != nil {
				t.Fatal(err)
			}
			var got vaultAppRole
			if err := in.openVaultCredential(keys, purpose, vaultCredentialBlob{id, base64.StdEncoding.EncodeToString(blob)}, &got); err != nil || got.RoleID != "a" {
				t.Fatal("stored credential does not open", replicas, purpose, err)
			}
		}
	}
	if o := string(must(json.Marshal(VaultOnboarding{Operation: "x", Phase: "y"}))); o != `{"operation":"x","phase":"y"}` {
		t.Fatal("one-voter onboarding has new fields", o)
	}
}

func TestVaultRecordedThreeVoters(t *testing.T) {
	for name, tc := range map[string]struct {
		change             func(*Installation, *VaultWorkload)
		recorded, complete bool
	}{
		"complete": {func(*Installation, *VaultWorkload) {}, true, true},
		"seed": {func(_ *Installation, w *VaultWorkload) {
			w.HAStage, w.Peers = vaultStageSeed, [2]VaultMember{}
		}, true, false},
		"join-one":          {func(_ *Installation, w *VaultWorkload) { w.HAStage, w.Peers[1] = vaultStageJoin, VaultMember{} }, true, false},
		"unknown stage":     {func(_ *Installation, w *VaultWorkload) { w.HAStage = "grow" }, false, false},
		"no stage":          {func(_ *Installation, w *VaultWorkload) { w.HAStage, w.Peers = "", [2]VaultMember{} }, false, false},
		"peer before stage": {func(_ *Installation, w *VaultWorkload) { w.HAStage = vaultStageJoin }, false, false},
		"missing peer":      {func(_ *Installation, w *VaultWorkload) { w.Peers[1] = VaultMember{} }, false, false},
		"same claim":        {func(_ *Installation, w *VaultWorkload) { w.Peers[1].ClaimUID = w.ClaimUID }, false, false},
		"same host":         {func(_ *Installation, w *VaultWorkload) { w.Peers[1].VolumeHandle = "site/pve1/local/other" }, false, false},
		"other region":      {func(_ *Installation, w *VaultWorkload) { w.Peers[1].VolumeHandle = "other/pve3/local/fixture" }, false, false},
		"began with one":    {func(in *Installation, _ *VaultWorkload) { in.Status.Vault.Onboarding.Replicas = 0 }, false, false},
		"settings say one":  {func(in *Installation, _ *VaultWorkload) { in.Spec.Vault.Replicas = 1 }, false, false},
		"settings say two":  {func(in *Installation, _ *VaultWorkload) { in.Spec.Vault.Replicas = 2 }, false, false},
		"one voter, a stage": {func(in *Installation, _ *VaultWorkload) {
			in.Spec.Vault.Replicas, in.Status.Vault.Onboarding.Replicas = 1, 0
		}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			in, _, _, _ := haWorkloadFixture(t)
			tc.change(in, &in.Status.Vault.Workload)
			r := in.recordedVault()
			if (r != nil) != tc.recorded || (in.completeVault() != nil) != tc.complete || r != nil && (r.Replicas != 3 || r.HAStage != in.Status.Vault.Workload.HAStage) {
				t.Fatalf("recorded %+v", r)
			}
			// No login, provider or evidence of an unfinished set.
			_, err := in.vaultCredentialAAD(vaultLoginPurpose)
			_, provider := in.StagedVaultProvider("az1")
			spec := vaultNativeSpecFixture()
			in.Spec.Vault.Native = spec
			in.Status.Vault.Native = VaultNativeRecord{PublicAddress: spec.PublicAddress, PortalAddress: spec.PortalAddress, PortalHost: spec.PortalHost, TLSSecret: spec.TLSSecret, ClientLeafSHA256: strings.Repeat("4", 64),
				ServiceUID: memberUID(3, 1), DeploymentUID: memberUID(3, 2), ConfigUID: memberUID(3, 3), PolicyUID: memberUID(3, 4), TLSSecretUID: memberUID(3, 5), PodTemplateSHA256: strings.Repeat("9", 64)}
			_, native := nativeConfig(in)
			if (err == nil) != tc.complete || (provider == nil) != tc.complete || native != tc.complete {
				t.Fatal("wrong use of the set", err, provider, native)
			}
		})
	}
	// The logins and the evidence belong to exactly these three disks.
	in, _, _, _ := haWorkloadFixture(t)
	aad, digest := must(in.vaultCredentialAAD(vaultLoginPurpose)), vaultWorkloadDigest(in)
	p := &in.Status.Vault.Workload.Peers
	p[0], p[1] = p[1], p[0]
	if in.recordedVault() == nil || reflect.DeepEqual(aad, must(in.vaultCredentialAAD(vaultLoginPurpose))) || digest == vaultWorkloadDigest(in) {
		t.Fatal("other members under the same evidence")
	}
}

func TestVaultTopologyNeverChanges(t *testing.T) {
	one, _, _, _ := vaultWorkloadFixture(t)
	threeHosts(one)
	if err := one.Validate(); err == nil || !strings.Contains(err.Error(), "spec.vault cannot switch or adopt a recorded workload as three voters") {
		t.Fatal("one voter converted", err)
	}
	three, _, _, _ := haWorkloadFixture(t)
	if err := three.Validate(); err != nil {
		t.Fatal(err)
	}
	three.Spec.Vault.Replicas = 1
	if err := three.Validate(); err == nil || !strings.Contains(err.Error(), "spec.vault.replicas must stay 3") {
		t.Fatal("three voters reduced", err)
	}
}

// Settings and runs wait for all three voters, then for all three disks.
func TestVaultThreeVotersHeld(t *testing.T) {
	in, _, _, inv := haWorkloadFixture(t)
	c, w := *vaultBOM(t).Feature(FeatureVault), &in.Status.Vault.Workload
	in.Status.Components = append(in.Status.Components, ComponentStatus{Name: c.Name, Cluster: c.Cluster, Version: c.Chart.Version, Digest: c.Chart.Digest, Managed: true})
	var pvs []map[string]any
	for _, m := range w.members() {
		pvs = append(pvs, inv["/v1/persistentvolumes/pvc-"+m.ClaimUID])
	}
	in.Status.Vault.Onboarding.Phase = vaultRunning
	if err := errors.Join(in.vaultHeld(), in.vaultVolumes(pvs, nil), in.Validate()); err != nil {
		t.Fatal(err)
	}
	for i, m := range w.members() {
		if err := in.vaultVolumes(slices.Delete(slices.Clone(pvs), i, i+1), nil); err == nil || !strings.Contains(err.Error(), m.ClaimUID) {
			t.Error("lost disk of voter", i, err)
		}
	}
	in.group(GroupSystem).Nodes = []string{"pve1", "pve2", "pve4"}
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "the Vault disk is on node pve3") {
		t.Error("the group may leave a disk:", err)
	}
	full := *w
	w.HAStage, w.Peers = vaultStageSeed, [2]VaultMember{}
	if in.vaultHeld() == nil {
		t.Error("not held with one of three voters recorded")
	}
	*w, in.Status.Vault.Onboarding.Phase = full, vaultJoining
	if err := in.dataRefusal(RunApply, false); !errors.Is(err, ErrVaultPreserved) || !strings.Contains(err.Error(), "cannot start the other two") || in.vaultVolumes(pvs, nil) == nil {
		t.Error("not held while the voters join", err)
	}
}

func TestVaultThreeVoterMounts(t *testing.T) {
	in, sec, keys, inv := haWorkloadFixture(t)
	if err := in.verifyVaultMounts(t.Context(), inv, sec, keys, in.recordedVault()); err != nil {
		t.Fatal(err)
	}
	for i := range vaultHAVoters {
		c := inv["persistentvolumeclaims/vault/"+in.vaultNames().claim(i).Name()]
		pv := inv["/v1/persistentvolumes/pvc-"+in.Status.Vault.Workload.members()[i].ClaimUID]
		for what, field := range map[string]struct {
			of   map[string]any
			name string
		}{
			"member label": {dig(c, "metadata", "labels").(map[string]any), "member"},
			"claim":        {c["metadata"].(map[string]any), "uid"},
			"volume":       {pv["metadata"].(map[string]any), "uid"},
			"disk":         {dig(pv, "spec", "csi").(map[string]any), "volumeHandle"},
		} {
			kept := field.of[field.name]
			field.of[field.name] = "other"
			if in.verifyVaultMounts(t.Context(), inv, sec, keys, in.recordedVault()) == nil {
				t.Error("accepted another", what, "of voter", i)
			}
			field.of[field.name] = kept
		}
	}
}

// Each voter runs on a node with the name of its claim.
type growthFixture struct {
	vaultInventory
	pods []map[string]any
	free map[string]int64 // absent: the node does not answer
}

func (f growthFixture) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return f.pods, nil
}
func (f growthFixture) NodeClaims(ctx context.Context, node string) ([]kamajik8s.ClaimUse, error) {
	free, ok := f.free[node]
	if _, limited := ctx.Deadline(); !ok || !limited {
		return nil, errors.New("no answer")
	}
	return []kamajik8s.ClaimUse{{Namespace: FeatureVault, Claim: node, Free: free * vaultGiB, At: time.Now().UTC()}}, nil
}

func TestVaultThreeVoterGrowth(t *testing.T) {
	in, _, _, inv := haWorkloadFixture(t)
	for name, tc := range map[string]struct {
		free [3]int64
		want bool
	}{
		"all": {[3]int64{12, 12, 12}, true}, "one down": {[3]int64{0, 12, 12}, true}, "two down": {[3]int64{12, 0, 0}, false},
		"last one full": {[3]int64{12, 12, 1}, false}, "one down, one full": {[3]int64{0, 1, 12}, false},
	} {
		f := growthFixture{vaultInventory: inv, free: map[string]int64{}}
		for i, free := range tc.free {
			claim := in.vaultNames().claim(i).Name()
			f.pods = append(f.pods, map[string]any{"metadata": map[string]any{"namespace": FeatureVault}, "status": map[string]any{"phase": "Running"},
				"spec": map[string]any{"nodeName": claim, "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": claim}}}}})
			if free != 0 {
				f.free[claim] = free
			}
		}
		if raftDisksHaveRoom(t.Context(), in, f) != tc.want {
			t.Error(name)
		}
	}
}

func TestVaultThreeVoterRoom(t *testing.T) {
	node := func(name, host, memory string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "labels": map[string]any{GroupLabel: GroupSystem, storeZoneKey: host}},
			"status": map[string]any{"allocatable": map[string]any{"cpu": "2", "memory": memory}, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	}
	v := &VaultSpec{Enabled: true, Replicas: 3}
	a, b, c := node("a", "pve1", "4Gi"), node("b", "pve2", "4Gi"), node("c", "pve3", "4Gi")
	if got := raftMemberProblem(v, []map[string]any{a, b, c}, nil); got != "" {
		t.Error(got)
	}
	if got := raftMemberProblem(v, []map[string]any{a, b, node("c", "pve3", "1Gi")}, nil); !strings.Contains(got, "takes pods: 2.") || !strings.Contains(got, "c has 2000m and 1024 MiB") {
		t.Error(got)
	}
	if raftMemberProblem(v, []map[string]any{a, b, node("c", "pve2", "4Gi")}, nil) == "" {
		t.Error("two voters on one Proxmox host")
	}
}

func TestVaultFreshThreeVoters(t *testing.T) {
	for hosts, want := range map[string]bool{"pve1,pve2,pve3": true, "pve1,pve2": false, "pve1": false} {
		in := vaultSpecFixture(t)
		threeHosts(in)
		in.group(GroupSystem).Nodes = strings.Split(hosts, ",")
		v := *in.Spec.Vault
		in.Spec.Vault = nil
		in.Status.Phase, in.Status.BOM, in.Status.StoreBootstrapDone, in.ProvisionedBy = PhaseReady, &BOMRef{Release: "fixture"}, true, ByPortal
		in.Status.Providers = &ProviderIDs{ObjectStorage: "s3"}
		if err := vaultFreshSpec(in, &Secrets{ID: in.ID}, v, vaultBOM(t)); (err == nil) != want {
			t.Error(hosts, err)
		}
	}
}

// threeClaims answers each create with a claim of its own.
type threeClaims struct {
	*diskFixture
	made   map[string]map[string]any
	failAt int
}

func (f *threeClaims) CreateVaultClaim(_ context.Context, r kamajik8s.VaultClaimRequest) (kamajik8s.StoreClaimCreated, error) {
	if f.posts++; f.posts == f.failAt || f.made[r.Name()] != nil {
		return kamajik8s.StoreClaimCreated{}, errors.New("lost")
	}
	var c map[string]any
	if err := json.Unmarshal(must(json.Marshal(f.pvc)), &c); err != nil {
		return kamajik8s.StoreClaimCreated{}, err
	}
	meta := c["metadata"].(map[string]any)
	meta["name"], meta["labels"], meta["uid"], meta["resourceVersion"] = r.Name(), r.Labels(), memberUID(1, r.Member), fmt.Sprint("rv-", r.Member)
	f.made[r.Name()] = c
	return kamajik8s.StoreClaimCreated{UID: memberUID(1, r.Member), ResourceVersion: fmt.Sprint("rv-", r.Member)}, nil
}
func (f *threeClaims) GetCore(_ context.Context, _, _, name string) (map[string]any, error) {
	return f.made[name], nil
}

func TestVaultThreeClaims(t *testing.T) {
	seed := tlsTestClient(t, diskSeed(t, "pve1", "pve2", "pve3"))
	for _, failAt := range []int{0, 1, 3} {
		f := &threeClaims{newDiskFixture(t), map[string]map[string]any{}, failAt}
		threeHosts(f.in)
		f.nodes = []map[string]any{diskWorker("a", "pve1"), diskWorker("b", "pve2"), diskWorker("c", "pve3")}
		o := &f.in.Status.Vault.Onboarding
		prepare := func() error {
			_, err := prepareVaultClaim(t.Context(), f.in, seed, f, f, diskCap, func(_, next VaultOnboarding) error { *o = next; return nil })
			return err
		}
		if err := prepare(); err == nil || f.posts != 0 {
			t.Fatal("a one-voter onboarding made three claims", err)
		}
		o.Replicas = 3
		err := prepare()
		if failAt != 0 {
			if posts := f.posts; err == nil || o.Phase != vaultClaimIntent || o.Peers != [2]VaultClaimReceipt{} || prepare() == nil || f.posts != posts {
				t.Fatal("an uncertain claim was accepted or repeated", failAt, err)
			}
			continue
		}
		if err != nil || o.Phase != vaultClaimPending || o.Replicas != 3 || len(f.made) != 3 {
			t.Fatal("claims not prepared", err)
		}
		for i := range vaultHAVoters {
			if o.claim(i) != (VaultClaimReceipt{memberUID(1, i), fmt.Sprint("rv-", i)}) {
				t.Error("no receipt of voter", i)
			}
			// The disk of each voter is proven by its own receipt only.
			pvc, name, uid := f.made[f.in.vaultNames().claim(i).Name()], "pvc-"+memberUID(1, i), memberUID(2, i)
			meta := pvc["metadata"].(map[string]any)
			meta["resourceVersion"] = "bound"
			meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "node"
			pvc["spec"].(map[string]any)["volumeName"] = name
			pvc["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": "16Gi"}}
			handle := "az1/pve1/local-lvm/vm-9999-" + name
			pv := boundStorePV(meta, name, uid, handle, "16Gi")
			pv["kind"], pv["apiVersion"] = "PersistentVolume", "v1"
			for j := range vaultHAVoters {
				if v, h, ok := f.in.vaultDisk("az1", j, pvc, pv); ok != (i == j) || ok && (v != uid || h != handle) {
					t.Error("disk of voter", i, "as voter", j, ok)
				}
			}
		}
	}
}

func TestVaultThreeVoterCertificates(t *testing.T) {
	in, sec, keys := vaultBootstrapFixture(t)
	threeHosts(in)
	in.Status.Vault.Onboarding.Replicas = 3
	m, err := in.prepareVaultBootstrap(keys, sec, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(m.ServerCA.Cert)
	for i, leaf := range []vaultKeyPair{m.Server, m.Peers[0], m.Peers[1]} {
		pair, err := tls.X509KeyPair(leaf.Cert, leaf.Key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: in.vaultNames().host(i)}); err != nil || len(pair.Leaf.DNSNames) != 1 {
			t.Error("certificate of voter", i, err)
		}
	}
}

func TestVaultInstallSeedsThreeVoters(t *testing.T) {
	f := newInstallFixture(t, "")
	in, sec := f.load()
	threeHosts(in)
	in.Status.Vault.Onboarding.Replicas = 3
	in.Status.Vault.Onboarding.Peers = [2]VaultClaimReceipt{{memberUID(1, 1), "rv-1"}, {memberUID(1, 2), "rv-2"}}
	f.commit(in, sec)
	names := in.vaultNames()
	meta := f.disk.pvc["metadata"].(map[string]any)
	meta["name"], meta["labels"] = names.claim(0).Name(), names.claim(0).Labels()
	f.core = map[string]map[string]any{"persistentvolumeclaims/" + names.claim(0).Name(): f.disk.pvc}

	p, err := f.call()
	for range 3 {
		if err == nil {
			p, err = f.call()
		}
	}
	var stop VaultInstallStop
	if p.Phase != vaultJoining || !errors.As(err, &stop) || !strings.Contains(stop.Error(), "not ready") {
		t.Fatal("first of three voters", p, err)
	}
	if f.logins != 0 || f.buckets != 0 || f.heads != 0 {
		t.Fatal("enrolled before the other voters joined")
	}
	in, _ = f.load()
	r := in.recordedVault()
	if r == nil || r.Replicas != 3 || r.HAStage != vaultStageSeed || in.completeVault() != nil {
		t.Fatalf("seed not recorded %+v", r)
	}
	if slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault }) {
		t.Fatal("one of three voters recorded as installed")
	}
	want := []string{names.bootstrap(), names.edgeTLS(), names.seal(in.Status.Vault.SealID), names.tls(0), names.tls(1), names.tls(2)}
	for i := range want {
		want[i] = "secrets/" + want[i]
	}
	slices.Sort(want)
	if slices.Sort(f.created); !slices.Equal(f.created, want) {
		t.Fatal("Secrets", f.created)
	}
	for i := range vaultHAVoters {
		if data, _ := f.core["secrets/"+names.tls(i)]["data"].(map[string]any); len(data) != 3 || data["ca.crt"] == nil {
			t.Error("voter", i, "cannot check the one it joins")
		}
	}
	values := dig(f.app, "spec", "source", "helm", "valuesObject")
	if fmt.Sprintf("%v %v %v", dig(values, "replicas"), dig(values, "haStage"), dig(values, "bootstrap")) != "3 seed false" || f.core["secrets/"+names.bootstrap()] != nil {
		t.Fatal("first-start file left or wrong stage", values)
	}
	applied := len(f.applied)
	if _, err := f.call(); err == nil || len(f.applied) != applied {
		t.Fatal("went on without the other voters")
	}
}

func TestVaultNamesMatchChart(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required in CI, or this test proves nothing")
		}
		t.Skip("helm not installed")
	}
	b := vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault)
	for _, tc := range []struct {
		replicas, voters, slot int
		stage                  string
		bootstrap              bool
	}{{1, 1, 0, "", true}, {1, 1, 2, "", false}, {3, 1, 0, vaultStageSeed, true}, {3, 2, 0, vaultStageJoin, false}, {3, 3, 0, vaultStageThree, false}, {3, 3, 2, vaultStageThree, false}} {
		t.Run(fmt.Sprintf("%d %s slot %d", tc.replicas, tc.stage, tc.slot), func(t *testing.T) {
			in := vaultInput(t)
			in.Cluster.NodeGroups[0].Nodes, in.Cluster.NodeGroups[0].Count = []string{"pve1", "pve2", "pve3"}, 3
			in.Vault.Replicas, in.Vault.HAStage, in.Vault.Bootstrap = tc.replicas, tc.stage, tc.bootstrap
			values, err := vaultChartValues(b, *b.Feature(FeatureVault), in)
			if err != nil {
				t.Fatal(err)
			}
			values["dataSlot"] = tc.slot
			f := filepath.Join(t.TempDir(), "values.yaml")
			if err := os.WriteFile(f, yamlDoc(t, values), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(helm, "template", "vault", "../../deploy/charts/proxcloud-vault", "-n", FeatureVault, "-f", f).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, out)
			}
			names := vaultNames{in.ID, tc.replicas == 3, tc.slot}
			objects := map[string]map[string]any{}
			for _, o := range yamlObjects(t, out) {
				objects[str(o, "kind")+"/"+str(o, "metadata", "name")] = o
			}
			secretOf := func(workload map[string]any, volume string) string {
				vols, _ := dig(workload, "spec", "template", "spec", "volumes").([]any)
				for _, v := range vols {
					if dig(v, "name") == volume {
						return str(v.(map[string]any), "secret", "secretName")
					}
				}
				return ""
			}
			if got := secretOf(objects["Deployment/"+names.service()+"-edge"], "tls"); got != names.edgeTLS() || objects["Service/"+names.service()] == nil {
				t.Error("edge Secret or service", got)
			}
			for i := range vaultHAVoters {
				set := objects["StatefulSet/"+names.set(i)]
				if (set != nil) != (i < tc.voters) {
					t.Fatal("wrong voters rendered", i)
				} else if set == nil {
					continue
				}
				start, _ := dig(set, "spec", "ordinals", "start").(int)
				templates := dig(set, "spec", "volumeClaimTemplates").([]any)
				pod := fmt.Sprintf("%s-%d", names.set(i), start)
				req := names.claim(i)
				if pod != names.pod(i) || req.Name() != fmt.Sprintf("%s-%s", dig(templates[0], "metadata", "name"), pod) || len(templates) != 1 {
					t.Error("pod or claim name", pod, req.Name())
				}
				if !reflect.DeepEqual(dig(templates[0], "metadata", "labels"), any(req.Labels())) || !reflect.DeepEqual(dig(set, "spec", "selector", "matchLabels"), any(req.Labels())) {
					t.Error("labels", req.Labels())
				}
				if str(set, "spec", "serviceName") != names.service() || secretOf(set, "tls") != names.tls(i) || secretOf(set, "seal") != names.seal(in.Vault.SealID) {
					t.Error("service or Secrets of voter", i)
				}
				if want := map[bool]string{true: names.bootstrap()}[tc.bootstrap && i == 0]; secretOf(set, "bootstrap") != want {
					t.Error("first-start Secret of voter", i)
				}
				var config struct {
					API     string `json:"api_addr"`
					Storage struct {
						Raft struct {
							Node string `json:"node_id"`
							Join []struct {
								Name string `json:"leader_tls_servername"`
							} `json:"retry_join"`
						}
					}
				}
				vols := dig(set, "spec", "template", "spec", "volumes").([]any)
				cm := objects["ConfigMap/"+str(vols[0].(map[string]any), "configMap", "name")]
				if err := json.Unmarshal([]byte(str(cm, "data", "server.json")), &config); err != nil {
					t.Fatal(err)
				}
				if config.Storage.Raft.Node != names.pod(i) || config.API != "https://"+names.host(i)+":8200" {
					t.Error("node ID or address", config)
				}
				for _, j := range config.Storage.Raft.Join {
					if !slices.ContainsFunc([]int{0, 1, 2}, func(k int) bool { return k != i && j.Name == names.host(k) }) {
						t.Error("joins an unknown voter", j.Name)
					}
				}
			}
		})
	}
}

func TestVaultSnapshotVoters(t *testing.T) {
	n := vaultNames{id: "pi-1234abcd", ha: true}
	servers := func() []vault.RaftServer {
		return []vault.RaftServer{{NodeID: "bao-pi-1234abcd-peer-2-2", Voter: true}, {NodeID: "bao-pi-1234abcd-0", Voter: true}, {NodeID: "bao-pi-1234abcd-peer-1-1", Voter: true, Leader: true}}
	}
	peers, ok := n.peers(servers())
	if !ok || peers.Voter != "bao-pi-1234abcd-peer-1-1" || peers.Voters != [3]string{"bao-pi-1234abcd-0", "bao-pi-1234abcd-peer-1-1", "bao-pi-1234abcd-peer-2-2"} {
		t.Fatal("wrong members", peers)
	}
	for name, s := range map[string][]vault.RaftServer{
		"two": servers()[1:], "none": nil,
		"no leader":   {servers()[0], servers()[1], {NodeID: "bao-pi-1234abcd-peer-1-1", Voter: true}},
		"two leaders": {servers()[2], servers()[1], {NodeID: "bao-pi-1234abcd-peer-2-2", Voter: true, Leader: true}},
		"non-voter":   {servers()[2], servers()[1], {NodeID: "bao-pi-1234abcd-peer-2-2"}},
		"stranger":    append(servers(), vault.RaftServer{NodeID: "other", Voter: true}),
		"twice":       append(servers(), servers()[0]),
	} {
		if _, ok := n.peers(s); ok {
			t.Error("accepted", name)
		}
	}

	_, r := vaultAdmissionFixture(t)
	m := r.LastGood
	valid := func(m VaultSnapshot) bool { return vaultManifestMatches(r.ID, r.SealID, m, vaultMaxSnapshot) }
	all := vaultNames{id: r.ID, ha: true}.haPods()
	for _, voter := range all {
		m.Voter, m.Voters = voter, all
		if !valid(m) {
			t.Error("refused active voter", voter)
		}
		m.Voters = [3]string{}
		if valid(m) != (voter == all[0]) {
			t.Error("one-voter snapshot of", voter)
		}
	}
	m.Voter, m.Voters = "bao-"+r.ID+"-peer-3-3", all
	if valid(m) {
		t.Error("unknown active voter")
	}
	m.Voter, m.Voters = all[1], [3]string{all[1], all[0], all[2]}
	if valid(m) {
		t.Error("other member set")
	}

	// The receipt keeps what was observed.
	b, _ := testVaultBackup(t, "")
	archive := snapshotArchive(t, 100, true)
	got, err := b.saveStream(t.Context(), func(_ context.Context, _ int64, consume func(io.Reader) error) error {
		return consume(bytes.NewReader(archive))
	}, testVaultCluster, vaultPeers{all[2], all}, int64(len(archive)), roomForSnapshot, vault.RecoveryControl{}, nil)
	if err != nil || got.Voter != all[2] || got.Voters != all {
		t.Fatal("receipt lost its members", got, err)
	}
}
