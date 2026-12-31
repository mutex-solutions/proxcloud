package platformlife

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	recoveryTenantClaims   = "/api/v1/namespaces/store-green/persistentvolumeclaims"
	recoveryInternalClaims = "/api/v1/namespaces/store-blue/persistentvolumeclaims"
	recoveryVolumes        = "/api/v1/persistentvolumes"
	recoveryClass          = "/apis/storage.k8s.io/v1/storageclasses/std"
)

var recoveryClaimPaths = [2]string{
	recoveryTenantClaims + "/objectstore-data", recoveryInternalClaims + "/objectstore-internal-data",
}

func storeClaimRecoveryFixture(t *testing.T) (*platform, *kamajik8s.Client) {
	t.Helper()
	overrideCurrent(t, Embedded{SHA256: "store-bom", BOM: storeRunFixture(t)})
	p := newPlatform(t, RunApply)
	p.mutate(func(r *Run, in *Installation, _ *Secrets) {
		in.Spec.ObjectStore = storeRunInstallation(t).Spec.ObjectStore
		// A recorded bootstrap result keeps claim recovery independent of the store admin endpoint.
		in.Status.StoreBootstrapDone = true
		r.ID, in.LastRunID = "pr-0123456789abcdef", "pr-0123456789abcdef"
	})
	run, in, _ := p.state.snapshot()
	p.job.Payload, _ = json.Marshal(Payload{Version: 1, RunID: run.ID, InstallationID: in.ID})
	p.upTo(stageWorkloadPlatform)
	p.wl.put(seedNS+"platform-edge/secrets/"+storeGatewayCASecret, map[string]any{
		"data": map[string]any{"tls.crt": b64(p.wl.caPEM())},
	})
	p.wl.put("/apis/apiextensions.k8s.io/v1/customresourcedefinitions/ciliumnetworkpolicies.cilium.io", map[string]any{
		"metadata": map[string]any{"name": "ciliumnetworkpolicies.cilium.io"},
	})
	p.wl.put(recoveryClass, stdStorageClass("fixture-rv"))
	// The shared platform rig has skeletal PVs for the generic list reader.
	// This rig supplies only the PVs materialized by its synthetic bindings.
	p.wl.drop(recoveryVolumes + "/pvc-etcd")
	p.wl.drop(recoveryVolumes + "/pvc-tenant")
	p.wl.listEnvelopes = map[string]map[string]any{}
	for path, kind := range map[string]string{
		recoveryTenantClaims: "PersistentVolumeClaimList", recoveryInternalClaims: "PersistentVolumeClaimList", recoveryVolumes: "PersistentVolumeList",
	} {
		p.wl.listEnvelopes[path] = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"resourceVersion": "fixture-rv"}}
	}
	return p, tlsTestClient(t, p.wl)
}

// Stop at the next checkpoint after the given number of POSTs and durable receipts.
func interruptStoreClaims(t *testing.T, p *platform, created, receipted int) *StoreClaimJournal {
	t.Helper()
	p.jobs.loseWhen = func() bool {
		_, in, _ := p.state.snapshot()
		j := in.Status.StoreClaims
		return j != nil && len(storeVolumeWrites(p.wl)) == created &&
			(j.Tenant.UID != "") == (receipted > 0) && (j.Internal.UID != "") == (receipted > 1)
	}
	end := p.once()
	if !p.jobs.lost || end != "" || p.stage(stageWorkloadPlatform).State != StageRunning {
		t.Fatalf("runner did not lose the lease at %d POSTs/%d receipts: outcome %q, stage %+v", created, receipted, end, p.stage(stageWorkloadPlatform))
	}
	_, in, _ := p.state.snapshot()
	p.jobs = &fakeJobs{}
	p.r.Jobs = p.jobs
	return in.Status.StoreClaims
}

func storeVolumeWrites(wl *fakeSeed) []string {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	var writes []string
	for _, write := range wl.writes {
		if strings.Contains(write, "/persistentvolumeclaims") || strings.Contains(write, "/persistentvolumes") {
			writes = append(writes, write)
		}
	}
	return writes
}

