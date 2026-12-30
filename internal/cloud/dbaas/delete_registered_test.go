package dbaas

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type heldFixture struct {
	*p8Inventory
	*cleanupMemory
	registration                                                               cloud.DatabaseRegistration
	accepted                                                                   *time.Time
	release                                                                    *cloud.DatabaseRelease
	archived, objectsLeft, enginePresent, holdMarker, failArchive, failRelease bool
	inventoryErr                                                               error
	loseReply, failCommit                                                      bool
	deletes                                                                    int
}

func (f *heldFixture) DatabaseRegistration(context.Context, *cloud.CloudResource) (*cloud.DatabaseRegistration, error) {
	return &f.registration, nil
}
func (f *heldFixture) PendingDatabaseDeletes(context.Context, string, string, cloud.DatabaseTarget) ([]cloud.PendingDatabaseDelete, error) {
	if f.archived {
		return nil, nil
	}
	return []cloud.PendingDatabaseDelete{{Subject: f.bound, AcceptedAt: f.accepted, CreateOperation: f.registration.OperationID, Release: f.release}}, nil
}
func (f *heldFixture) AcceptDatabaseDelete(_ context.Context, c cloud.DatabaseCleanup, target cloud.DatabaseTarget, at time.Time) error {
	if f.failCommit || c != f.bound || target != f.registration.Target {
		return errors.New("acceptance not committed")
	}
	f.accepted = &at
	return nil
}
func (f *heldFixture) MergePatchCR(_ context.Context, _, _, _, ns, name string, patch map[string]any) (map[string]any, error) {
	app := f.apps[key(ns, name)]
	meta := app["metadata"].(map[string]any)
	if digStr(patch, "metadata", "uid") != meta["uid"] || digStr(patch, "metadata", "resourceVersion") != meta["resourceVersion"] {
		return nil, errCleanupIdentity
	}
	meta["finalizers"] = dig(patch, "metadata", "finalizers")
	meta["annotations"].(map[string]any)[cleanupOperation] = digStr(patch, "metadata", "annotations", cleanupOperation)
	meta["resourceVersion"] = meta["resourceVersion"].(string) + "1"
	return app, nil
}
func (f *heldFixture) DeleteHeldApplication(_ context.Context, ns, name, uid, revision string) error {
	meta := f.apps[key(ns, name)]["metadata"].(map[string]any)
	if f.bound.RowID == "" || uid != meta["uid"] || revision != meta["resourceVersion"] || !slices.Contains(meta["finalizers"].([]any), any(acceptanceFinalizer)) {
		return errCleanupIdentity
	}
	f.deletes++
	meta["deletionTimestamp"] = "2026-12-30T12:01:02Z"
	meta["deletionGracePeriodSeconds"] = float64(0)
	if f.loseReply {
		return errors.New("lost delete reply")
	}
	return nil
}

func heldDatabase(t *testing.T) (*heldFixture, *Service, *cloud.CloudResource) {
	t.Helper()
	inv, s, m, row := cleanupFixture(t, EnginePostgreSQL)
	target := cloud.DatabaseTarget{Target: "location", Epoch: "generation", ArgoNamespaceUID: "argo-uid"}
	f := &heldFixture{p8Inventory: inv, cleanupMemory: m, registration: cloud.DatabaseRegistration{RowID: row.ID, ProjectID: p8Project, ServiceID: p8Service, ExternalID: p8ID, Target: target, OperationID: "create-id", ArgoNamespace: s.cfg.ArgoNamespace, ApplicationUID: "application-1", MarkerUID: "marker-1", Engine: EnginePostgreSQL}}
	f.namespaces[s.cfg.ArgoNamespace] = map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": s.cfg.ArgoNamespace, "uid": target.ArgoNamespaceUID}}
	dig(f.secrets[key(NamespaceFor(p8Project), MarkerSecretName(p8ID))], "metadata", "annotations").(map[string]any)[createOperation] = f.registration.OperationID
	s.api = f
	s.SetCleanupStore(f)
	s.cfg.Lifecycle = &target
	return f, s, row
}

func TestDatabaseDeleteRecoversOriginalTimestamp(t *testing.T) {
	f, s, row := heldDatabase(t)
	f.loseReply = true
	if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err == nil || f.deletes != 1 || f.accepted != nil {
		t.Fatalf("lost reply: %v %d", err, f.deletes)
	}
	app := f.apps[key(s.cfg.ArgoNamespace, p8ID)]
	held := func() bool {
		return slices.Contains(dig(app, "metadata", "finalizers").([]any), any(acceptanceFinalizer))
	}
	f.failCommit = true
	if n, err := s.FinalizeAllOrphans(t.Context()); err == nil || n != 1 || !held() || f.deletes != 1 {
		t.Fatalf("failed commit: %d %v held=%t", n, err, held())
	}
	f.failCommit = false
	if n, err := s.FinalizeOrphans(t.Context(), p8Project); err != nil || n != 1 || held() || f.deletes != 1 || f.accepted == nil || f.accepted.Format(time.RFC3339) != "2026-12-30T12:01:02Z" {
		t.Fatalf("resume: %d %v accepted=%v", n, err, f.accepted)
	}
}

func TestDatabaseDeleteMissingAcceptance(t *testing.T) {
	for _, mode := range []string{"replacement", "wrong operation", "grace", "missing finalizer", "missing app"} {
		t.Run(mode, func(t *testing.T) {
			f, s, row := heldDatabase(t)
			f.loseReply = true
			if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err == nil {
				t.Fatal("expected lost reply")
			}
			k := key(s.cfg.ArgoNamespace, p8ID)
			meta := f.apps[k]["metadata"].(map[string]any)
			switch mode {
			case "replacement":
				meta["uid"] = "different"
			case "wrong operation":
				meta["annotations"].(map[string]any)[cleanupOperation] = "different"
			case "grace":
				meta["deletionGracePeriodSeconds"] = float64(120)
			case "missing finalizer":
				delete(meta, "finalizers")
			case "missing app":
				delete(f.apps, k)
			}
			if n, err := s.FinalizeAllOrphans(t.Context()); err == nil || n != 1 || f.deletes != 1 || f.accepted != nil {
				t.Fatalf("ambiguous: %d %v", n, err)
			}
		})
	}
}
