package dbaas

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// sharedStoreFixture is the installer's provider: one bucket and prefix for all projects. asked is what SharedKey was
// asked for, by project.
func sharedStoreFixture() (cfg Config, asked map[string][]string) {
	cfg, asked = testConfig(), map[string][]string{}
	cfg.Backup = BackupConfig{Endpoint: "http://192.0.2.5:9000", Bucket: "cnpg-backups", Prefix: "backups", Region: "us-east-1", PathStyle: true,
		AccessKey: "provider", SecretKey: "provider-secret"}
	cfg.SharedKey = func(ctx context.Context, projectID string, ask func(context.Context) ([]string, error)) (string, string, error) {
		paths, err := ask(ctx)
		if err != nil || len(paths) == 0 {
			return "", "", err
		}
		asked[projectID] = append(asked[projectID], paths...)
		return "user-" + projectID, "secret-" + projectID, nil
	}
	return cfg, asked
}

func set(paths []string) []string { return slices.Compact(slices.Sorted(slices.Values(paths))) }

func limitKeys(cfg *Config) {
	cfg.Backup.LimitedKeys, cfg.Backup.AdminEndpoint = true, "http://192.0.2.5:9000"
	cfg.Backup.AdminAccessKey, cfg.Backup.AdminSecretKey = "root", "root-secret"
}

func backupKeyOf(api *fakeAPI, project, id string) string {
	data := api.secretData[key(NamespaceFor(project), BackupSecretName(id))]
	if string(data["ACCESS_KEY_ID"]) != string(data["AWS_ACCESS_KEY_ID"]) || string(data["ACCESS_SECRET_KEY"]) != string(data["AWS_SECRET_ACCESS_KEY"]) {
		return "the two pairs of names differ"
	}
	return string(data["ACCESS_KEY_ID"]) + " " + string(data["ACCESS_SECRET_KEY"])
}

func createIn(t *testing.T, s *Service, project, id string, from *RestoreSource) {
	t.Helper()
	spec := testSpec(EnginePostgreSQL, "17")
	spec.ProjectID, spec.ID, spec.RestoreFrom = project, id, from
	if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
}

// A new database on an operator's store with LimitedKeys gets its project's key for its own folder and that of its source.
func TestSharedStoreKeyOfANewDatabase(t *testing.T) {
	api := newFakeAPI()
	cfg, asked := sharedStoreFixture()
	limitKeys(&cfg)
	s := NewWithAPI(api, cfg, "svc-1")
	createIn(t, s, "p1", "pc-d-aaaaaaa1", nil)
	createIn(t, s, "p2", "pc-d-bbbbbbb1", nil)
	createIn(t, s, "p1", "pc-d-aaaaaaa2", &RestoreSource{SourceID: "pc-d-aaaaaaa1"})
	for id, project := range map[string]string{"pc-d-aaaaaaa1": "p1", "pc-d-aaaaaaa2": "p1", "pc-d-bbbbbbb1": "p2"} {
		if got := backupKeyOf(api, project, id); got != "user-"+project+" secret-"+project {
			t.Errorf("%s has the key %q", id, got)
		}
	}
	if want := []string{"cnpg-backups/backups/pc-d-aaaaaaa1", "cnpg-backups/backups/pc-d-aaaaaaa2"}; !slices.Equal(set(asked["p1"]), want) {
		t.Errorf("p1 reaches %v, want %v", asked["p1"], want)
	}
	// The store answers first: nothing is written when it does not, and never the provider's key instead.
	s.cfg.SharedKey = func(context.Context, string, func(context.Context) ([]string, error)) (string, string, error) {
		return "", "", errors.New("away")
	}
	before := len(api.ops)
	spec := testSpec(EnginePostgreSQL, "17")
	if _, err := s.CreateDatabase(t.Context(), spec); err == nil || len(api.ops) != before {
		t.Errorf("a create without the store: %v, wrote %v", err, api.ops[before:])
	}
	s.cfg.SharedKey = nil
	if _, _, err := s.backupKeys(t.Context(), "p1", "pc-d-aaaaaaa1"); err == nil {
		t.Error("a process without the credentials got a key")
	}
	if _, err := s.backupPaths("*", nil); err == nil {
		t.Error("an id that is none went into a policy")
	}
	// The layout without a prefix, where the engines differ.
	s.cfg.Backup.Prefix = ""
	if got, err := s.backupPaths("std-00000001", nil); err != nil || !slices.Equal(got, []string{"cnpg-backups/std-00000001", "cnpg-backups/proxcloud/std-00000001"}) {
		t.Errorf("without a prefix: %v, %v", got, err)
	}
	cfg.Backup.AdminSecretKey = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "backupAdminSecretKey") {
		t.Errorf("an admin address without its key: %v", err)
	}
}