func readRecoveryInventory(t *testing.T, p *platform, wl *kamajik8s.Client, claims, volumes int) *kamajik8s.VolumeInventory {
	t.Helper()
	inv, err := wl.ReadVolumeInventory(t.Context(), [2]string{"store-green", "store-blue"})
	if err != nil {
		t.Fatalf("read synthetic volume inventory: %v", err)
	}
	if len(inv.Claims) != claims || len(inv.PVs) != volumes {
		t.Fatalf("inventory has %d PVCs and %d PVs; want %d PVCs and %d PVs", len(inv.Claims), len(inv.PVs), claims, volumes)
	}
	for _, claim := range inv.Claims {
		named, err := wl.GetCore(t.Context(), "persistentvolumeclaims", str(claim, "metadata", "namespace"), str(claim, "metadata", "name"))
		if err != nil || str(named, "metadata", "uid") != str(claim, "metadata", "uid") || str(named, "spec", "volumeName") != str(claim, "spec", "volumeName") {
			t.Fatal("named PVC disagrees with its list entry")
		}
	}
	for _, pv := range inv.PVs {
		named := p.wl.obj(recoveryVolumes + "/" + str(pv, "metadata", "name"))
		if str(named, "metadata", "uid") != str(pv, "metadata", "uid") || str(named, "spec", "csi", "volumeHandle") != str(pv, "spec", "csi", "volumeHandle") {
			t.Fatal("named PV disagrees with its list entry")
		}
	}
	return inv
}

// A run that stopped between the empty journal and the last receipt is finished by the next look: a claim that was
// made is taken as it is, and one that was not is sent once.
func TestStoreClaimRecoveryAtReceiptBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name               string
		created, receipted int
	}{
		{"before tenant dispatch", 0, 0},
		{"before tenant receipt", 1, 0},
		{"after tenant receipt", 1, 1},
		{"before internal receipt", 2, 1},
		{"after internal receipt", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, wl := storeClaimRecoveryFixture(t)
			journal := interruptStoreClaims(t, p, tc.created, tc.receipted)
			before := readRecoveryInventory(t, p, wl, tc.created, 0)
			for i, receipt := range []StoreClaimReceipt{journal.Tenant, journal.Internal} {
				claim := p.wl.obj(recoveryClaimPaths[i])
				if (claim != nil) != (i < tc.created) || receipt.Sent != (i < tc.created) || (receipt.UID != "") != (i < tc.receipted) {
					t.Errorf("unexpected dispatch or receipt for %s: %+v", receipt.Namespace, receipt)
				}
			}
			_, in, _ := p.state.snapshot()
			if in.ObjectStoreBlocked() || in.storeRefusal(RunApply, false) != nil || in.storeRefusal(RunRemove, false) == nil {
				t.Error("the interrupted journal refuses a Retry, or lets a Remove go without the approval")
			}
			if end := p.until(30); end != "complete" {
				t.Fatalf("runner ended %q: %+v", end, p.stage(stageWorkloadPlatform))
			}
			_, after, _ := p.state.snapshot()
			j := after.Status.StoreClaims
			if !storeJournalComplete(j) || j.Operation != journal.Operation {
				t.Fatalf("journal not finished under its operation: %+v", j)
			}
			if writes := storeVolumeWrites(p.wl); !reflect.DeepEqual(writes, []string{"POST " + recoveryTenantClaims, "POST " + recoveryInternalClaims}) {
				t.Errorf("volume writes %v, want one POST for each claim", writes)
			}
			inv := readRecoveryInventory(t, p, wl, 2, 0)
			for _, claim := range before.Claims {
				if !slices.ContainsFunc(inv.Claims, func(c map[string]any) bool { return reflect.DeepEqual(c, claim) }) {
					t.Error("the retry changed a claim that was there")
				}
			}
			for i, receipt := range []StoreClaimReceipt{j.Tenant, j.Internal} {
				claim := p.wl.obj(recoveryClaimPaths[i])
				if receipt.UID != str(claim, "metadata", "uid") || receipt.ResourceVersion != str(claim, "metadata", "resourceVersion") {
					t.Errorf("receipt for %s does not identify its claim", receipt.Namespace)
				}
			}
		})
	}
}

