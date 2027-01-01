package project

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestVaultChildren(t *testing.T) {
	slots := map[string]vaultSlot{"shop": {}, "shop/db": {}, "shop/api/key": {}, "shop/api/id": {}, "shopping": {}, "new/one": {Pending: true}}
	for dir, want := range map[string][]string{"": {"shop", "shop/", "shopping"}, "shop": {"api/", "db"}, "shop/api": {"id", "key"}, "shop/db": nil, "sho": nil, "new": nil} {
		if got := vaultChildren(slots, dir); !slices.Equal(got, want) {
			t.Errorf("%q: %v", dir, got)
		}
	}
}

func TestVaultNativeCapabilities(t *testing.T) {
	person := vaultHolder{session: vaultSessionRow{Human: &vaultHuman{}}}
	writer := vaultHolder{session: person.session, write: true}
	app := vaultHolder{login: vaultLogin{Path: "shop/db"}}
	const write = "create read update"
	for path, want := range map[string][3]string{
		"secret/data/shop/db": {"read", write, "read"}, "secret/data/shop/api": {"read", write, "deny"}, "secret/data/shop": {"read", write, "deny"}, "secret/data/shop/*": {"deny", "deny", "deny"}, "secret/data/": {"deny", "deny", "deny"},
		"secret/metadata": {"list read", "list read", "deny"}, "secret/metadata/shop/db": {"list read", "list read", "deny"}, "secret/metadata/shop/": {"list read", "list read", "deny"}, "secret/metadatas": {"deny", "deny", "deny"},
		"secret/delete/shop/db": {"deny", "update", "deny"}, "secret/undelete/shop/db": {"deny", "update", "deny"}, "secret/destroy/shop/db": {"deny", "deny", "deny"},
		"transit/encrypt/key": {"deny", "update", "deny"}, "transit/decrypt/key": {"update", "update", "deny"}, "transit/encrypt/a/b": {"deny", "deny", "deny"}, "transit/keys/key": {"deny", "deny", "deny"},
		"sys/mounts": {"deny", "deny", "deny"}, "/": {"deny", "deny", "deny"},
	} {
		if got := [3]string{strings.Join(person.capabilities(path), " "), strings.Join(writer.capabilities(path), " "), strings.Join(app.capabilities(path), " ")}; got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
}

const personToken, appToken = "synthetic-person-token", "synthetic-app-token"

type nativeFixture struct {
	db          *pgdoc.DB
	v           *vaultProvider
	g           *runtimeGateFixture
	scope       vaultBindingRecord
	member      org.Member
	login       vaultLogin
	person, app vaultSessionRow
}

// vaultNativeFixture is a project with a ready Vault, one login and the
// sessions of a person and of that login.
func vaultNativeFixture(t *testing.T) nativeFixture {
	t.Helper()
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	v, g, owner, f := runtimeFixture()
	v.db = db
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	scope := g.row
	items := map[string]vaultSlot{"orders/db": {ID: vaultRandomID()}, "orders/cache": {ID: vaultRandomID()}}
	v.quota = func(_ context.Context, _ string, s vaultSite) (*vaultQuota, error) {
		return &vaultQuota{vaultLedger: vaultLedger{Binding: s.binding, Secrets: items, Keys: map[string]vaultSlot{}}, secretLimit: 100, keyLimit: 10}, nil
	}
	for id, config := range map[string]pgdoc.M{
		g.target.location: {"provider": "proxmox", "region": g.target.region},
		g.target.service: {"provider": "vault", "platformInstallationId": g.target.installation, "services": pgdoc.M{"vault": pgdoc.M{g.target.region: true}},
			"region": g.target.region, "regions": pgdoc.M{g.target.region: pgdoc.M{}}, externalservice.AttachPolicyKey: false},
	} {
		if err := db.C("externalService").Upsert(ctx, id, &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: config}); err != nil {
			t.Fatal(err)
		}
	}
	p := Project{ID: vaultProjectID, OrganizationID: owner.Organization, Status: StatusEnabled, Services: []any{
		map[string]any{"serviceId": g.target.service, "provider": "vault", "region": g.target.region},
		map[string]any{"serviceId": g.target.location, "provider": "proxmox", "region": g.target.region},
	}}
	member := org.Member{ID: f.MembershipID, OrganizationID: owner.Organization, Sub: "customer", Roles: []string{rbac.RoleAdmin}}
	login := vaultLogin{ID: vaultRandomID(), Scope: scope, Epoch: appEpoch(&p), Item: items["orders/db"].ID, Path: "orders/db", Name: "checkout", Creator: "actor", Credential: vaultRandomID(),
		State: loginActive, Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Days: 90, Expires: time.Now().Add(time.Hour)}
	person := vaultSessionRow{ID: appDigest(personToken), PublicID: vaultRandomID(), Kind: vaultHumanSession, Scope: scope, Accessor: "person-accessor", Expires: time.Now().Add(time.Hour),
		Human: &vaultHuman{Subject: "customer", MembershipID: f.MembershipID, Epoch: appEpoch(&p)}}
	app := vaultSessionRow{ID: appDigest(appToken), PublicID: vaultRandomID(), Kind: vaultAppSession, Scope: scope, Accessor: "app-accessor", Expires: time.Now().Add(5 * time.Minute),
		LoginID: login.ID, Credential: login.Credential, Item: login.Item}
	for _, row := range []struct {
		table string
		row   any
	}{
		{"vault_bindings", scope}, {"platformInstallation", pgdoc.M{"id": g.target.installation, "serviceId": g.target.location}}, {"project", p}, {"users", user.User{ID: "u", Sub: "customer", FirstName: "Sam", LastName: "Lee"}},
		{"organization_members", member}, {vaultLoginTable, login}, {vaultSessionTable, person}, {vaultSessionTable, app},
	} {
		if _, err := db.C(row.table).InsertOne(ctx, row.row); err != nil {
			t.Fatal(row.table, err)
		}
	}
	return nativeFixture{db, &v, g, scope, member, login, person, app}
}