// Databases made with the provider's key get their project's: a Secret changes and nothing else. A second pass writes
// nothing, and a database that is wired to another store keeps its key.
func TestLimitBackupKeysOfExistingDatabases(t *testing.T) {
	api := newFakeAPI()
	cfg, asked := sharedStoreFixture()
	old := NewWithAPI(api, cfg, "svc-1")
	for id, project := range map[string]string{"pc-d-aaaaaaa1": "p1", "pc-d-aaaaaaa2": "p1", "pc-d-aaaaaaa3": "p1", "pc-d-bbbbbbb1": "p2"} {
		createIn(t, old, project, id, nil)
		if got := backupKeyOf(api, project, id); got != "provider provider-secret" {
			t.Fatalf("%s has the key %q", id, got)
		}
	}
	if err := old.LimitBackupKeys(t.Context()); err != nil || len(asked) != 0 {
		t.Fatalf("a provider without the admin address: %v, asked %v", err, asked)
	}
	moved := api.apps[key("argocd", "pc-d-aaaaaaa2")]
	dig(moved, "spec", "source", "helm", "valuesObject", "backup", "s3").(map[string]any)["endpoint"] = "https://old.example"
	delete(api.apps, key("argocd", "pc-d-aaaaaaa3")) // deleted, its last pod may still archive

	limitKeys(&cfg)
	s := NewWithAPI(api, cfg, "svc-1")
	api.ops = nil
	if err := s.LimitBackupKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(api.ops)
	if want := []string{"secret:pc-d-aaaaaaa1-backup-s3", "secret:pc-d-aaaaaaa3-backup-s3", "secret:pc-d-bbbbbbb1-backup-s3"}; !slices.Equal(api.ops, want) {
		t.Errorf("wrote %v, want %v", api.ops, want)
	}
	for id, want := range map[string]string{"pc-d-aaaaaaa1": "user-p1 secret-p1", "pc-d-aaaaaaa2": "provider provider-secret", "pc-d-aaaaaaa3": "user-p1 secret-p1"} {
		if got := backupKeyOf(api, "p1", id); got != want {
			t.Errorf("%s has the key %q, want %q", id, got, want)
		}
	}
	if got := backupKeyOf(api, "p2", "pc-d-bbbbbbb1"); got != "user-p2 secret-p2" {
		t.Errorf("p2 has the key %q", got)
	}
	for project, ids := range map[string][]string{"p1": {"pc-d-aaaaaaa1", "pc-d-aaaaaaa2", "pc-d-aaaaaaa3"}, "p2": {"pc-d-bbbbbbb1"}} {
		var want []string
		for _, id := range ids {
			want = append(want, "cnpg-backups/backups/"+id)
		}
		if got := set(asked[project]); !slices.Equal(got, want) {
			t.Errorf("%s reaches %v, want %v", project, got, want)
		}
	}
	api.ops = nil
	if err := s.LimitBackupKeys(t.Context()); err != nil || len(api.ops) != 0 {
		t.Errorf("a second pass wrote %v (%v)", api.ops, err)
	}
	// One project whose user cannot be made keeps nobody else waiting, and its Secret stays as it is.
	key1 := cfg.SharedKey
	s.cfg.SharedKey = func(ctx context.Context, projectID string, paths func(context.Context) ([]string, error)) (string, string, error) {
		if projectID == "p1" {
			return "", "", errors.New("refused")
		}
		access, _, err := key1(ctx, projectID, paths)
		return access, "new", err
	}
	if err := s.LimitBackupKeys(t.Context()); err == nil || !strings.Contains(err.Error(), "project p1") {
		t.Errorf("the refusal was not reported: %v", err)
	}
	if a, b := backupKeyOf(api, "p1", "pc-d-aaaaaaa1"), backupKeyOf(api, "p2", "pc-d-bbbbbbb1"); a != "user-p1 secret-p1" || b != "user-p2 new" {
		t.Errorf("after a refusal for p1: %q and %q", a, b)
	}
}