// A claim under the store's name that the journal's operation did not make is never taken, and nothing is sent beside
// it. Once it is gone, a Retry finishes the pair.
func TestStoreClaimRecoveryRefusesAnotherOrigin(t *testing.T) {
	for name, edit := range map[string]func(meta, spec map[string]any){
		"operation": func(m, _ map[string]any) {
			m["annotations"].(map[string]any)["proxcloud.io/store-operation"] = "55555555-5555-4555-8555-555555555555"
		},
		"installation": func(m, _ map[string]any) {
			m["annotations"].(map[string]any)["proxcloud.io/platform-installation"] = "pi-deadbeef"
		},
		"component": func(m, _ map[string]any) {
			m["annotations"].(map[string]any)["proxcloud.io/component"] = objectStoreInternal
		},
		"size": func(_, s map[string]any) {
			s["resources"] = map[string]any{"requests": map[string]any{"storage": "1Gi"}}
		},
		"class":       func(_, s map[string]any) { s["storageClassName"] = "other" },
		"deleting":    func(m, _ map[string]any) { m["deletionTimestamp"] = "2026-01-01T00:00:00Z" },
		"another UID": func(m, _ map[string]any) { m["uid"] = "55555555-5555-4555-8555-555555555555" },
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := storeClaimRecoveryFixture(t)
			journal := interruptStoreClaims(t, p, 1, 1)
			claim := p.wl.obj(recoveryClaimPaths[0])
			edit(claim["metadata"].(map[string]any), claim["spec"].(map[string]any))
			writes := storeVolumeWrites(p.wl)
			end, stage := p.until(30), p.stage(stageWorkloadPlatform)
			if end != "fail:"+CodeObjectStorePreserved || !strings.Contains(stage.Message, "store-green/objectstore-data") || !strings.Contains(stage.Message, "then retry") {
				t.Fatalf("outcome %q: %s", end, stage.Message)
			}
			_, in, _ := p.state.snapshot()
			if !reflect.DeepEqual(in.Status.StoreClaims, journal) || !reflect.DeepEqual(storeVolumeWrites(p.wl), writes) || len(p.registers) != 0 {
				t.Error("the refusal changed the journal or wrote")
			}
			p.wl.drop(recoveryClaimPaths[0])
			p.again(stageWorkloadPlatform)
			if end := p.until(30); end != "complete" {
				t.Fatalf("Retry ended %q: %+v", end, p.stage(stageWorkloadPlatform))
			}
			if _, in, _ := p.state.snapshot(); !storeJournalComplete(in.Status.StoreClaims) || in.Status.StoreClaims.Tenant.UID == journal.Tenant.UID {
				t.Errorf("journal %+v", in.Status.StoreClaims)
			}
		})
	}
}

func TestStoreClaimRecoveryAfterFailedPOST(t *testing.T) {
	p, wl := storeClaimRecoveryFixture(t)
	const post = "POST " + recoveryTenantClaims
	p.wl.mu.Lock()
	p.wl.refuse = map[string]denial{post: {http.StatusInternalServerError, "synthetic claim provider failure"}}
	p.wl.mu.Unlock()

	end := p.until(stageRetries + 5)
	stage := p.stage(stageWorkloadPlatform)
	if end != "fail:"+CodeWorkloadUnreachable || stage.State != StageFailed || !strings.Contains(stage.Message, "was sent and not confirmed") {
		t.Fatalf("failed POST: outcome %q, stage %s/%s: %s", end, stage.State, stage.Code, stage.Message)
	}
	readRecoveryInventory(t, p, wl, 0, 0)
	if len(p.registers) != 0 {
		t.Fatal("failed POST allowed provider registration")
	}
	_, in, _ := p.state.snapshot()
	journal := in.Status.StoreClaims

	p.wl.mu.Lock()
	p.wl.refuse = nil
	p.wl.mu.Unlock()
	p.again(stageWorkloadPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("Retry ended %q: %+v", end, p.stage(stageWorkloadPlatform))
	}
	if _, in, _ := p.state.snapshot(); !storeJournalComplete(in.Status.StoreClaims) || in.Status.StoreClaims.Operation != journal.Operation {
		t.Errorf("journal %+v", in.Status.StoreClaims)
	}
	readRecoveryInventory(t, p, wl, 2, 0)
}

func bindRecoveryClaim(p *platform, index int) Volume {
	claim := p.wl.obj(recoveryClaimPaths[index])
	meta := claim["metadata"].(map[string]any)
	name := "pvc-" + meta["uid"].(string)
	handle := "az1/pve1/local-lvm/vm-9999-" + name
	size := str(claim, "spec", "resources", "requests", "storage")
	meta["resourceVersion"] = "bound-version"
	meta["annotations"].(map[string]any)["volume.kubernetes.io/selected-node"] = "pc-platform-system-pve1"
	claim["spec"].(map[string]any)["volumeName"] = name
	claim["status"] = map[string]any{"phase": "Bound", "capacity": map[string]any{"storage": size}}
	pvUID := []string{"55555555-5555-4555-8555-555555555555", "66666666-6666-4666-8666-666666666666"}[index]
	pv := boundStorePV(meta, name, pvUID, handle, size)
	pv["apiVersion"], pv["kind"] = "v1", "PersistentVolume"
	p.wl.put(recoveryVolumes+"/"+name, pv)
	return Volume{Handle: handle, Component: str(claim, "metadata", "annotations", "proxcloud.io/component"), PVC: meta["namespace"].(string) + "/" + meta["name"].(string)}
}

