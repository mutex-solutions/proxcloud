package dbaas

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func (f *heldFixture) GetCR(_ context.Context, group, version, plural, ns, name string) (map[string]any, error) {
	if group != "postgresql.cnpg.io" || version != "v1" || plural != "clusters" || ns != NamespaceFor(p8Project) || name != p8ID {
		return nil, errCleanupIdentity
	}
	if f.enginePresent {
		return map[string]any{}, nil
	}
	return nil, nil
}
func (f *heldFixture) DatabaseObjectsLeft(_ context.Context, ns, id string) (bool, error) {
	if ns != NamespaceFor(p8Project) || id != p8ID {
		return false, errCleanupIdentity
	}
	return f.objectsLeft, f.inventoryErr
}
func (f *heldFixture) RecordDatabaseRelease(_ context.Context, proof cloud.DatabaseRelease) error {
	if f.failRelease || f.accepted == nil || proof.DatabaseCleanup != f.bound || proof.Target != f.registration.Target || len(f.checks) == 0 {
		return errCleanupIdentity
	}
	f.release = &proof
	return nil
}
func (f *heldFixture) ArchiveDatabaseRelease(_ context.Context, proof cloud.DatabaseRelease, when time.Time) error {
	marker, _, _ := f.cleanupState()
	if f.failArchive || marker || f.release == nil || *f.release != proof || when.Before(proof.VerifiedAt) {
		return errCleanupIdentity
	}
	f.archived = true
	return nil
}
func (f *heldFixture) DeleteCoreRevision(ctx context.Context, plural, ns, name, rev string) error {
	if name == MarkerSecretName(p8ID) {
		if f.release == nil {
			return errCleanupIdentity
		}
		if f.holdMarker {
			return nil
		}
	}
	return f.p8Inventory.DeleteCoreRevision(ctx, plural, ns, name, rev)
}

func TestRegisteredDatabaseRelease(t *testing.T) {
	f, s, row := heldDatabase(t)
	if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err != nil {
		t.Fatal(err)
	}
	delete(f.apps, key(s.cfg.ArgoNamespace, p8ID))
	// This engine uses the operator's credential rather than a portal Secret.
	delete(f.secrets, key(NamespaceFor(p8Project), AuthSecretName(p8ID)))
	check := func(label string, wantErr, wantReceipt, wantMarker, done bool) {
		t.Helper()
		n, err := s.FinalizeAllOrphans(t.Context())
		marker, _, _ := f.cleanupState()
		if (err != nil) != wantErr || (f.release != nil) != wantReceipt || marker != wantMarker || f.archived != done || (n == 0) != done {
			t.Fatalf("%s: pending=%d err=%v receipt=%v marker=%v archived=%v", label, n, err, f.release, marker, f.archived)
		}
	}
	f.enginePresent = true
	check("engine", false, false, true, false)
	f.enginePresent = false
	reader := f.putService(p8ID, "-ro-lb", "LoadBalancer", false)
	check("reader", false, false, true, false)
	delete(f.services, key(NamespaceFor(p8Project), reader))
	f.inventoryErr = errors.New("incomplete volume inventory")
	check("unreadable storage", true, false, true, false)
	f.inventoryErr = nil
	f.objectsLeft = true
	check("storage pending", false, false, true, false)
	f.objectsLeft = false
	f.failRelease = true
	check("failed receipt commit", true, false, true, false)
	f.failRelease = false
	check("receipt committed", false, true, true, false)
	f.holdMarker = true
	check("marker finalizer", false, true, true, false)
	f.holdMarker = false
	f.failArchive = true
	check("failed archive commit", true, true, false, false)
	f.failArchive = false
	s = NewWithAPI(f, s.cfg, p8Service)
	s.SetCleanupStore(f)
	check("restart without marker", false, true, false, true)
	check("no duplicate archive", false, true, false, true)
}