// A database keeps the folder it was wired to when the provider gets another prefix, and one that is still made from
// another's backups reads that one's folder, also when the other is deleted. The project's key reaches both.
func TestLimitBackupKeysReachesTheFoldersInUse(t *testing.T) {
	api := newFakeAPI()
	cfg, asked := sharedStoreFixture()
	old := NewWithAPI(api, cfg, "svc-1")
	createIn(t, old, "p1", "pc-d-aaaaaaa1", nil)
	createIn(t, old, "p1", "pc-d-aaaaaaa2", &RestoreSource{SourceID: "pc-d-aaaaaaa1"})
	delete(api.apps, key("argocd", "pc-d-aaaaaaa1"))
	for _, name := range []string{MarkerSecretName("pc-d-aaaaaaa1"), BackupSecretName("pc-d-aaaaaaa1")} {
		if err := api.DeleteSecret(t.Context(), NamespaceFor("p1"), name); err != nil {
			t.Fatal(err)
		}
	}
	limitKeys(&cfg)
	cfg.Backup.Prefix = "archive"
	s := NewWithAPI(api, cfg, "svc-1")
	if err := s.LimitBackupKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := backupKeyOf(api, "p1", "pc-d-aaaaaaa2"); got != "user-p1 secret-p1" {
		t.Errorf("a database with the prefix from before has the key %q", got)
	}
	want := []string{"cnpg-backups/archive/pc-d-aaaaaaa2", "cnpg-backups/backups/pc-d-aaaaaaa1", "cnpg-backups/backups/pc-d-aaaaaaa2"}
	if got := set(asked["p1"]); !slices.Equal(got, want) {
		t.Errorf("p1 reaches %v, want %v", got, want)
	}
	// A change of its backup settings before the first pass, or before ArgoCD applied one, asks for the same folders.
	asked["p1"] = nil
	if err := s.applyBackupSecret(t.Context(), "p1", "pc-d-aaaaaaa2"); err != nil || !slices.Equal(set(asked["p1"]), want) {
		t.Errorf("one database reaches %v (%v), want %v", asked["p1"], err, want)
	}
}

// The listing of all projects can be from before the teardown of one. Its namespace says so, and nobody makes its user again.
func TestLimitBackupKeysLeavesAProjectThatGoes(t *testing.T) {
	for name, gone := range map[string]func(*fakeAPI){
		"namespace deleted": func(api *fakeAPI) { delete(api.namespaces, NamespaceFor("p1")) },
		"namespace going": func(api *fakeAPI) {
			api.namespaces[NamespaceFor("p1")]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-29T00:00:00Z"
		},
		"no database left": func(api *fakeAPI) {
			_ = api.DeleteSecret(t.Context(), NamespaceFor("p1"), BackupSecretName("pc-d-aaaaaaa1"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI()
			cfg, asked := sharedStoreFixture()
			createIn(t, NewWithAPI(api, cfg, "svc-1"), "p1", "pc-d-aaaaaaa1", nil)
			limitKeys(&cfg)
			s := NewWithAPI(api, cfg, "svc-1")
			gone(api)
			api.ops = nil
			if err := s.limitProjectKeys(t.Context(), "p1"); err != nil || len(asked) != 0 || len(api.ops) != 0 {
				t.Errorf("%v, asked for %v, wrote %v", err, asked, api.ops)
			}
		})
	}
}

// The provider's cluster has the databases of all projects, so its lists are longer than a customer's cluster may send.
func TestLimitBackupKeysReadsALongList(t *testing.T) {
	filler := strings.Repeat("x", 5<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/secrets" {
			http.NotFound(w, r) // the namespaces are gone, which ends the look at a project
			return
		}
		project, next := "p1", "more"
		if r.URL.Query().Get("continue") != "" {
			project, next = "p2", ""
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"continue": next}, "items": []any{map[string]any{"metadata": map[string]any{
			"name": BackupSecretName("pc-d-aaaaaaa1"), "namespace": NamespaceFor(project), "labels": map[string]any{LabelProject: project}, "annotations": map[string]any{"filler": filler}}}}})
	}))
	defer srv.Close()
	cfg, _ := sharedStoreFixture()
	limitKeys(&cfg)
	cfg.Kubeconfig = `{"apiVersion":"v1","kind":"Config","current-context":"c","contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],` +
		`"clusters":[{"name":"c","cluster":{"server":"` + srv.URL + `"}}],"users":[{"name":"u","user":{"token":"t"}}]}`
	var asked []string
	shared := cfg.SharedKey
	cfg.SharedKey = func(ctx context.Context, projectID string, paths func(context.Context) ([]string, error)) (string, string, error) {
		asked = append(asked, projectID)
		return shared(ctx, projectID, paths)
	}
	s, err := New(cfg, "svc-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LimitBackupKeys(t.Context()); err != nil || !slices.Equal(slices.Sorted(slices.Values(asked)), []string{"p1", "p2"}) {
		t.Errorf("looked at %v: %v", asked, err)
	}
}
