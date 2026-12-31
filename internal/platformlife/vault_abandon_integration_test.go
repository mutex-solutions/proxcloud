//go:build integration

package platformlife

import (
	"context"
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestVaultAbandonRecords(t *testing.T) {
	ctx, db := t.Context(), vaultTestDB(t)
	s := NewStore(db, textcrypt.New("fixture-key"))
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"externalService", "vault_bindings"} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	same := func(in Installation) (*Installation, error) { return &in, nil }
	head := VaultJournalHead{Sequence: 1, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}

	// From every phase the platform can be changed again and a new onboarding is not refused by a record.
	for _, phase := range abandonPhases {
		t.Run(phase, func(t *testing.T) {
			f := abandonAt(t, phase)
			in, sec := f.load()
			in.ServiceID = pgdoc.NewID()
			in.Status.Volumes = append(in.Status.Volumes, Volume{Component: FeatureVault, PVC: "vault/raft"}, Volume{Component: "other", PVC: "other/data"})
			must(s.installations().InsertOne(ctx, in))
			if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
				t.Fatal(err)
			}
			old := &vaultJobRecord{ID: in.ID, ClusterID: installCluster, SealID: in.Status.Vault.SealID, Head: head}
			if phase == vaultRunning {
				must(s.vaultJobs().InsertOne(ctx, old))
			}
			defer func() {
				s.installations().DeleteByID(ctx, in.ID)
				s.secrets().DeleteByID(ctx, in.ID)
			}()
			if phase != vaultRunning { // there an ordinary save passes and moves the revision
				if _, _, err := s.Update(ctx, in.ID, in.Rev, false, same); phase != vaultNamespaceReady && !errors.Is(err, ErrVaultPreserved) {
					t.Fatal("the settings were not held", err)
				}
			}
			if err := s.vaultNeverPublished(ctx, in); err != nil {
				t.Fatal(err)
			}
			if err := s.clearVault(ctx, in); err == nil {
				t.Fatal("cleared before the phase abandoning")
			}
			next := in.Status.Vault.Onboarding
			next.Phase = vaultAbandoning
			if err := checkpointOnboarding(ctx, s, in.ID, in.Status.Vault.SealID, in.Status.Vault.Onboarding, next); err != nil {
				t.Fatal(err)
			}
			if err := s.clearVault(ctx, in); err != nil {
				t.Fatal(err)
			}
			got := must(s.Get(ctx, in.ID))
			if got.vaultRecorded() || got.Spec.Vault != nil || got.Rev != in.Rev+1 || len(got.Status.Volumes) != len(in.Status.Volumes)-1 {
				t.Fatalf("Vault left: %+v", got.Status)
			}
			if left := must(s.Secrets(ctx, in.ID)); left.Vault != nil {
				t.Fatal("seal left")
			}
			if _, _, err := s.Update(ctx, in.ID, got.Rev, false, same); err != nil {
				t.Fatal("settings refused", err)
			}
			if r := must(s.vaultJob(ctx, in.ID)); r != nil {
				t.Fatal("maintenance record would refuse a new onboarding")
			}
			if phase == vaultRunning {
				if r := must(s.vaultJob(ctx, in.ID+"/"+installCluster)); r == nil || r.Head != head {
					t.Fatal("journal head lost")
				}
			}
		})
	}

	f := abandonAt(t, vaultRunning)
	in, sec := f.load()
	refused := func(what string) {
		t.Helper()
		if VaultRefusal(s.vaultNeverPublished(ctx, in), nil) == nil {
			t.Fatal("not refused:", what)
		}
	}
	in.Status.Providers = &ProviderIDs{Vault: "p"}
	refused("provider ID")
	in.Status.Providers = nil
	row := must(db.C("externalService").InsertOne(ctx, pgdoc.M{"config": map[string]any{"provider": FeatureVault, ProviderMarker: in.ID}}))
	refused("provider row")
	must(db.C("externalService").DeleteByID(ctx, row))
	must(db.C("externalService").InsertOne(ctx, pgdoc.M{"config": map[string]any{"provider": FeatureVault, ProviderMarker: in.ID, externalservice.DataGoneKey: "2026-12-31T00:00:00Z"}}))
	if err := s.vaultNeverPublished(ctx, in); err != nil {
		t.Fatal("the provider of a platform that was removed holds its successor", err)
	}
	row = must(db.C("vault_bindings").InsertOne(ctx, pgdoc.M{"owner": map[string]any{"installationId": in.ID}}))
	refused("binding")
	must(db.C("vault_bindings").DeleteByID(ctx, row))
	for what, r := range map[string]vaultJobRecord{
		"grant in the journal": {Head: VaultJournalHead{Sequence: 2, SHA256: head.SHA256}},
		"pending grant":        {Head: head, Pending: &VaultFenceEntry{Action: "create_login"}},
		"recovery":             {Head: head, Recovery: vaultRecovery{Phase: "restore_posting"}},
	} {
		r.ID = in.ID
		must(s.vaultJobs().InsertOne(ctx, &r))
		refused(what)
		must(s.vaultJobs().DeleteByID(ctx, in.ID))
	}
	if err := s.vaultNeverPublished(ctx, in); err != nil {
		t.Fatal(err)
	}

	must(s.installations().InsertOne(ctx, in))
	if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AbandonVaultOnboarding(ctx, in.ID, in.Rev+1); VaultRefusal(err, nil) == nil {
		t.Fatal("old revision", err)
	}
	if err := db.WithTryAdvisoryLock(ctx, "platform-run:"+in.ID, func(context.Context) error {
		if _, err := s.AbandonVaultOnboarding(ctx, in.ID, in.Rev); err != ErrRunActive {
			t.Error("ran beside another change", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The faults that froze an installation: the answer to the namespace or to the
// claim was lost. The whole action runs against the two API servers.
func TestVaultAbandonAfterLostAnswer(t *testing.T) {
	ctx, db := t.Context(), vaultTestDB(t)
	s := NewStore(db, textcrypt.New("fixture-key"))
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	disk := newDiskFixture(t)
	namespace, claim := seedNS+"vault", seedNS+"vault/persistentvolumeclaims/raft-bao-"+disk.in.ID+"-0"
	for _, phase := range []string{vaultNSIntent, vaultClaimIntent} {
		t.Run(phase, func(t *testing.T) {
			site, sec, seed, wl := nativeSite(t)
			in := newDiskFixture(t).in
			in.ServiceID, in.Rev, in.ProvisionedBy, in.Status.Phase, in.Status.BOM, in.Status.Seed = pgdoc.NewID(), 1, ByPortal, PhaseReady, site.Status.BOM, site.Status.Seed
			o := &in.Status.Vault.Onboarding
			o.Phase = phase
			disk.ns["metadata"].(map[string]any)["finalizers"] = []any{"kubernetes"}
			clear(wl.objs)
			delete(seed.objs, appsPath+vaultApplication)
			wl.put(namespace, disk.ns)
			if phase == vaultNSIntent {
				o.NamespaceUID = ""
			} else {
				o.ClassUID, o.ClaimGiB = diskClass, 16
				wl.put(claim, disk.pvc)
			}
			wl.put(recoveryClass, stdStorageClass("fixture-rv"))
			wl.listEnvelopes = map[string]map[string]any{}
			for path, kind := range map[string]string{seedNS + "vault/persistentvolumeclaims": "PersistentVolumeClaimList", seedNS + "kube-system/persistentvolumeclaims": "PersistentVolumeClaimList",
				recoveryVolumes: "PersistentVolumeList", seedNS + "vault/services": "ServiceList"} {
				wl.listEnvelopes[path] = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"resourceVersion": "fixture-rv"}}
			}
			must(s.installations().InsertOne(ctx, in))
			if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
				t.Fatal(err)
			}
			provider := must(db.C("externalService").InsertOne(ctx, pgdoc.M{"id": in.ServiceID, "type": "CLOUD", "config": map[string]any{"provider": "proxmox"}}))
			defer func() {
				s.installations().DeleteByID(ctx, in.ID)
				s.secrets().DeleteByID(ctx, in.ID)
				db.C("externalService").DeleteByID(ctx, provider)
			}()

			p, err := s.AbandonVaultOnboarding(ctx, in.ID, 1)
			if err != nil || p.Phase != vaultAbandoning || p.Waiting == "" || dig(wl.obj(namespace), "metadata", "deletionTimestamp") == nil {
				t.Fatal("the namespace was not deleted", p, err)
			}
			if _, _, err := s.Update(ctx, in.ID, 1, false, func(in Installation) (*Installation, error) { return &in, nil }); err != ErrVaultPreserved {
				t.Fatal("settings open during the removal", err)
			}
			wl.objs = map[string]map[string]any{recoveryClass: stdStorageClass("fixture-rv")}
			if p, err = s.AbandonVaultOnboarding(ctx, in.ID, 1); err != nil || p != (VaultInstallProgress{Phase: VaultAbandoned}) {
				t.Fatal("did not end", p, err)
			}
			if _, _, err := s.Update(ctx, in.ID, 2, false, func(in Installation) (*Installation, error) { return &in, nil }); err != nil {
				t.Fatal("settings refused", err)
			}
		})
	}
}
