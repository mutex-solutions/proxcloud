package dbaas

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// What the portal does for a MariaDB database beside its chart: the root password of a restored one, passwords that the
// operator follows, and the volumes of a deleted one. test/mariadb/drill.py (portal) runs the same code against the
// operator.

func labelled(api *fakeAPI, secret string) bool {
	labels, _ := dig(api.secrets[key("pc-db-p1", secret)], "metadata", "labels").(map[string]any)
	_, has := labels[labelMariaDBWatch]
	return has && labels[LabelManagedBy] == ManagedByValue && labels[LabelProject] == "p1"
}

func TestMariaDBRestoreTakesTheRootPassword(t *testing.T) {
	svc, api, _, spec := mariaFixture(t, true, "0.6.4", fileMonday)
	password := func(id string) string { return string(api.secretData[key("pc-db-p1", RootSecretName(id))]["password"]) }
	own := password(spec.ID)
	if len(own) < 20 || own == string(api.secretData[key("pc-db-p1", AuthSecretName(spec.ID))]["password"]) {
		t.Fatalf("a new database has the root password %q", own)
	}
	if at := slices.Index(api.ops, "secret:"+RootSecretName(spec.ID)); at < 0 || at > slices.Index(api.ops, "app:"+spec.ID) {
		t.Fatalf("the operator makes a password of its own when it comes first: %q", api.ops)
	}

	values := appValues(api.apps[key("argocd", spec.ID)])
	next := spec
	next.ID, next.RestoreFrom = "pc-d-abc12346", &RestoreSource{SourceID: spec.ID}
	restore := func() (int, string) {
		t.Helper()
		before := len(api.ops)
		_, err := svc.CreateDatabase(t.Context(), next)
		if err == nil {
			return 0, ""
		}
		var refused *httpx.HTTPError
		if !errors.As(err, &refused) || len(api.ops) != before {
			t.Fatalf("answered %v and wrote %q", err, api.ops[before:])
		}
		return refused.Status, err.Error()
	}

	// A backup of one instance cannot start three. The row says so before anybody asks.
	next.Replicas = 3
	if code, text := restore(); code != http.StatusBadRequest || !strings.Contains(text, "into 1 instance only, not into 3") {
		t.Errorf("one instance into three: %d %s", code, text)
	}
	row := func() any {
		return databaseData(api.apps[key("argocd", spec.ID)], &databaseSource{svc: svc, projectID: "p1", dbID: spec.ID})["database"].(map[string]any)["restore_max_replicas"]
	}
	if row() != 1 {
		t.Errorf("the row of one instance says %v", row())
	}
	next.Replicas = 1
	if code, text := restore(); code != 0 {
		t.Fatalf("one instance into one: %d %s", code, text)
	}
	if password(next.ID) != own || password(spec.ID) != own {
		t.Errorf("the copy has the root password %q, its source %q", password(next.ID), own)
	}

	// Three into three, and into one.
	values["instances"] = 3
	api.apps[key("argocd", spec.ID)]["metadata"].(map[string]any)["annotations"].(map[string]any)[AnnotationInstances] = "3"
	if row() != nil {
		t.Errorf("the row of three instances says %v", row())
	}
	for i, n := range []int{3, 1} {
		next.ID, next.Replicas = []string{"pc-d-abc12347", "pc-d-abc12348"}[i], n
		if code, text := restore(); code != 0 || password(next.ID) != own {
			t.Errorf("three instances into %d: %d %s", n, code, text)
		}
	}

	// The source goes between the check and the create. One instance needs its password only.
	delete(api.apps, key("argocd", spec.ID))
	next.ID, next.Replicas = "pc-d-abc12349", 1
	if code, text := restore(); code != 0 || password(next.ID) != own {
		t.Errorf("from a source that is just gone: %d %s", code, text)
	}
	next.ID, next.Replicas = "pc-d-abc1234a", 3
	if code, text := restore(); code != http.StatusConflict || !strings.Contains(text, "gone") {
		t.Errorf("three instances from a source that is just gone: %d %s", code, text)
	}
	for _, data := range []map[string][]byte{{}, nil} {
		if api.secretData[key("pc-db-p1", RootSecretName(spec.ID))] = data; data == nil {
			delete(api.secretData, key("pc-db-p1", RootSecretName(spec.ID)))
		}
		next.Replicas = 1
		if code, text := restore(); code != http.StatusConflict || !strings.Contains(text, "only while the database it was taken from exists") {
			t.Errorf("without the source's password: %d %s", code, text)
		}
	}

	if row := databaseData(BuildApplication(svc.cfg, testSpec(EnginePostgreSQL, "17"), "test", "0.6.4", BuildValues(svc.cfg, testSpec(EnginePostgreSQL, "17"))), &databaseSource{})["database"].(map[string]any); row["restore_max_replicas"] != nil {
		t.Errorf("a PostgreSQL row says %v", row["restore_max_replicas"])
	}
}

