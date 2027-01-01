//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const vaultProject = "0123456789abcdef01234567"

// vaultProjectFixture is a project of organization o1 with one Vault, one secret, one login and one session.
func vaultProjectFixture(t *testing.T) (*pgdoc.DB, *project.Repo, *project.Service) {
	t.Helper()
	ctx, db := t.Context(), freshPG(t)
	repo, orgs, users := project.NewRepo(db), org.NewRepo(db), user.NewRepo(db)
	if err := repo.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"o1", "o2"} {
		if err := errors.Join(db.C("organization").Upsert(ctx, id, pgdoc.M{"name": id}),
			db.C("organization_members").Upsert(ctx, id+"-owner", pgdoc.M{"organizationId": id, "sub": "owner", "roles": []string{"OWNER"}})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.Insert(ctx, &project.Project{ID: vaultProject, Name: "shop", Status: project.StatusEnabled, OrganizationID: "o1",
		Memberships: []project.Membership{{Sub: "owner", Role: project.RoleOwner}},
		Services:    []any{pgdoc.M{"serviceId": "vault", "provider": "vault", "region": "az1"}}}); err != nil {
		t.Fatal(err)
	}
	id := vaultProject + ":vault"
	namespace := pgdoc.M{"projectId": vaultProject, "serviceId": "vault", "path": "p-" + vaultProject + "-" + strings.Repeat("a", 24), "id": "child"}
	scope := pgdoc.M{"id": id, "phase": "ready", "namespace": namespace, "owner": pgdoc.M{"organizationId": "o1", "installationId": "pi-aabbccdd", "location": "site", "region": "az1", "clusterId": "cluster", "sealId": "seal"}}
	if err := errors.Join(db.C("vault_bindings").Upsert(ctx, id, scope),
		db.C("vault_inventory").Upsert(ctx, id, pgdoc.M{"binding": namespace, "secrets": pgdoc.M{"shop/db": pgdoc.M{"id": strings.Repeat("b", 24)}}, "keys": pgdoc.M{}}),
		db.C("vault_logins").Upsert(ctx, "login", pgdoc.M{"scope": scope, "state": "active"}),
		db.C("vault_logins").Upsert(ctx, "revoked", pgdoc.M{"scope": scope, "state": "revoked"}),
		db.C("vault_sessions").Upsert(ctx, "session", pgdoc.M{"scope": scope})); err != nil {
		t.Fatal(err)
	}
	return db, repo, project.NewService(repo, orgs, nil, users, nil)
}

func TestVaultMovesWithItsProject(t *testing.T) {
	db, repo, svc := vaultProjectFixture(t)
	ctx := t.Context()
	move := func(to string) error {
		t.Helper()
		p, err := repo.FindByID(ctx, vaultProject)
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.MoveToOrganization(ctx, p, to, "owner", p.Status)
		return err
	}
	owners := func() (string, string) {
		t.Helper()
		var row struct {
			Owner struct {
				Organization string `json:"organizationId"`
			} `json:"owner"`
			Phase string `json:"phase"`
		}
		p, err := repo.FindByID(ctx, vaultProject)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := db.C("vault_bindings").Get(ctx, vaultProject+":vault", &row); err != nil || !ok || row.Phase != "ready" {
			t.Fatal("binding", row, ok, err)
		}
		return p.OrganizationID, row.Owner.Organization
	}
	state := func(id string) (string, string) {
		t.Helper()
		var l struct {
			State string `json:"state"`
			Scope struct {
				Owner struct {
					Organization string `json:"organizationId"`
				} `json:"owner"`
			} `json:"scope"`
		}
		if ok, err := db.C("vault_logins").Get(ctx, id, &l); err != nil || !ok {
			t.Fatal(id, ok, err)
		}
		return l.State, l.Scope.Owner.Organization
	}

	// A request in the Vault holds its lock: the move waits for nothing and changes nothing.
	if err := db.WithTryAdvisoryLock(ctx, "vault:"+vaultProject+":vault", func(context.Context) error {
		if err := move("o2"); !conflict(err) {
			t.Errorf("moved under a Vault request: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if p, v := owners(); p != "o1" || v != "o1" {
		t.Fatal("a refused move left", p, v)
	}
	if s, _ := state("login"); s != "active" {
		t.Fatal("a refused move closed a login", s)
	}

	for _, to := range []string{"o2", "o1"} {
		if err := move(to); err != nil {
			t.Fatal(err)
		}
		if p, v := owners(); p != to || v != to {
			t.Fatal("project and Vault apart", p, v)
		}
		if s, o := state("login"); s != "blocked" || o != to {
			t.Fatal("old login", s, o)
		}
		if n, err := db.C("vault_sessions").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
			t.Fatal("old session", n, err)
		}
	}
	if s, _ := state("revoked"); s != "revoked" {
		t.Fatal("a revoked login came back as", s)
	}

	if _, err := db.C("vault_bindings").SetByID(ctx, vaultProject+":vault", pgdoc.M{"owner.organizationId": "other"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := move("o2"); !conflict(err) {
		t.Fatalf("moved a Vault of another owner: %v", err)
	}
	if p, _ := owners(); p != "o1" {
		t.Fatal("the project left without its Vault")
	}
}

// The operator's move takes the Vault along like the customer's.
func TestVaultMovesWithAnOperatorsMove(t *testing.T) {
	db, _, _ := vaultProjectFixture(t)
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "iss", "cid")
	router := chi.NewRouter()
	h.Routes(router)
	req := httptest.NewRequest(http.MethodPut, "/admin/project/"+vaultProject, strings.NewReader(`{"name":"shop","organizationId":"o2"}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req.WithContext(httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "admin", Issuer: "iss", Azp: "cid"})))
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	for table, filter := range map[string]pgdoc.M{
		"project":        {"organizationId": "o2", "vaultTransferId": pgdoc.M{"$ne": nil}},
		"vault_bindings": {"owner.organizationId": "o2", "phase": "ready"},
		"vault_logins":   {"scope.owner.organizationId": "o2", "state": "blocked"},
	} {
		if n, err := db.C(table).Count(t.Context(), filter); err != nil || n != 1 {
			t.Errorf("%s: %d %v", table, n, err)
		}
	}
	if n, err := db.C("vault_sessions").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
		t.Error("old session", n, err)
	}
}

func TestVaultProjectDeletionNeedsItsCounts(t *testing.T) {
	db, repo, svc := vaultProjectFixture(t)
	read := func() *project.Project {
		t.Helper()
		p, err := repo.FindByID(t.Context(), vaultProject)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	with := func(query string) context.Context {
		return project.WithVaultConfirmation(httptest.NewRequest("DELETE", "/?"+query, nil).WithContext(t.Context()))
	}
	for _, query := range []string{"", "vaultSecretCount=1", "vaultSecretCount=2&vaultKeyCount=0"} {
		if _, err := svc.ScheduleDeletion(with(query), read(), true); !conflict(err) {
			t.Fatalf("%q: %v", query, err)
		}
	}
	if _, err := svc.ScheduleDeletion(with("vaultSecretCount=1&vaultKeyCount=0"), read(), true); err != nil {
		t.Fatal(err)
	}
	fd := &fakeDeleter{}
	job := project.NewDeletionJob(repo, fd, nil)
	if n, err := job.ExecuteAll(t.Context()); err != nil || n != 0 || len(fd.called) != 0 {
		t.Fatal("deleted during the grace period", n, err)
	}
	if _, err := svc.CancelDeletion(t.Context(), vaultProject); err != nil || !read().IsEnabled() {
		t.Fatal(err)
	}
	if _, err := svc.DeleteNow(with("vaultSecretCount=1&vaultKeyCount=0"), vaultProject); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(t.Context(), vaultProject, pgdoc.M{"scheduledForDeletionAt": time.Now().Add(-time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	// The project's document stays as long as its Vault does, whatever the teardown says.
	if n, err := job.ExecuteAll(t.Context()); err != nil || n != 0 || read() == nil {
		t.Fatal("the project went before its Vault", n, err)
	}
	if _, err := db.C("vault_bindings").DeleteByID(t.Context(), vaultProject+":vault"); err != nil {
		t.Fatal(err)
	}
	if n, err := job.ExecuteAll(t.Context()); err != nil || n != 1 || read() != nil {
		t.Fatal("not deleted after its Vault", n, err)
	}
}

func conflict(err error) bool {
	he := (*httpx.HTTPError)(nil)
	return errors.As(err, &he) && he.Status == http.StatusConflict
}

// A Remove of the platform took the disks: every project's Vault ends with its tombstone, and nothing refers to the
// provider any more.
func TestVaultGoesWithItsPlatform(t *testing.T) {
	db, repo, _ := vaultProjectFixture(t)
	ctx := t.Context()
	const installation = "pi-aabbccdd"
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "vault", "name": "site Vault", "type": "CLOUD", "status": "PRIVATE", "config": pgdoc.M{"provider": "vault",
		platformlife.ProviderMarker: installation, "region": "az1", "vault": pgdoc.M{"host": "vault.example.invalid"}}})
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), "", "", "")
	row := func() (out externalservice.ExternalService) {
		t.Helper()
		if ok, err := db.C("externalService").Get(ctx, "vault", &out); err != nil || !ok {
			t.Fatal(ok, err)
		}
		return out
	}
	in := &platformlife.Installation{ID: installation}
	in.Status.Providers = &platformlife.ProviderIDs{Vault: "vault"}
	in.Status.Vault = &platformlife.VaultStatus{Workload: platformlife.VaultWorkload{Host: "other.example.invalid"}}
	// Another Vault than the recorded one is neither taken nor marked as the operator's.
	if took, err := h.PlatformDisable(ctx, in, &platformlife.Secrets{}); err != nil || len(took) != 0 || row().Status != "PRIVATE" || row().Config[platformlife.ProviderReplaced] != nil {
		t.Fatal(took, err, row())
	}
	if err := h.PlatformVaultGone(ctx, installation, "vault", "op", time.Now()); !errors.Is(err, platformlife.ErrVaultPreserved) {
		t.Fatal("ended a provider in service", err)
	}
	in.Status.Vault.Workload.Host = "vault.example.invalid"
	if took, err := h.PlatformDisable(ctx, in, &platformlife.Secrets{}, "vault"); err != nil || took["vault"] == "" || row().Status != "DISABLED" {
		t.Fatal(took, err, row())
	}
	if err := h.PlatformVaultGone(ctx, "pi-00000000", "vault", "op", time.Now()); !errors.Is(err, platformlife.ErrVaultPreserved) {
		t.Fatal("ended the provider of another installation", err)
	}
	if err := h.PlatformVaultGone(ctx, installation, "vault", "op", time.Now()); err != nil {
		t.Fatal(err)
	}
	if es := row(); es.Status != "DISABLED" || es.Config[externalservice.DataGoneKey] == nil {
		t.Fatal(es)
	}
	for _, table := range []string{"vault_bindings", "vault_inventory", "vault_sessions"} {
		if n, err := db.C(table).Count(ctx, pgdoc.M{}); err != nil || n != 0 {
			t.Error(table, n, err)
		}
	}
	if n, err := db.C("vault_logins").Count(ctx, pgdoc.M{"state": "active"}); err != nil || n != 0 {
		t.Error("a login is left", n, err)
	}
	var stones []pgdoc.M
	if err := db.C("vault_removals").Find(ctx, pgdoc.M{}, &stones); err != nil || len(stones) != 1 || stones[0]["removedAt"] == nil || stones[0]["requestedBy"] != "op" {
		t.Error("no tombstone", stones, err)
	}
	if p, err := repo.FindByID(ctx, vaultProject); err != nil || len(p.Services) != 0 {
		t.Error("the project is still attached", p, err)
	}
}

// The counts a deletion asks to confirm come from the inventory. One that is gone or of another namespace counts nothing,
// and must not read as an empty Vault.
func TestProjectWithAnUnreadableVaultInventoryIsNotDeleted(t *testing.T) {
	db, repo, svc := vaultProjectFixture(t)
	ctx, id := t.Context(), vaultProject+":vault"
	refused := func(what string) {
		t.Helper()
		p, err := repo.FindByID(ctx, vaultProject)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ScheduleDeletion(ctx, p, false); !conflict(err) {
			t.Errorf("%s: scheduled: %v", what, err)
		}
		if _, err := svc.DeleteNow(ctx, vaultProject); !conflict(err) {
			t.Errorf("%s: deleted now: %v", what, err)
		}
		if p, err = repo.FindByID(ctx, vaultProject); err != nil || p.Status != project.StatusEnabled {
			t.Fatalf("%s: the project is %+v %v", what, p, err)
		}
	}
	if _, err := db.C("vault_inventory").SetByID(ctx, id, pgdoc.M{"binding.id": "other", "secrets": pgdoc.M{}}, nil); err != nil {
		t.Fatal(err)
	}
	refused("inventory of another namespace")
	if _, err := db.C("vault_inventory").DeleteByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	refused("no inventory")
}
