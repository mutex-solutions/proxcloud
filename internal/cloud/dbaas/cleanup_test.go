package dbaas

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type cleanupMemory struct {
	bound            cloud.DatabaseCleanup
	checks           []cloud.DatabaseServiceCheck
	bindErr, saveErr error
	onBind           func()
	onSave           func()
}

func (m *cleanupMemory) DatabaseRegistration(context.Context, *cloud.CloudResource) (*cloud.DatabaseRegistration, error) {
	return nil, nil
}

func (m *cleanupMemory) BindDatabaseCleanup(_ context.Context, c cloud.DatabaseCleanup, _ cloud.DatabaseTarget) (cloud.DatabaseCleanup, error) {
	if m.bindErr != nil {
		return cloud.DatabaseCleanup{}, m.bindErr
	}
	if m.onBind != nil {
		m.onBind()
	}
	if m.bound.RowID != "" {
		c.OperationID = m.bound.OperationID
		if c != m.bound {
			return cloud.DatabaseCleanup{}, errCleanupIdentity
		}
	}
	m.bound = c
	return c, nil
}

func (m *cleanupMemory) RecordDatabaseServiceCheck(_ context.Context, c cloud.DatabaseServiceCheck) error {
	if c.DatabaseCleanup != m.bound {
		return errCleanupIdentity
	}
	if m.saveErr != nil {
		return m.saveErr
	}
	m.checks = append(m.checks, c)
	if m.onSave != nil {
		m.onSave()
	}
	return nil
}

func cleanupFixture(t *testing.T, engine string) (*p8Inventory, *Service, *cleanupMemory, *cloud.CloudResource) {
	t.Helper()
	f, s := p8Fixture(t, engine, false)
	marker := f.secrets[key(NamespaceFor(p8Project), MarkerSecretName(p8ID))]
	marker["metadata"].(map[string]any)["uid"] = "marker-1"
	spec := testSpec(engine, s.cfg.Engines[engine].Default)
	spec.ID = p8ID
	app := BuildApplication(s.cfg, spec, s.serviceID, "", BuildValues(s.cfg, spec))
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "application-1", "2"
	f.apps[key(s.cfg.ArgoNamespace, p8ID)] = app
	m := &cleanupMemory{}
	s.SetCleanupStore(m)
	f.ops = nil
	return f, s, m, &cloud.CloudResource{Type: cloud.TypeDatabaseCluster, ID: "row", ExternalID: p8ID, ServiceID: p8Service, ProjectID: p8Project}
}

func TestDatabaseCleanupReceipt(t *testing.T) {
	for _, engine := range []string{EnginePostgreSQL, EngineKafka} {
		t.Run(engine, func(t *testing.T) {
			f, s, store, row := cleanupFixture(t, engine)
			if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err != nil {
				t.Fatal(err)
			}
			if store.bound.ApplicationUID != "application-1" || store.bound.MarkerUID != "marker-1" || store.bound.OperationID == "" || store.bound.RowID != row.ID {
				t.Fatalf("subject: %+v", store.bound)
			}
			ops := slices.Clone(f.ops)
			if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err != nil || !slices.Equal(ops, f.ops) {
				t.Fatalf("duplicate delete: %v %v", err, f.ops)
			}
			// Simulate a restart. Only the provider objects and store survive.
			s = NewWithAPI(f, testConfig(), p8Service)
			s.SetCleanupStore(store)
			name := f.putService(p8ID, "-ro-lb", "LoadBalancer", false)
			if engine == EngineKafka {
				delete(f.services, key(NamespaceFor(p8Project), name))
				name = f.putService(p8ID, "-pool-external-7", "LoadBalancer", true)
			}
			if n, err := s.FinalizeAllOrphans(t.Context()); err != nil || n != 1 || len(store.checks) != 0 {
				t.Fatalf("live Service: %d %v", n, err)
			}
			delete(f.services, key(NamespaceFor(p8Project), name))
			store.saveErr = errors.New("archive not committed")
			if n, err := s.FinalizeOrphans(t.Context(), p8Project); n != 1 || !errors.Is(err, store.saveErr) {
				t.Fatalf("store error: %d %v", n, err)
			}
			if marker, auth, ns := f.cleanupState(); !marker || !auth || !ns {
				t.Fatal("reaped on failed commit")
			}
			store.saveErr = nil
			f.failDelete[MarkerSecretName(p8ID)] = true
			if n, err := s.FinalizeAllOrphans(t.Context()); n != 1 || err == nil || len(store.checks) != 1 {
				t.Fatalf("marker delete failure: %d %v", n, err)
			}
			check := store.checks[0]
			if check.DatabaseCleanup != store.bound || check.MarkerRevision != "11" || check.ObservedAt.IsZero() {
				t.Fatalf("check: %+v", check)
			}
			delete(f.failDelete, MarkerSecretName(p8ID))
			if n, err := s.FinalizeAllOrphans(t.Context()); n != 0 || err != nil || len(store.checks) != 2 {
				t.Fatalf("retry: %d %v", n, err)
			}
			if marker, auth, ns := f.cleanupState(); marker || auth || ns {
				t.Fatal("cleanup stranded")
			}
		})
	}
}

