//go:build integration

package integration

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type drainedDatabaseCluster struct{ dbKube }

func (*drainedDatabaseCluster) ListSecrets(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (*drainedDatabaseCluster) GetNamespace(context.Context, string) (map[string]any, error) {
	return nil, nil
}

func TestDbaasBackupTeardownRetriesPolicyRemoval(t *testing.T) {
	t.Run("platform store", func(t *testing.T) { backupTeardownRetries(t, "cnpg-backup-p1", true) })
	t.Run("operator store", func(t *testing.T) { backupTeardownRetries(t, "cnpg-backup-p1-db", false) })
}

func backupTeardownRetries(t *testing.T, backupUser string, platformManaged bool) {
	ctx := t.Context()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	const adminAccess, adminSecret = "fixture-internal-admin-access", "fixture-internal-admin-secret"
	const projectID, neighborID, serviceID = "p1", "p2", "db"
	var userRemovals, policyRemovals atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/rustfs/admin/v3/remove-user" && q.Get("accessKey") == backupUser:
			if userRemovals.Add(1) == 1 {
				w.WriteHeader(http.StatusNoContent)
			} else {
				http.Error(w, "no such user", http.StatusNotFound)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/rustfs/admin/v3/remove-canned-policy" && q.Get("name") == backupUser:
			if policyRemovals.Add(1) == 1 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			t.Errorf("teardown made an unexpected internal-store request: %s %q", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(store.Close)

	mustInsert(t, db, "externalService", pgdoc.M{"_id": serviceID, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dbaas", "region": "r1", "platformInstallationId": "fixture-install",
			"database": pgdoc.M{"backup": pgdoc.M{"platformManaged": platformManaged, "bucket": "fixture-backups", "prefix": "projects",
				"endpoint": "http://objectstore-internal-svc.store-internal.svc.cluster.local:9000", "storeNamespace": "store-internal", "adminApiUrl": store.URL}}},
		"secret": pgdoc.M{"backupAdminAccessKey": enc.Encrypt(adminAccess), "backupAdminSecretKey": enc.Encrypt(adminSecret)}})
	mustInsert(t, db, "project", pgdoc.M{"_id": projectID, "status": project.StatusDeleteInProgress,
		"services": []pgdoc.M{{"serviceId": serviceID, "provider": "dbaas", "region": "r1"}}})
	creds := dbaascred.New(db, enc)
	for _, id := range []string{projectID, neighborID} {
		if err := creds.Save(ctx, &dbaascred.Credential{ProjectID: id, ServiceID: serviceID, AccessKey: "cnpg-backup-" + id, SecretKey: "fixture-project-secret-" + id}); err != nil {
			t.Fatal(err)
		}
	}

	bills, users := billing.NewRepo(db), user.NewRepo(db)
	projects := project.NewService(project.NewRepo(db), org.NewRepo(db), bills, users, nil)
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	h := project.NewHandler(projects, nil, nil, users, nil, bills, cloud.NewRepo(db), services, nil, nil, "r1")
	h.SetDbaasCreds(creds)
	h.SetDbaas(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(&drainedDatabaseCluster{}, es.DbaasConfig(), es.ID), nil
	})

	var logs bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })
	checkState := func(status string, hasCredential bool) {
		t.Helper()
		p, err := projects.GetProjectByID(ctx, projectID)
		if err != nil || p == nil || p.Status != status {
			t.Fatalf("project did not reach %s: %v", status, err)
		}
		credential, err := creds.Get(ctx, projectID, serviceID)
		if err != nil || (credential != nil) != hasCredential {
			t.Fatalf("credential presence: want %v, error %v", hasCredential, err)
		}
	}
	if err := h.TeardownProject(ctx, projectID); err == nil {
		t.Fatal("teardown succeeded before the backup policy was removed")
	}
	if !bytes.Contains(logs.Bytes(), []byte("teardown: remove dbaas backup user")) {
		t.Fatal("teardown did not log the backup user removal failure")
	}
	checkState(project.StatusDeleteInProgress, true)
	if err := h.TeardownProject(ctx, projectID); err != nil {
		t.Fatalf("teardown did not retry the policy after the user was gone: %v", err)
	}
	checkState(project.StatusDeleted, false)
	if userRemovals.Load() != 2 || policyRemovals.Load() != 2 {
		t.Fatalf("user and policy removals = %d and %d; want two each", userRemovals.Load(), policyRemovals.Load())
	}
	if neighbor, err := creds.Get(ctx, neighborID, serviceID); err != nil || neighbor == nil {
		t.Fatal("teardown did not preserve the other project's credential")
	}
	for _, private := range []string{adminAccess, adminSecret, "fixture-project-secret-"} {
		if bytes.Contains(logs.Bytes(), []byte(private)) {
			t.Fatal("teardown logged a backup credential")
		}
	}
}