// handler uses the pinned client against a loopback server.
func (f nativeFixture) handler(client *vault.Client) *Handler {
	gate := revocationGate{f.g, client}
	f.v.access, f.v.login = gate, gate
	users, orgs := user.NewRepo(f.db), org.NewRepo(f.db)
	return &Handler{svc: NewService(NewRepo(f.db), orgs, nil, users, nil), policy: NewPolicy(org.NewPolicy(orgs)), users: users, cloud: cloud.NewRepo(f.db), audit: audit.NewService(audit.NewRepo(f.db), slog.Default()),
		esSvc: externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("")), vaultProvider: f.v, vaultGuard: func(context.Context, *httpx.RequestContext) error { return nil }}
}

func TestVaultListFlagsDepartedCreatorPostgres(t *testing.T) {
	ctx := t.Context()
	f := vaultNativeFixture(t)
	l := f.login
	l.Path, l.Item, l.Grant = "orders", "orders", vault.AppPolicy{Kind: vault.AppKVPrefix, Update: true}
	logins := f.db.C(vaultLoginTable)
	if ok, err := logins.Replace(ctx, l.ID, l); !ok || err != nil {
		t.Fatal("save prefix grant", err)
	}
	creator := f.member
	creator.ID, creator.Sub = pgdoc.NewID(), l.Creator
	members := f.db.C("organization_members")
	if _, err := members.InsertOne(ctx, creator); err != nil {
		t.Fatal(err)
	}
	scope := f.scope
	rows := map[string]any{
		"sys/namespaces/" + scope.Namespace.Path: map[string]any{"id": scope.Namespace.ID, "path": scope.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":                      map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                     map[string]any{"type": "transit"},
		"secret/config":                          map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                    map[string]bool{"disable_upsert": true},
	}
	f.handler(revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := rows[strings.TrimPrefix(r.URL.Path, "/v1/")]
		if r.Method != http.MethodGet || data == nil {
			t.Error("unexpected provider call", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})))
	_, _, _, rights := runtimeFixture()
	rights.Patterns = []string{rbac.VaultAdmin, rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}
	a := vaultAudit{event: audit.ClientUserEvent(f.member.Sub, "")}
	a.event.OrganizationID = scope.Owner.Organization
	list := func() vaultLoginView {
		t.Helper()
		answer, err := f.v.manageApps(ctx, f.g.target, vaultRequest{action: vaultAppList, appEpoch: l.Epoch}, rights, &a)
		if err != nil {
			t.Fatal(err)
		}
		return answer().(vaultAppListView).Logins[0]
	}
	if got := list(); got.CreatorDeparted || got.CanReplace || got.Policy != l.Grant.ACL(l.Path) {
		t.Fatalf("wrong view while creator belongs: %+v", got)
	}
	if _, err := members.DeleteByID(ctx, creator.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.manageApps(ctx, f.g.target, vaultRequest{action: vaultAppReplace, loginID: l.ID}, rights, &a); err != vault.ErrDenied {
		t.Fatal("replacement allowed without source grant rights", err)
	}
	rights.Patterns = append(rights.Patterns, rbac.VaultWrite)
	if got := list(); !got.CreatorDeparted || !got.CanReplace || got.State != loginActive {
		t.Fatalf("departed creator should be flagged for rotation without blocking the login: %+v", got)
	}
	var saved vaultLogin
	if ok, err := logins.Get(ctx, l.ID, &saved); !ok || err != nil || saved.Creator != l.Creator || saved.Grant != l.Grant || saved.State != l.State {
		t.Fatal("view changed project grant or its creator", err)
	}
}

// Every native read with a person's and an application's token.
func TestVaultNativeSessionsPostgres(t *testing.T) {
	ctx := t.Context()
	f := vaultNativeFixture(t)
	db, g, scope, member, person, app := f.db, f.g, f.scope, f.member, f.person, f.app
	var mu sync.Mutex
	var token string // whose request may reach the KV mount now
	var revoked []string
	value := map[string]any{"data": map[string]string{"user": "demo"}, "metadata": map[string]any{"version": 1}}
	rows := map[string]any{
		"sys/namespaces/" + scope.Namespace.Path: map[string]any{"id": scope.Namespace.ID, "path": scope.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":                      map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                     map[string]string{"type": "transit"},
		"secret/config":                          map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                    map[string]bool{"disable_upsert": true},
		"secret/data/orders/db":                  value,
		"secret/data/orders/cache":               value,
		"secret/metadata/orders/db": map[string]any{"current_version": 2, "created_time": "2026-01-01T00:00:00Z", "versions": map[string]any{
			"1": map[string]any{"created_time": "2026-01-01T00:00:00Z", "deletion_time": "2026-01-03T00:00:00Z", "destroyed": false},
			"2": map[string]any{"created_time": "2026-01-02T00:00:00Z", "deletion_time": "", "destroyed": false}}},
	}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		if strings.HasPrefix(path, "secret/data/") || strings.HasPrefix(path, "secret/metadata/") {
			if r.Header.Get("X-Vault-Token") != token || r.Header.Get("X-Vault-Namespace") != scope.Namespace.Path {
				t.Error("KV request without the caller's own token and namespace")
			}
		}
		if path == "auth/token/revoke-accessor" {
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			revoked = append(revoked, in["accessor"])
			w.WriteHeader(204)
			return
		}
		if r.Method != "GET" || rows[path] == nil {
			t.Error("unexpected operation", r.Method, path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows[path]})
	}))
	h := f.handler(client)

	// One line per operation: its answer, or the refusal.
	use := func(namespace, bearer string) map[string]string {
		t.Helper()
		mu.Lock()
		token = bearer
		mu.Unlock()
		// One pass is many requests. The rate limit has its own test.
		h.vaultRates.mu.Lock()
		h.vaultRates.buckets = nil
		h.vaultRates.mu.Unlock()
		id, out := g.target.installation, map[string]string{}
		note := func(name string, answer any, err error) {
			if err != nil {
				out[name] = err.Error()
				return
			}
			b, _ := json.Marshal(answer)
			out[name] = string(b)
		}
		session, err := h.VaultNativeSession(ctx, id, namespace, bearer)
		note("policy", session.Policy, err)
		for _, path := range []string{"orders/db", "orders/cache", "orders/none"} {
			s, err := h.VaultAppRead(ctx, id, namespace, bearer, path, 0)
			note("read "+path, s.Reveal(), err)
		}
		for _, dir := range []string{"", "orders"} {
			keys, err := h.VaultNativeList(ctx, id, namespace, bearer, dir)
			note("list "+dir, keys, err)
		}
		history, err := h.VaultNativeHistory(ctx, id, namespace, bearer, "orders/db")
		note("history", len(history.Versions), err)
		if err == nil && (history.Versions[1].DeletedAt.Day() != 3 || !history.Versions[1].Deleted || history.Versions[0].CreatedAt.Day() != 2) {
			t.Error("wrong version times", history)
		}
		can, err := h.VaultNativeCapabilities(ctx, id, namespace, bearer, []string{"secret/data/orders/db", "secret/data/orders/cache", "secret/metadata/", "secret/metadata/orders", "sys/mounts", "secret/data/*"})
		note("capabilities", can, err)
		return out
	}
	expect := func(got, want map[string]string) {
		t.Helper()
		for name, answer := range want {
			if got[name] != answer {
				t.Errorf("%s: %s, want %s", name, got[name], answer)
			}
		}
	}
	denied := func(got map[string]string) {
		t.Helper()
		for name, answer := range got {
			if answer != vault.ErrDenied.Error() {
				t.Errorf("%s: %s", name, answer)
			}
		}
	}
	const demo = `{"user":"demo"}`
	missing, refused := vault.ErrNotFound.Error(), vault.ErrDenied.Error()
	expect(use(scope.Namespace.Path, personToken), map[string]string{
		"policy": `"pc-kv-cli-read"`, "read orders/db": demo, "read orders/cache": demo, "read orders/none": missing, "list ": `["orders/"]`, "list orders": `["cache","db"]`, "history": "2",
		"capabilities": `{"secret/data/*":["deny"],"secret/data/orders/cache":["read"],"secret/data/orders/db":["read"],"secret/metadata/":["list","read"],"secret/metadata/orders":["list","read"],"sys/mounts":["deny"]}`,
	})
	expect(use(scope.Namespace.Path, appToken), map[string]string{
		"policy": `"pc-app-` + f.login.ID + `"`, "read orders/db": demo, "read orders/cache": refused, "read orders/none": refused, "list ": refused, "list orders": refused, "history": refused,
		"capabilities": `{"secret/data/*":["deny"],"secret/data/orders/cache":["deny"],"secret/data/orders/db":["read"],"secret/metadata/":["deny"],"secret/metadata/orders":["deny"],"sys/mounts":["deny"]}`,
	})
	denied(use("p-"+vaultProjectID+"-"+vaultRandomID(), personToken))
	denied(use(scope.Namespace.Path, "unrecorded-token"))

	members := db.C("organization_members")
	member.Roles = []string{rbac.RoleMember}
	if _, err := members.Replace(ctx, member.ID, member); err != nil {
		t.Fatal(err)
	}
	denied(use(scope.Namespace.Path, personToken))
	member.Roles = []string{rbac.RoleAdmin}
	if _, err := members.Replace(ctx, member.ID, member); err != nil {
		t.Fatal(err)
	}

	for bearer, accessor := range map[string]string{personToken: person.Accessor, appToken: app.Accessor} {
		revoked = nil
		if err := h.VaultNativeRevoke(ctx, g.target.installation, scope.Namespace.Path, bearer); err != nil || !slices.Equal(revoked, []string{accessor}) {
			t.Error("token did not revoke itself", err, revoked)
		}
		denied(use(scope.Namespace.Path, bearer))
	}
	if n, err := db.C(vaultSessionTable).Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Error("revoked sessions left", n, err)
	}
	if n, err := db.C(vaultLoginTable).Count(ctx, pgdoc.M{"state": loginActive}); err != nil || n != 1 {
		t.Error("revoke-self ended the login", n, err)
	}
	// The audit record names the holder and the item, never the path or the token.
	for id, name := range map[string]string{member.Sub: "Sam Lee", f.login.ID: f.login.Name} {
		filter := pgdoc.M{"action": "VAULT_NATIVE_REVOKE", "outcome": audit.OutcomeSuccess, "requestInterface": audit.InterfaceVaultNative,
			"actor.id": id, "actor.displayName": name}
		if n, err := db.C("auditEvent").Count(ctx, filter); err != nil || n != 1 {
			t.Error("revocation without a named actor", name, n, err)
		}
	}
	var stored int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM "auditEvent" WHERE doc::text ~ 'orders|synthetic'`).Scan(&stored); err != nil || stored != 0 {
		t.Error("audit holds a path or token", stored, err)
	}
}