func TestDatabaseCleanupFences(t *testing.T) {
	for _, mode := range []string{"bind failed", "wrong project", "marker changed", "app changed", "wrong service"} {
		t.Run(mode, func(t *testing.T) {
			f, s, m, row := cleanupFixture(t, EnginePostgreSQL)
			app := f.apps[key(s.cfg.ArgoNamespace, p8ID)]["metadata"].(map[string]any)
			sec := f.secrets[key(NamespaceFor(p8Project), MarkerSecretName(p8ID))]["metadata"].(map[string]any)
			switch mode {
			case "bind failed":
				m.bindErr = errors.New("uncertain commit")
			case "wrong project":
				row.ProjectID = "other"
			case "marker changed":
				m.onBind = func() { sec["resourceVersion"] = "9" }
			case "app changed":
				m.onBind = func() { app["uid"] = "replacement" }
			case "wrong service":
				app["labels"].(map[string]any)[LabelService] = "other"
			}
			if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err == nil || slices.Contains(f.ops, "delapp:"+p8ID) {
				t.Fatalf("unsafe delete: %v %v", err, f.ops)
			}
		})
	}
}

// A marker that was removed by hand is made again for the delete of the row's own Application, and of no other one.
func TestDeleteWithoutAMarker(t *testing.T) {
	for _, mode := range []string{"", "another project's application", "registered"} {
		t.Run(mode, func(t *testing.T) {
			f, s, store, row := cleanupFixture(t, EnginePostgreSQL)
			name := key(NamespaceFor(p8Project), MarkerSecretName(p8ID))
			delete(f.secrets, name)
			app := f.apps[key(s.cfg.ArgoNamespace, p8ID)]
			switch mode {
			case "another project's application":
				appValues(app)["proxcloud"].(map[string]any)["projectId"] = "other"
			case "registered":
				app["metadata"].(map[string]any)["annotations"] = map[string]any{createOperation: "operation"}
			}
			err := s.DeleteDatabaseRow(t.Context(), p8Project, row)
			if mode != "" {
				if err == nil || f.secrets[name] != nil || slices.Contains(f.ops, "delapp:"+p8ID) {
					t.Fatalf("not refused: %v %v", err, f.ops)
				}
				return
			}
			marker := f.secrets[name]
			if err != nil || !slices.Contains(f.ops, "delapp:"+p8ID) || digStr(marker, "metadata", "annotations", AnnotationEngine) != EnginePostgreSQL ||
				digStr(marker, "metadata", "annotations", AnnotationDeleteRequested) == "" || store.bound.MarkerUID != digStr(marker, "metadata", "uid") {
				t.Fatalf("delete: %v, marker %v, did %v", err, marker, f.ops)
			}
			// The sweep finishes it like every other delete.
			if n, err := s.FinalizeAllOrphans(t.Context()); err != nil || n != 0 || f.secrets[name] != nil || len(store.checks) != 1 {
				t.Fatalf("sweep: %d pending, %v, marker %v", n, err, f.secrets[name])
			}
		})
	}
}

