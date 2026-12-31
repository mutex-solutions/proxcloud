//go:build integration

package project

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A location that the operator has switched off offers the removal of a Vault that exists there, never its detachment.
func TestVaultRemovalInASwitchedOffLocation(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("vault"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	v, g, owner, _ := runtimeFixture()
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	row := g.row
	v.db, v.bindings = db, vaultBindingStore{db}
	region := map[string]any{"az1": map[string]any{}}
	must(db.C("externalService").InsertOne(ctx, externalservice.ExternalService{ID: "store", Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: map[string]any{
		"provider": "vault", "platformInstallationId": owner.Installation, "services": map[string]any{"vault": map[string]any{"az1": false}}, "region": "az1", "regions": region, externalservice.AttachPolicyKey: false}}))
	must(db.C("externalService").InsertOne(ctx, externalservice.ExternalService{ID: "site", Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: map[string]any{"provider": "proxmox", "region": "az1", "regions": region}}))
	must(db.C("platformInstallation").InsertOne(ctx, map[string]any{"id": owner.Installation, "serviceId": "site"}))
	must(db.C("organization_members").InsertOne(ctx, org.Member{ID: "ann", OrganizationID: owner.Organization, Sub: "ann", Roles: []string{rbac.RoleAdmin}}))
	must(db.C("users").InsertOne(ctx, user.User{ID: "ann", Sub: "ann", Email: "ann@example.invalid"}))
	must(db.C("project").InsertOne(ctx, Project{ID: vaultProjectID, Name: "shop", OrganizationID: owner.Organization, Status: StatusEnabled, Memberships: []Membership{{Sub: "ann", Role: RoleOwner}},
		Services: []any{map[string]any{"serviceId": "store", "provider": "vault", "region": "az1"}, map[string]any{"serviceId": "site", "provider": "proxmox", "region": "az1"}}}))
	users := user.NewRepo(db)
	h := Handler{cloud: cloud.NewRepo(db), vaultProvider: &v, esSvc: externalservice.NewService(externalservice.NewRepo(db), nil), users: users,
		svc: NewService(NewRepo(db), org.NewRepo(db), nil, users, nil), policy: NewPolicy(org.NewPolicy(org.NewRepo(db))),
		vaultGuard: func(context.Context, *httpx.RequestContext) error { return nil }}
	ask := func(action string, counts *vaultCounts) (vaultSummary, error) {
		q := vaultRequest{project: vaultProjectID, service: "store", location: "site", action: action, confirm: "shop", removal: counts}
		a := vaultAudit{event: audit.ClientUserEvent("ann", ""), log: func(context.Context, audit.AuditEvent) error { return nil }}
		a.event.Action = action
		answer, err := h.runVault(httptest.NewRequest("GET", "/", nil).WithContext(ctx), &httpx.RequestContext{Sub: "ann"}, q, row.ID, &a)
		if err != nil {
			return vaultSummary{}, err
		}
		return answer().(vaultSummary), nil
	}
	overview := func(state string, counts vaultCounts, removable bool) {
		t.Helper()
		s, err := ask(vaultOverview, nil)
		if err != nil || s.State != state || (vaultCounts{s.SecretCount, s.KeyCount}) != counts || s.CanRemove != removable || s.CanEnable || s.Read {
			t.Fatalf("overview %+v %v, want %s", s, err, state)
		}
	}

	overview("disabled", vaultCounts{}, true) // nothing there: this one is a detachment
	pending := row
	pending.Phase = vaultConfiguring
	must(db.C("vault_bindings").InsertOne(ctx, pending))
	overview(vaultPending, vaultCounts{}, true)
	must(db.C("vault_bindings").Replace(ctx, row.ID, row))
	if _, err := ask(vaultOverview, nil); err != vault.ErrUnavailable {
		t.Fatal("a Vault without its inventory", err)
	}
	must(db.C("vault_inventory").InsertOne(ctx, map[string]any{"id": row.ID, "binding": row.Namespace, "secrets": map[string]vaultSlot{"orders/db": {ID: strings.Repeat("a", 24)}}, "keys": map[string]vaultSlot{}}))
	overview(vaultUnavailable, vaultCounts{Secrets: 1}, true)
	h.vaultProvider = nil
	overview(vaultUnavailable, vaultCounts{Secrets: 1}, false)
	h.vaultProvider = &v

	if _, err := ask(vaultRemove, nil); err != vault.ErrConflict {
		t.Fatal("detached with a namespace", err)
	}
	if _, err := ask(vaultEnable, nil); err != vault.ErrUnavailable {
		t.Fatal("enabled where it is switched off", err)
	}
	if s, err := ask(vaultRemove, &vaultCounts{Secrets: 1}); err != nil || s.State != vaultRemoving {
		t.Fatal("not removed", s, err)
	}
	overview(vaultRemoving, vaultCounts{}, false)
}