// The operator follows a password only in a Secret with its label; a database from before has none until the next reset.
func TestMariaDBPasswordsAreFollowed(t *testing.T) {
	svc, api, _, spec := mariaFixture(t, true, "0.6.4")
	auth, user := AuthSecretName(spec.ID), UserSecretName(spec.ID, "shop")
	if _, err := svc.SetAccess(t.Context(), "p1", spec.ID, EngineMariaDB, []DBDatabase{{Name: "shop"}}, []DBUser{{Name: "shop", Databases: []string{"shop"}}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !labelled(api, auth) || !labelled(api, user) || labelled(api, RootSecretName(spec.ID)) {
		t.Errorf("at create: app %t, user %t, root %t", labelled(api, auth), labelled(api, user), labelled(api, RootSecretName(spec.ID)))
	}
	for _, name := range []string{auth, user} {
		delete(api.secrets[key("pc-db-p1", name)]["metadata"].(map[string]any)["labels"].(map[string]any), labelMariaDBWatch)
	}
	password, err := svc.ResetPassword(t.Context(), "p1", spec.ID, EngineMariaDB)
	if err != nil || string(api.secretData[key("pc-db-p1", auth)]["password"]) != password || !labelled(api, auth) {
		t.Errorf("reset of app: %v, labelled %t", err, labelled(api, auth))
	}
	password, err = svc.ResetUserPassword(t.Context(), "p1", spec.ID, "shop")
	if err != nil || string(api.secretData[key("pc-db-p1", user)]["password"]) != password || !labelled(api, user) {
		t.Errorf("reset of a user: %v, labelled %t", err, labelled(api, user))
	}
	if _, err := svc.ResetPassword(t.Context(), "p1", "pc-d-0abc1234", EngineMariaDB); err == nil || !strings.Contains(err.Error(), "not ready yet") {
		t.Errorf("without the Secret: %v", err)
	}
	if _, has := svc.passwordLabels("p1", EngineValkey)[labelMariaDBWatch]; has {
		t.Error("another engine's Secret has the label")
	}
}

// syncedInstances is one entry of an Application's history: what ArgoCD applied at a time.
func syncedInstances(id, instances int, at string) map[string]any {
	return map[string]any{"id": float64(id), "deployedAt": at, "source": map[string]any{"helm": map[string]any{
		"valuesObject": map[string]any{"engine": EngineMariaDB, "engineVersion": "11.8", "instances": float64(instances)}}}}
}

// A database from before v0.18.0 may have been scaled. The instances it had when the file was made decide, not today's. ArgoCD
// remembers only syncs that succeeded, and one that failed may have scaled the database all the same.
func TestMariaDBRestoreGoesByTheFile(t *testing.T) {
	const before, day, morning, after = "2026-12-20T02:00:00Z", "2026-12-21T02:00:00Z", "2026-12-22T09:30:00Z", "2026-12-23T02:00:00Z"
	up := []any{syncedInstances(0, 1, "2026-12-19T10:00:00Z"), syncedInstances(1, 3, "2026-12-22T09:00:00Z")}
	down := []any{syncedInstances(0, 3, "2026-12-19T10:00:00Z"), syncedInstances(1, 1, "2026-12-22T09:00:00Z")}
	alone, twice := down[:1], []any{down[0], syncedInstances(1, 3, "2026-12-22T09:00:00Z")}
	cut := []any{syncedInstances(7, 3, "2026-12-21T01:30:00Z"), syncedInstances(8, 3, "2026-12-22T09:00:00Z")}
	back := []any{down[0], down[1], syncedInstances(2, 3, "2026-12-23T09:00:00Z")}
	for _, tc := range []struct {
		name    string
		history []any
		made    string
		now     int
		at      string
		want    int
	}{
		{"one, before it got three", up, "", 3, day, 1},
		{"while it got three", up, "", 3, morning, 1},
		{"three, after it had one", up, "", 3, after, 0},
		{"before a sync with one, which may have failed for days", down, "", 1, day, 1},
		{"while it got one", down, "", 1, "2026-12-22T08:30:00Z", 1},
		{"one, after it had three", down, "", 1, after, 1},
		{"scaled to one, and no sync succeeded since", alone, "", 1, after, 1},
		{"three all the time, one sync", alone, "", 3, after, 0},
		{"three all the time, between two syncs", twice, "", 3, day, 0},
		{"scaled to one after the next sync with three", twice, "", 1, day, 0},
		{"to one and back, before the one", back, "", 3, day, 1},
		{"to one and back, while it got one", back, "", 3, "2026-12-22T08:30:00Z", 1},
		{"to one and back, while it had one", back, "", 3, morning, 1},
		{"to one and back, after that", back, "", 3, "2026-12-24T09:00:00Z", 0},
		{"three from the start, in its first minutes", []any{syncedInstances(0, 3, day)}, "", 3, "2026-12-21T02:05:00Z", 0},
		{"before all that ArgoCD remembers", cut, "", 3, before, 1},
		{"at the edge of what it remembers", cut, "", 3, day, 1},
		{"after that", cut, "", 3, morning, 0},
		{"nothing known", nil, "", 3, after, 1},
		{"made with three since v0.18.0", cut, "3", 3, before, 0},
		{"made with one since v0.18.0", nil, "1", 1, after, 1},
		{"a number that is not the one it was made with", nil, "3", 1, after, 1},
	} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		app := map[string]any{"metadata": map[string]any{"annotations": map[string]any{AnnotationInstances: tc.made}},
			"spec": map[string]any{"source": syncedInstances(0, tc.now, "")["source"]}, "status": map[string]any{"history": tc.history}}
		if got := mariaDBRestoreLimit(app, at); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}

	// Through the list of backups, the row and the create.
	svc, api, store, spec := mariaFixture(t, true, "0.6.4", "physicalbackup-20261221020000.xb.gz", "physicalbackup-20261223020000.xb.gz")
	app := api.apps[key("argocd", spec.ID)]
	delete(app["metadata"].(map[string]any)["annotations"].(map[string]any), AnnotationInstances)
	appValues(app)["instances"], app["status"] = 3, map[string]any{"history": up}
	files, err := svc.ListBackups(t.Context(), "p1", spec.ID, EngineMariaDB)
	if err != nil || len(files) != 2 || files[0]["restoreMaxReplicas"] != nil || files[1]["restoreMaxReplicas"] != 1 {
		t.Errorf("the list says %v (%v)", files, err)
	}
	if rows, err := svc.SyncProvider("r1", "p1").List(t.Context()); err != nil || rows[0].Data["database"].(map[string]any)["restore_max_replicas"] != nil {
		t.Errorf("the row of a database whose newest backup is of three instances: %v (%v)", rows, err)
	}
	store.keys = store.keys[:1] // now the newest one is from before it got three
	if rows, err := svc.SyncProvider("r1", "p1").List(t.Context()); err != nil || rows[0].Data["database"].(map[string]any)["restore_max_replicas"] != 1 {
		t.Errorf("the row of a database whose newest backup is of one instance: %v (%v)", rows, err)
	}
	next := spec
	next.Replicas = 3
	for i, file := range []string{"physicalbackup-20261221020000.xb.gz", "physicalbackup-20261223020000.xb.gz"} {
		next.ID, next.RestoreFrom = fmt.Sprintf("pc-d-abc1235%d", i), &RestoreSource{SourceID: spec.ID, BackupName: file}
		before := len(api.ops)
		_, err := svc.CreateDatabase(t.Context(), next)
		if refused := err != nil && strings.Contains(err.Error(), "into 1 instance only, not into 3"); refused != (i == 0) || refused && len(api.ops) != before {
			t.Errorf("%s into three: %v, wrote %q", file, err, api.ops[before:])
		}
	}
}

// A database that was just deleted can be restored until the sweep has taken its password.
func TestMariaDBRestoreAfterTheDelete(t *testing.T) {
	svc, api, _, spec := mariaFixture(t, true, "0.6.4", fileMonday)
	svc.finalizeGrace = 0
	three := spec
	three.ID, three.Replicas = "pc-d-0abc1234", 3
	if _, err := svc.CreateDatabase(t.Context(), three); err != nil {
		t.Fatal(err)
	}
	n := 0
	check := func(source DatabaseSpec, replicas int) (bool, error) {
		t.Helper()
		n++
		next := spec
		next.ID, next.Replicas = fmt.Sprintf("pc-d-000000%02d", n), replicas
		next.RestoreFrom = &RestoreSource{SourceID: source.ID, BackupName: fileMonday}
		ok, err := svc.CheckRestoreSource(t.Context(), "test", next, "")
		if err != nil {
			t.Fatal(err)
		}
		before := len(api.ops)
		_, err = svc.CreateDatabase(t.Context(), next)
		if err != nil && len(api.ops) != before {
			t.Errorf("refused, and wrote %q", api.ops[before:])
		}
		return ok, err
	}
	for _, source := range []DatabaseSpec{spec, three} {
		meta := api.apps[key("argocd", source.ID)]["metadata"].(map[string]any)
		meta["uid"], meta["resourceVersion"], meta["managedFields"] = "u-"+source.ID, "7", []any{"many"}
		for range 2 { // the second finds no Application, and must not take away what the first wrote
			if err := svc.DeleteDatabase(t.Context(), "p1", source.ID); err != nil {
				t.Fatal(err)
			}
		}
		if kept := string(api.secretData[key("pc-db-p1", MarkerSecretName(source.ID))][markerApplication]); kept == "" || strings.Contains(kept, "managedFields") {
			t.Fatalf("the marker keeps %q", kept)
		}
		app := map[string]any{} // as ArgoCD has it while it is still busy with the delete
		if err := json.Unmarshal(api.secretData[key("pc-db-p1", MarkerSecretName(source.ID))][markerApplication], &app); err != nil {
			t.Fatal(err)
		}
		app["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-22T10:00:00Z"
		api.apps[key("argocd", source.ID)] = app
		for _, state := range []string{"being deleted", "deleted"} {
			if ok, err := check(source, 1); !ok || err != nil {
				t.Errorf("one with %d instances, %s, into one: %t, %v", source.Replicas, state, ok, err)
			}
			if ok, err := check(source, 3); !ok || (err == nil) != (source.Replicas == 3) {
				t.Errorf("one with %d instances, %s, into three: %t, %v", source.Replicas, state, ok, err)
			}
			delete(api.apps, key("argocd", source.ID))
		}
	}
	other := spec
	other.ID, other.ProjectID, other.RestoreFrom = "pc-d-00000099", "p2", &RestoreSource{SourceID: spec.ID}
	if ok, err := svc.CheckRestoreSource(t.Context(), "test", other, ""); ok || err != nil {
		t.Errorf("another project may restore it: %t, %v", ok, err)
	}
	if pending, err := svc.FinalizeOrphans(t.Context(), "p1"); pending != 0 || err != nil {
		t.Fatal(pending, err)
	}
	for _, source := range []DatabaseSpec{spec, three} {
		if ok, err := check(source, 1); ok || err == nil {
			t.Errorf("after the sweep: %t, %v", ok, err)
		}
	}
}

func TestDeletedMariaDBVolumes(t *testing.T) {
	const gone, kept = "pc-d-abc12345", "pc-d-0abc1234"
	forbidden := &kamajik8s.APIError{Status: http.StatusForbidden}
	// Two databases of a project, the first with three volumes and the second with one.
	setup := func(t *testing.T) (*Service, *fakeAPI) {
		svc, api, _, spec := mariaFixture(t, true, "0.6.4")
		svc.finalizeGrace = 0
		spec.ID = kept
		if _, err := svc.CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		api.pvcs = map[string]map[string]any{}
		for _, claim := range []string{"storage-" + gone + "-0", "storage-" + gone + "-1", "storage-" + gone + "-2", "storage-" + kept + "-0"} {
			api.pvcs[key("pc-db-p1", claim)] = map[string]any{"metadata": map[string]any{"name": claim, "uid": "uid-" + claim}}
		}
		for _, id := range []string{gone, kept} { // the operator's, without our labels
			api.secrets[key("pc-db-p1", id+"-repl-password")] = map[string]any{"metadata": map[string]any{"name": id + "-repl-password", "namespace": "pc-db-p1"}}
		}
		return svc, api
	}
	left := func(api *fakeAPI, id string) (claims, secrets int) {
		for k := range api.pvcs {
			if strings.HasPrefix(k, "pc-db-p1/storage-"+id) {
				claims++
			}
		}
		for k := range api.secrets {
			if strings.HasPrefix(k, "pc-db-p1/"+id) {
				secrets++
			}
		}
		return claims, secrets
	}
	sweep := func(t *testing.T, svc *Service, want int) {
		t.Helper()
		if pending, err := svc.FinalizeOrphans(t.Context(), "p1"); pending != want || (err != nil) != (want > 0) {
			t.Fatalf("sweep: %d pending, %v", pending, err)
		}
	}
	const all = 5 // marker, auth, root, backup credentials, and the operator's

	t.Run("asked for", func(t *testing.T) {
		svc, api := setup(t)
		var finalizers any
		api.onDelete = func(app string) error {
			finalizers = dig(api.apps[key("argocd", app)], "metadata", "finalizers")
			return nil
		}
		if err := svc.DeleteDatabase(t.Context(), "p1", gone); err != nil {
			t.Fatal(err)
		}
		if at := slices.Index(api.ops, "patchsecret:"+MarkerSecretName(gone)); at < 0 || at > slices.Index(api.ops, "delapp:"+gone) {
			t.Fatalf("the wish is not noted before the delete: %q", api.ops)
		}
		if !reflect.DeepEqual(finalizers, []any{"resources-finalizer.argocd.argoproj.io/background"}) {
			t.Fatalf("ArgoCD waits for ever for a ClusterRoleBinding of three instances: %v", finalizers)
		}
		api.failDelete[RootSecretName(gone)] = true
		sweep(t, svc, 1) // the marker drives the next try
		delete(api.failDelete, RootSecretName(gone))
		sweep(t, svc, 0)
		if c, s := left(api, gone); c != 0 || s != 0 {
			t.Errorf("%d volumes and %d secrets are left", c, s)
		}
		if c, s := left(api, kept); c != 1 || s != all {
			t.Errorf("the other database has %d volumes and %d secrets", c, s)
		}
	})

	// Every other engine is deleted in the foreground as before, and one that is being deleted takes no new finalizer.
	t.Run("the finalizer of the others", func(t *testing.T) {
		svc, api := setup(t)
		spec := testSpec(EnginePostgreSQL, "17")
		spec.ID = "pc-d-00000001"
		if _, err := svc.CreateDatabase(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		api.apps[key("argocd", gone)]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-22T10:00:00Z"
		for _, id := range []string{spec.ID, gone} {
			if err := svc.DeleteDatabase(t.Context(), "p1", id); err != nil || slices.Contains(api.ops, "finalizers:"+id) {
				t.Errorf("%s: %v, %q", id, err, api.ops)
			}
		}
	})

	t.Run("the Application was lost", func(t *testing.T) {
		svc, api := setup(t)
		delete(api.apps, key("argocd", gone))
		delete(api.apps, key("argocd", kept))
		if err := svc.DeleteDatabase(t.Context(), "p1", kept); err != nil { // its row is still there, so this is a wish
			t.Fatal(err)
		}
		sweep(t, svc, 0)
		if c, s := left(api, gone); c != 3 || s != all {
			t.Errorf("%d volumes and %d secrets are left of a database nobody deleted", c, s)
		}
		if c, s := left(api, kept); c != 0 || s != 0 {
			t.Errorf("%d volumes and %d secrets are left of the deleted one", c, s)
		}
		if api.namespaces["pc-db-p1"] == nil {
			t.Error("the namespace went, and its volumes with it")
		}
		// The whole project goes: nothing holds it.
		if err := svc.RemoveProjectNamespace(t.Context(), "p1"); err != nil || api.namespaces["pc-db-p1"] != nil {
			t.Errorf("the project's namespace: %v", err)
		}
	})

	t.Run("a create that stopped half-way", func(t *testing.T) {
		svc, api := setup(t)
		delete(api.apps, key("argocd", gone))
		for i := range 3 {
			delete(api.pvcs, key("pc-db-p1", "storage-"+gone+"-"+string(rune('0'+i))))
		}
		sweep(t, svc, 0)
		if _, s := left(api, gone); s != 0 {
			t.Errorf("%d secrets are left", s)
		}
	})

	for name, refuse := range map[string]func(*fakeAPI, error){
		"no right to read":   func(api *fakeAPI, err error) { api.refuseRead = err },
		"no right to delete": func(api *fakeAPI, err error) { api.refuse = err },
	} {
		t.Run(name, func(t *testing.T) {
			svc, api := setup(t)
			if err := svc.DeleteDatabase(t.Context(), "p1", gone); err != nil {
				t.Fatal(err)
			}
			refuse(api, forbidden)
			sweep(t, svc, 0) // does not hold the deletion of the project
			if c, s := left(api, gone); c != 3 || s != all {
				t.Fatalf("%d volumes and %d secrets are left to try again with", c, s)
			}
			refuse(api, nil)
			sweep(t, svc, 0)
			if c, s := left(api, gone); c != 0 || s != 0 {
				t.Errorf("with the right %d volumes and %d secrets are left", c, s)
			}
			// The project's last database: the namespace would take along what the rules say the portal may not delete.
			refuse(api, forbidden)
			if err := svc.DeleteDatabase(t.Context(), "p1", kept); err != nil {
				t.Fatal(err)
			}
			sweep(t, svc, 0)
			if c, s := left(api, kept); c != 1 || s != all || api.namespaces["pc-db-p1"] == nil {
				t.Errorf("without the right %d volumes and %d secrets are left, the namespace %v", c, s, api.namespaces["pc-db-p1"])
			}
			refuse(api, nil)
			sweep(t, svc, 0)
			if c, s := left(api, kept); c != 0 || s != 0 || api.namespaces["pc-db-p1"] != nil {
				t.Errorf("with the right %d volumes and %d secrets are left, the namespace %v", c, s, api.namespaces["pc-db-p1"])
			}
		})
	}

	t.Run("the rules are no matter of another engine", func(t *testing.T) {
		svc, api := setup(t)
		spec := testSpec(EnginePostgreSQL, "17")
		api.refuseRead = forbidden
		for _, spec.ID = range []string{"pc-d-00000001", "pc-d-00000002"} {
			if _, err := svc.CreateDatabase(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.DeleteDatabase(t.Context(), "p1", "pc-d-00000001"); err != nil {
			t.Fatal(err)
		}
		delete(api.apps, key("argocd", "pc-d-00000002")) // lost, so only the create could say what it is
		sweep(t, svc, 0)
		for _, id := range []string{"pc-d-00000001", "pc-d-00000002"} {
			if _, s := left(api, id); s != 0 {
				t.Errorf("%d secrets of a PostgreSQL database are left", s)
			}
		}
	})

	// The Application of a database nobody deleted goes while the sweep is at work for another one.
	t.Run("lost during the sweep", func(t *testing.T) {
		svc, api := setup(t)
		if err := svc.DeleteDatabase(t.Context(), "p1", gone); err != nil {
			t.Fatal(err)
		}
		api.onApps = func() { delete(api.apps, key("argocd", kept)) }
		sweep(t, svc, 0)
		if c, s := left(api, kept); c != 1 || s != all || api.namespaces["pc-db-p1"] == nil {
			t.Errorf("%d volumes and %d secrets are left, the namespace %v", c, s, api.namespaces["pc-db-p1"])
		}
	})

	// A root password or a claim that is missing says nothing about the claims that are there. noEngine is a marker from
	// before v0.18.0.
	for _, missing := range []string{gone + "-root", "storage-" + gone + "-0", "storage-" + gone + "-1"} {
		for _, noEngine := range []bool{false, true} {
			t.Run(fmt.Sprintf("without %s, engine unknown %t", missing, noEngine), func(t *testing.T) {
				svc, api := setup(t)
				delete(api.secrets, key("pc-db-p1", missing))
				delete(api.secretData, key("pc-db-p1", missing))
				delete(api.pvcs, key("pc-db-p1", missing))
				if noEngine {
					delete(api.secrets[key("pc-db-p1", MarkerSecretName(gone))]["metadata"].(map[string]any)["annotations"].(map[string]any), AnnotationEngine)
				}
				claims, secrets := left(api, gone)
				delete(api.apps, key("argocd", gone))
				sweep(t, svc, 0)
				if c, s := left(api, gone); c != claims || s != secrets {
					t.Fatalf("%d volumes and %d secrets are left of a database nobody deleted, want %d and %d", c, s, claims, secrets)
				}
				if err := svc.DeleteDatabase(t.Context(), "p1", gone); err != nil {
					t.Fatal(err)
				}
				sweep(t, svc, 0)
				if c, s := left(api, gone); c != 0 || s != 0 {
					t.Errorf("%d volumes and %d secrets are left of a deleted one", c, s)
				}
			})
		}
	}

	t.Run("a user whose name ends like a marker", func(t *testing.T) {
		svc, api := setup(t)
		if _, err := svc.SetAccess(t.Context(), "p1", gone, EngineMariaDB, []DBDatabase{{Name: "shop"}}, []DBUser{{Name: "stock_marker", Databases: []string{"shop"}}}, nil, nil); err != nil {
			t.Fatal(err)
		}
		sweep(t, svc, 0)
		if api.secrets[key("pc-db-p1", UserSecretName(gone, "stock_marker"))] == nil {
			t.Error("the sweep took the password of a user of a database that runs")
		}
	})

	// The answer to a delete can be an error although the delete arrived, here or through another API pod.
	for name, other := range map[string]bool{"the answer was lost": false, "another one was faster": true} {
		t.Run(name, func(t *testing.T) {
			svc, api := setup(t)
			api.onDelete = func(app string) error {
				api.onDelete = nil
				if other {
					if err := svc.DeleteDatabase(t.Context(), "p1", app); err != nil {
						t.Fatal(err)
					}
				}
				delete(api.apps, key("argocd", app))
				return errors.New("connection reset by peer")
			}
			if err := svc.DeleteDatabase(t.Context(), "p1", gone); err == nil {
				t.Fatal("no error")
			}
			sweep(t, svc, 0)
			if c, s := left(api, gone); c != 0 || s != 0 {
				t.Errorf("%d volumes and %d secrets are left", c, s)
			}
		})
	}

	// A delete that failed is no wish for ever: the database goes on, and the sweep takes the note back.
	t.Run("a delete that failed", func(t *testing.T) {
		svc, api := setup(t)
		api.failDelete[gone] = true
		if err := svc.DeleteDatabase(t.Context(), "p1", gone); err == nil {
			t.Fatal("no error")
		}
		marker := api.secrets[key("pc-db-p1", MarkerSecretName(gone))]["metadata"].(map[string]any)
		notes := marker["annotations"].(map[string]any)
		sweep(t, svc, 0)
		if notes[AnnotationDeleteRequested] == nil {
			t.Fatal("the note went while a delete may still arrive")
		}
		old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		notes[AnnotationDeleteRequested] = old
		seen := map[string]any{"metadata": map[string]any{"name": marker["name"], "resourceVersion": marker["resourceVersion"], "annotations": map[string]any{AnnotationDeleteRequested: old}}}
		if err := svc.DeleteDatabase(t.Context(), "p1", gone); err == nil { // a second one, after the sweep has read the marker
			t.Fatal("no error")
		}
		if svc.dropStaleNote(t.Context(), "pc-db-p1", seen); notes[AnnotationDeleteRequested] == nil {
			t.Fatal("the sweep took back the note of a later delete")
		}
		notes[AnnotationDeleteRequested] = old
		sweep(t, svc, 0)
		if notes[AnnotationDeleteRequested] != nil || api.secretData[key("pc-db-p1", MarkerSecretName(gone))][markerApplication] != nil {
			t.Fatal("the note stays on a database that goes on")
		}
		delete(api.apps, key("argocd", gone))
		sweep(t, svc, 0)
		if c, s := left(api, gone); c != 3 || s != all {
			t.Errorf("%d volumes and %d secrets are left", c, s)
		}
	})
}