// An apply deletes both stores and then stops, before stage register: the databases of the platform still answer, and the
// deletion of a project does not wait for the user it had on the store that is gone. An outage of that store is waited for.
func TestDbaasTeardownAfterTheBackupStoreIsDeleted(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	var asked atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.Error(w, "no backend", http.StatusServiceUnavailable)
	}))
	t.Cleanup(internal.Close)
	backup := pgdoc.M{"backup": pgdoc.M{"platformManaged": true, "bucket": "fixture-backups", "prefix": "projects",
		"endpoint": "http://objectstore-internal-svc.store-internal.svc.cluster.local:9000", "storeNamespace": "store-internal", "adminApiUrl": internal.URL}}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "db", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dbaas", "region": "r1", "platformInstallationId": "pi-1", "database": backup},
		"secret": pgdoc.M{"kubeconfig": enc.Encrypt("k"), "backupAdminAccessKey": enc.Encrypt("a"), "backupAdminSecretKey": enc.Encrypt("s")}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s3", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
		"config": pgdoc.M{"provider": platformlife.StoreProvider, "platformInstallationId": "pi-1"}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": project.StatusDeleteInProgress, "services": []pgdoc.M{{"serviceId": "db", "provider": "dbaas", "region": "r1"}}})
	creds := dbaascred.New(db, enc)
	for _, id := range []string{"p1", "p2"} {
		if err := creds.Save(ctx, &dbaascred.Credential{ProjectID: id, ServiceID: "db", AccessKey: "a", SecretKey: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	bills, users := billing.NewRepo(db), user.NewRepo(db)
	projects := project.NewService(project.NewRepo(db), org.NewRepo(db), bills, users, nil)
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	h := project.NewHandler(projects, nil, nil, users, nil, bills, cloud.NewRepo(db), services, nil, nil, "r1")
	h.SetDbaasCreds(creds)
	finalized := 0
	h.SetDbaas(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		finalized++
		return dbaas.NewWithAPI(&drainedDatabaseCluster{}, es.DbaasConfig(), es.ID), nil
	})
	operator := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()), services, "", "", "")

	if err := h.TeardownProject(ctx, "p1"); err == nil || asked.Load() == 0 {
		t.Fatalf("in an outage of the store: %v, %d calls", err, asked.Load())
	}
	if c, err := creds.Get(ctx, "p1", "db"); err != nil || c == nil {
		t.Fatalf("in an outage of the store its user is forgotten (%v)", err)
	}

	if err := operator.PlatformDataGone(ctx, "pi-1", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	es, err := services.Get(ctx, "db")
	if err != nil {
		t.Fatal(err)
	}
	if cfg := es.DbaasConfig(); es.IsDisabled() || cfg.Backup.PlatformManaged || cfg.Backup.AdminAccessKey != "" || cfg.Backup.AdminSecretKey != "" || cfg.Kubeconfig == "" {
		t.Fatalf("the database provider after the stores went: %s %+v", es.Status, cfg.Backup)
	}
	if _, gone := es.DataGoneSince(); gone {
		t.Fatal("the databases went with the stores")
	}
	asked.Store(0)
	finalized = 0
	if err := h.TeardownProject(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if p, err := projects.GetProjectByID(ctx, "p1"); err != nil || p.Status != project.StatusDeleted || asked.Load() != 0 || finalized == 0 {
		t.Fatalf("project %+v (%v), %d calls to the store that is gone, databases asked %d times", p, err, asked.Load(), finalized)
	}
	for _, id := range []string{"p1", "p2"} {
		if c, err := creds.Get(ctx, id, "db"); err != nil || c != nil {
			t.Errorf("%s has a user left on the store that is gone (%v)", id, err)
		}
	}
}
