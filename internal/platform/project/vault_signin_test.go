package project

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Two namespaces of one organization, with the pinned client against a
// loopback server that keeps what it is sent, as OpenBao does.
func TestVaultSignInFollowsMembershipPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	var mu sync.Mutex
	rows := map[string]map[string]any{} // namespace + " " + path
	started := 0
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		key := r.Header.Get("X-Vault-Namespace") + " " + path
		switch {
		case path == "auth/oidc/oidc/auth_url":
			started++
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"auth_url": "https://id.example.org/auth?state=st_x"}})
		case r.Method == "DELETE":
			delete(rows, key)
			w.WriteHeader(204)
		case r.Method == "POST":
			in := map[string]any{"name": path[strings.LastIndex(path, "/")+1:]}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if path == "sys/auth/oidc" {
				key, in = r.Header.Get("X-Vault-Namespace")+" sys/auth", map[string]any{"oidc/": in}
			}
			rows[key] = in
			w.WriteHeader(204)
		case rows[key] == nil:
			w.WriteHeader(404)
		default:
			json.NewEncoder(w).Encode(map[string]any{"data": rows[key]})
		}
	}))
	insert := func(table string, row any) {
		t.Helper()
		if _, err := db.C(table).InsertOne(ctx, row); err != nil {
			t.Fatal(table, err)
		}
	}
	users, orgs := user.NewRepo(db), org.NewRepo(db)
	const second = "bbbbbbbbbbbbbbbbbbbbbbbb"
	members := map[string][]Membership{
		vaultProjectID: {{Sub: "auditor", Role: "MEMBER"}, {Sub: "plain", Role: "MEMBER"}, {Sub: "left", Role: "OWNER"}},
		second:         {{Sub: "owner", Role: "OWNER"}},
	}
	site, namespaces := map[string]*Handler{}, map[string]string{}
	for i, project := range []string{vaultProjectID, second} {
		v, g, owner, _ := runtimeFixture()
		g.target.project = project
		v.db = db
		if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
			t.Fatal(err)
		}
		scope := g.row
		ns := scope.Namespace.Path
		rows[" sys/namespaces/"+ns] = map[string]any{"id": scope.Namespace.ID, "path": ns + "/", "custom_metadata": map[string]string{"pc_project": project, "pc_service": scope.Namespace.ServiceID}}
		for path, row := range map[string]map[string]any{"sys/mounts/secret": {"type": "kv", "options": map[string]string{"version": "2"}}, "sys/mounts/transit": {"type": "transit"}, "sys/auth": {},
			"secret/config": {"max_versions": 10, "cas_required": true, "delete_version_after": "0s"}, "transit/config/keys": {"disable_upsert": true}} {
			rows[ns+" "+path] = row
		}
		n, err := client.VerifyNamespace(ctx, "parent", scope.Namespace)
		if err != nil || n.PrepareProjectPolicies(ctx, "parent") != nil {
			t.Fatal("setup", err)
		}
		if i == 0 {
			for id, config := range map[string]pgdoc.M{
				g.target.location: {"provider": "proxmox", "region": g.target.region},
				g.target.service: {"provider": "vault", "platformInstallationId": g.target.installation, "services": pgdoc.M{"vault": pgdoc.M{g.target.region: true}},
					"region": g.target.region, "regions": pgdoc.M{g.target.region: pgdoc.M{}}, externalservice.AttachPolicyKey: false},
			} {
				if err := db.C("externalService").Upsert(ctx, id, &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: config}); err != nil {
					t.Fatal(err)
				}
			}
			insert("platformInstallation", pgdoc.M{"id": g.target.installation, "serviceId": g.target.location})
			insert("roleDefinition", org.Role{ID: "r1", OrganizationID: owner.Organization, Name: "AUDITOR", Permissions: []string{rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}})
			for sub, role := range map[string]string{"admin": rbac.RoleAdmin, "auditor": "AUDITOR", "plain": rbac.RoleMember, "owner": rbac.RoleMember} {
				insert("organization_members", org.Member{ID: "m-" + sub, OrganizationID: owner.Organization, Sub: sub, Roles: []string{role}})
			}
			insert("organization_members", org.Member{ID: "m-other", OrganizationID: "other", Sub: "stranger", Roles: []string{rbac.RoleAdmin}})
		}
		insert("vault_bindings", scope)
		insert("project", Project{ID: project, OrganizationID: owner.Organization, Status: StatusEnabled, Memberships: members[project], Services: []any{
			map[string]any{"serviceId": g.target.service, "provider": "vault", "region": g.target.region},
			map[string]any{"serviceId": g.target.location, "provider": "proxmox", "region": g.target.region},
		}})
		gate := revocationGate{g, client}
		v.access, v.login = gate, gate
		namespaces[project] = ns
		site[project] = &Handler{svc: NewService(NewRepo(db), orgs, nil, users, nil), policy: NewPolicy(org.NewPolicy(orgs)), users: users, cloud: cloud.NewRepo(db), audit: audit.NewService(audit.NewRepo(db), slog.Default()),
			esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("")), vaultProvider: &v}
	}

	start := func(project, role string) error {
		url, err := site[project].VaultNativeSignIn(ctx, "pi-1234abcd", namespaces[project], role, "http://localhost:8250/oidc/callback", "nonce")
		if (err == nil) != strings.HasPrefix(url, "https://id.example.org/auth?") {
			t.Error("address and refusal", url, err)
		}
		return err
	}
	expect := func(project, role, want string, refused error) {
		t.Helper()
		err := start(project, role)
		mu.Lock()
		defer mu.Unlock()
		got := "none"
		if role == "" {
			role = "reader"
		}
		if row := rows[namespaces[project]+" auth/oidc/role/"+role]; row != nil {
			got = fmt.Sprint(row["bound_claims"].(map[string]any)["sub"])
		}
		if err != refused || got != want {
			t.Errorf("%s %s: %s %v, want %s %v", project, role, got, err, want, refused)
		}
	}
	if err := start(vaultProjectID, "reader"); err != vault.ErrNotFound {
		t.Fatal("on without the operator's client", err)
	}
	for _, h := range site {
		h.SetVaultSignIn(vault.SignIn{Issuer: "https://id.example.org/realms/customers", ClientSecret: "synthetic-secret"})
	}
	expect(vaultProjectID, "", "[admin auditor]", nil)
	expect(vaultProjectID, "writer", "[admin]", nil)
	expect(second, "reader", "[admin owner]", nil)
	expect(second, "writer", "[admin owner]", nil)
	if err := start(vaultProjectID, "admin"); err != vault.ErrDenied {
		t.Error("another role", err)
	}

	// One left the organization and one role lost its right: both are gone at the
	// next sign-in, and a role that nobody may use any more is removed.
	if _, err := db.C("organization_members").DeleteByID(ctx, "m-admin"); err != nil {
		t.Fatal(err)
	}
	expect(vaultProjectID, "reader", "[auditor]", nil)
	expect(vaultProjectID, "writer", "none", vault.ErrDenied)
	expect(second, "reader", "[owner]", nil)
	if _, err := db.C("roleDefinition").Replace(ctx, "r1", org.Role{ID: "r1", OrganizationID: "org", Name: "AUDITOR", Permissions: []string{rbac.ProjectCloudResourceAPIAcc}}); err != nil {
		t.Fatal(err)
	}
	expect(vaultProjectID, "reader", "none", vault.ErrDenied)

	// A failed read is not an empty membership: no sign-in, and no change.
	before := started
	for _, table := range []string{"organization_members", "roleDefinition"} {
		if _, err := db.Pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %q RENAME TO unread`, table)); err != nil {
			t.Fatal(err)
		}
		project, want := second, "[owner]"
		if table == "roleDefinition" { // only the first project has a member with a custom role; the second reads it too
			project, want = vaultProjectID, "none"
		}
		expect(project, "reader", want, vault.ErrUnavailable)
		if _, err := db.Pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE unread RENAME TO %q`, table)); err != nil {
			t.Fatal(err)
		}
	}
	if started != before {
		t.Error("sign-in without a membership read")
	}
	if n, err := db.C("auditEvent").Count(ctx, pgdoc.M{"action": "VAULT_NATIVE_SIGN_IN", "outcome": audit.OutcomeSuccess, "requestInterface": "VAULT_NATIVE"}); err != nil || n != int64(started) {
		t.Error("sign-in without an audit record", n, started, err)
	}
	if n := 0; db.Pool.QueryRow(context.WithoutCancel(ctx), `SELECT count(*) FROM "auditEvent" WHERE doc::text ~ 'synthetic|st_x'`).Scan(&n) != nil || n != 0 {
		t.Error("audit holds a secret or state", n)
	}
}