func TestStoreClaimRecoveryKeepsUnchangedBindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound int
	}{
		{"mixed pending and bound", 1},
		{"both bound", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, wl := storeClaimRecoveryFixture(t)
			journal := interruptStoreClaims(t, p, 2, 2)
			var volumes []Volume
			for i := range tc.bound {
				volumes = append(volumes, bindRecoveryClaim(p, i))
			}
			before := readRecoveryInventory(t, p, wl, 2, tc.bound)
			writes := storeVolumeWrites(p.wl)
			for _, look := range []string{"resume after receipts", "repeat with recorded inventory"} {
				if end := p.until(30); end != "complete" || p.stage(stageWorkloadPlatform).State != StageDone {
					t.Fatalf("%s: runner ended %q: %+v", look, end, p.stage(stageWorkloadPlatform))
				}
				_, in, _ := p.state.snapshot()
				if !reflect.DeepEqual(in.Status.Volumes, volumes) || !reflect.DeepEqual(in.Status.StoreClaims, journal) {
					t.Errorf("%s: runner changed recorded claim or volume identities", look)
				}
				if inv := readRecoveryInventory(t, p, wl, 2, tc.bound); !reflect.DeepEqual(inv, before) || !reflect.DeepEqual(storeVolumeWrites(p.wl), writes) {
					t.Errorf("%s: runner changed observed bindings or issued a PVC/PV write", look)
				}
				if look == "resume after receipts" {
					p.again(stageWorkloadPlatform)
				}
			}
		})
	}
}

func TestStoreClaimRecoveryRefusesIncompleteInventory(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		edit                func(*fakeSeed)
	}{
		{"ambiguous list", CodeWorkloadUnreachable, "incomplete storage inventory", func(wl *fakeSeed) {
			wl.listEnvelopes[recoveryTenantClaims]["metadata"].(map[string]any)["remainingItemCount"] = 1
		}},
		{"oversized list", CodeWorkloadUnreachable, "incomplete storage inventory", func(wl *fakeSeed) {
			wl.listEnvelopes[recoveryInternalClaims]["extra"] = strings.Repeat("x", 4<<20)
		}},
		{"missing storage class", CodeComponentUnhealthy, "std StorageClass does not exist", func(wl *fakeSeed) {
			wl.drop(recoveryClass)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := storeClaimRecoveryFixture(t)
			tc.edit(p.wl)
			// Capture the sealed roots at the inventory read: refusal must leave them as they were at that point.
			var before *Secrets
			p.wl.onRead = func(path string) {
				if path == recoveryClass && before == nil {
					_, _, before = p.state.snapshot()
				}
			}
			end := p.once()
			stage := p.stage(stageWorkloadPlatform)
			if !strings.HasPrefix(end, "defer:") || stage.State != StageWaiting || stage.Code != tc.code || !strings.Contains(stage.Message, tc.message) {
				t.Errorf("expected stage to stop at inventory read: outcome %q, stage %+v", end, stage)
			}
			_, in, sec := p.state.snapshot()
			if in.Status.StoreClaims != nil || len(storeVolumeWrites(p.wl)) != 0 || len(p.registers) != 0 {
				t.Error("inventory error allowed a claim journal, PVC/PV write or provider registration")
			}
			p.wl.mu.Lock()
			defer p.wl.mu.Unlock()
			if before == nil {
				t.Error("did not observe the std StorageClass read for the inventory check")
			} else if !sameStoreRoots(before.StoreRoots, sec.StoreRoots) {
				t.Error("inventory refusal changed sealed store roots")
			}
			for _, write := range p.wl.writes {
				if strings.HasSuffix(write, "/secrets/"+StoreRootSecretName(objectStoreTenant)) ||
					strings.HasSuffix(write, "/secrets/"+StoreRootSecretName(objectStoreInternal)) {
					t.Errorf("inventory error allowed a root Secret write: %s", write)
				}
			}
		})
	}
}