type delayedMarker struct{ *p8Inventory }

func (d delayedMarker) DeleteCoreRevision(context.Context, string, string, string, string) error {
	return nil // Kubernetes accepted the delete but a finalizer still holds it.
}

func TestDatabaseCleanupRechecks(t *testing.T) {
	for _, mode := range []string{"changed marker", "changed operation", "replacement", "terminating replacement", "marker finalizer", "no store", "reader returned"} {
		t.Run(mode, func(t *testing.T) {
			f, s, store, row := cleanupFixture(t, EnginePostgreSQL)
			appKey := key(s.cfg.ArgoNamespace, p8ID)
			app := f.apps[appKey]
			if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err != nil {
				t.Fatal(err)
			}
			f.ops = nil
			marker := f.secrets[key(NamespaceFor(p8Project), MarkerSecretName(p8ID))]["metadata"].(map[string]any)
			meta := app["metadata"].(map[string]any)
			meta["uid"] = "other-app"
			switch mode {
			case "changed marker":
				store.onSave = func() { marker["resourceVersion"] = "88" }
			case "changed operation":
				marker["annotations"].(map[string]any)[cleanupOperation] = "other"
			case "replacement":
				store.onSave = func() { f.apps[appKey] = app }
			case "reader returned":
				store.onSave = func() { f.putService(p8ID, "-ro-lb", "LoadBalancer", false) }
			case "terminating replacement":
				meta["deletionTimestamp"] = "2026-12-30T05:00:00Z"
				f.apps[appKey] = app
			case "marker finalizer":
				s.api = delayedMarker{f}
			case "no store":
				s.SetCleanupStore(nil)
			}
			n, err := s.FinalizeAllOrphans(t.Context())
			markerKept, _, namespace := f.cleanupState()
			if n != 1 || !markerKept || !namespace || mode != "marker finalizer" && len(f.ops) != 0 {
				t.Fatalf("pending=%d error=%v marker=%v namespace=%v ops=%v", n, err, markerKept, namespace, f.ops)
			}
		})
	}
}

// A portal database restored to before the delete has no binding, so the sweep refuses the marker. The repair of
// docs/managed-dbaas.md takes the four notes of the binding off; the sweep then finishes the delete by the notes that
// stay: the secrets go, and the backups get their day.
func TestDatabaseCleanupAfterARestoredPortal(t *testing.T) {
	f, s, store, row := cleanupFixture(t, EnginePostgreSQL)
	var expired []string
	s.cfg.ExpireBackups = func(_ context.Context, _ string, folders []string, _ time.Time) error {
		expired = append(expired, folders...)
		return nil
	}
	if err := s.DeleteDatabaseRow(t.Context(), p8Project, row); err != nil {
		t.Fatal(err)
	}
	store.bound = cloud.DatabaseCleanup{}
	notes := f.secrets[key(NamespaceFor(p8Project), MarkerSecretName(p8ID))]["metadata"].(map[string]any)["annotations"].(map[string]any)
	notes[AnnotationBackupRetention] = "7"
	if n, err := s.FinalizeAllOrphans(t.Context()); n != 1 || err == nil || len(expired) != 0 {
		t.Fatalf("a marker that the store does not know: %d pending, %v, %v", n, err, expired)
	}
	if marker, auth, ns := f.cleanupState(); !marker || !auth || !ns {
		t.Fatal("reaped without its archive")
	}
	for _, note := range []string{"proxcloud.io/cleanup-row", "proxcloud.io/cleanup-operation", "proxcloud.io/cleanup-application-uid", "proxcloud.io/cleanup-marker-uid"} {
		if notes[note] == nil {
			t.Fatalf("no note %s", note)
		}
		delete(notes, note)
	}
	if n, err := s.FinalizeAllOrphans(t.Context()); n != 0 || err != nil || len(expired) == 0 {
		t.Fatalf("after the repair: %d pending, %v, %v", n, err, expired)
	}
	if marker, auth, ns := f.cleanupState(); marker || auth || ns {
		t.Fatal("cleanup stranded")
	}
}
