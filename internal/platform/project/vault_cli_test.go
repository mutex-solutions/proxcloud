package project

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestVaultCLICallerAndRights(t *testing.T) {
	signedIn := func() *httpx.RequestContext {
		return &httpx.RequestContext{Sub: "customer", SignInExpiry: time.Now().Add(time.Minute)}
	}
	if !vaultCallerAllowed(t.Context(), signedIn(), vaultToken) {
		t.Fatal("interactive session refused")
	}
	for name, change := range map[string]func(*httpx.RequestContext){
		"no expiry": func(rc *httpx.RequestContext) { rc.SignInExpiry = time.Time{} }, "expired": func(rc *httpx.RequestContext) { rc.SignInExpiry = time.Now() },
		"access key": func(rc *httpx.RequestContext) { rc.PAT = true }, "project token": func(rc *httpx.RequestContext) { rc.ProjectToken = &httpx.ProjectToken{} },
		"signature": func(rc *httpx.RequestContext) { rc.SigV4KeyID = "key" },
	} {
		rc := signedIn()
		if change(rc); vaultCallerAllowed(t.Context(), rc, vaultToken) {
			t.Error("CLI token for", name)
		}
	}
	_, _, _, f := runtimeFixture()
	for _, keys := range [][]string{{rbac.VaultRead}, {rbac.VaultAdmin, rbac.VaultWrite, rbac.ProjectCloudResourceAPIAcc}, {rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}} {
		if f.Patterns = keys; (vaultRights(f, vaultToken) == nil) != (len(keys) == 2) {
			t.Error("wrong rights for a CLI token", keys)
		}
	}
	for body, want := range map[string]bool{`{}`: true, `{"write":true}`: true, `{"write":"yes"}`: false, `{"write":null}`: false, `{"admin":true}`: false, `{"ttl":86400}`: false} {
		r := httptest.NewRequest("POST", "/?serviceId=store&location=site", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultToken}
		if err := q.parse(r); (err == nil) != want || q.write != (body == `{"write":true}`) {
			t.Error(body, err)
		}
	}
}

// The whole route, with the pinned client against a loopback server.
func TestVaultCLITokenPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	v, g, owner, f := runtimeFixture()
	v.db = db
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	scope := g.row
	service := func(id string, config pgdoc.M) {
		if err := db.C("externalService").Upsert(ctx, id, &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: config}); err != nil {
			t.Fatal(err)
		}
	}
	service(g.target.location, pgdoc.M{"provider": "proxmox", "region": g.target.region})
	service(g.target.service, pgdoc.M{"provider": "vault", "platformInstallationId": g.target.installation, "services": pgdoc.M{"vault": pgdoc.M{g.target.region: true}},
		"region": g.target.region, "regions": pgdoc.M{g.target.region: pgdoc.M{}}, externalservice.AttachPolicyKey: false})
	p := Project{ID: vaultProjectID, OrganizationID: owner.Organization, Status: StatusEnabled, Services: []any{
		map[string]any{"serviceId": g.target.service, "provider": "vault", "region": g.target.region},
		map[string]any{"serviceId": g.target.location, "provider": "proxmox", "region": g.target.region},
	}}
	for table, row := range map[string]any{
		"vault_bindings":       scope,
		"platformInstallation": pgdoc.M{"id": g.target.installation, "serviceId": g.target.location},
		"project":              p,
		"users":                user.User{ID: "u", Sub: "customer"},
		"organization_members": org.Member{ID: f.MembershipID, OrganizationID: owner.Organization, Sub: "customer", Roles: []string{rbac.RoleAdmin}},
	} {
		if _, err := db.C(table).InsertOne(ctx, row); err != nil {
			t.Fatal(table, err)
		}
	}
	for _, table := range []string{"auditEvent", vaultSessionTable} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}

	const token = "synthetic-cli-token"
	var mu sync.Mutex
	var issued []map[string]any
	var revoked []string
	rows := map[string]any{
		"sys/namespaces/" + scope.Namespace.Path: map[string]any{"id": scope.Namespace.ID, "path": scope.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":                      map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                     map[string]string{"type": "transit"},
		"secret/config":                          map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                    map[string]bool{"disable_upsert": true},
		"secret/data/orders/db":                  map[string]any{"data": map[string]string{"user": "demo"}, "metadata": map[string]any{"version": 1, "destroyed": false, "deletion_time": ""}},
	}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		var in map[string]any
		if r.Method == "POST" && r.ContentLength != 0 && json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("invalid request")
		}
		switch {
		case r.Method == "GET":
			if path == "secret/data/orders/db" && r.Header.Get("X-Vault-Token") != token {
				t.Error("read without the caller's own token")
			}
			if rows[path] == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": rows[path]})
		case strings.HasPrefix(path, "sys/policies/acl/"):
			in["name"] = strings.TrimPrefix(path, "sys/policies/acl/")
			rows[path] = in
			w.WriteHeader(204)
		case strings.HasPrefix(path, "auth/token/roles/"):
			rows[path] = in
			w.WriteHeader(204)
		case strings.HasPrefix(path, "auth/token/create/"):
			in["role"] = strings.TrimPrefix(path, "auth/token/create/")
			issued = append(issued, in)
			ttl, _ := time.ParseDuration(in["ttl"].(string))
			json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "accessor": "cli-accessor", "policies": in["policies"], "token_policies": in["policies"], "token_type": "service", "lease_duration": int(ttl.Seconds()), "renewable": false}})
		case path == "auth/token/revoke-accessor":
			revoked = append(revoked, in["accessor"].(string))
			w.WriteHeader(204)
		default:
			t.Error("unexpected operation", path)
			w.WriteHeader(404)
		}
	}))
	gate := revocationGate{g, client}
	v.access, v.login = gate, gate
	ns, err := client.VerifyNamespace(ctx, "parent", scope.Namespace)
	if err != nil || ns.PrepareProjectPolicies(ctx, "parent") != nil {
		t.Fatal("setup", err)
	}
	users, orgs := user.NewRepo(db), org.NewRepo(db)
	h := &Handler{svc: NewService(NewRepo(db), orgs, nil, users, nil), policy: NewPolicy(org.NewPolicy(orgs)), users: users, cloud: cloud.NewRepo(db), audit: audit.NewService(audit.NewRepo(db), slog.Default()),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("")), vaultProvider: &v, vaultGuard: func(context.Context, *httpx.RequestContext) error { return nil }}
	router := chi.NewRouter()
	h.vaultRoutes(router)
	post := func(rc httpx.RequestContext) (int, map[string]any) {
		t.Helper()
		mu.Lock()
		issued, revoked = nil, nil
		mu.Unlock()
		rc.Sub = "customer"
		r := httptest.NewRequest("POST", "/project/"+vaultProjectID+"/vault/token?serviceId=store&location=site", strings.NewReader(`{"write":true}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &rc)))
		var out struct{ Data map[string]any }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != 200 && strings.Contains(w.Body.String(), token) {
			t.Error("failed answer holds the token")
		}
		return w.Code, out.Data
	}
	read := func() error {
		_, err := h.VaultAppRead(ctx, g.target.installation, scope.Namespace.Path, token, "orders/db", 1)
		return err
	}
	sessions := func() int64 {
		t.Helper()
		n, err := db.C(vaultSessionTable).Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return int64(n)
	}

	for name, rc := range map[string]httpx.RequestContext{
		"no expiry": {}, "access key": {PAT: true, SignInExpiry: time.Now().Add(time.Hour)}, "project token": {ProjectToken: &httpx.ProjectToken{ProjectID: vaultProjectID}, SignInExpiry: time.Now().Add(time.Hour)},
	} {
		if code, _ := post(rc); code != 403 || len(issued) != 0 {
			t.Error("token issued for", name, code)
		}
	}
	for table, check := range map[string]string{`"auditEvent"`: `doc->>'outcome' <> 'SUCCESS'`, vaultSessionTable: `false`} {
		if _, err := db.Pool.Exec(ctx, `ALTER TABLE `+table+` ADD CONSTRAINT no_row CHECK (`+check+`) NOT VALID`); err != nil {
			t.Fatal(err)
		}
		code, _ := post(httpx.RequestContext{SignInExpiry: time.Now().Add(12 * time.Minute)})
		if _, err := db.Pool.Exec(ctx, `ALTER TABLE `+table+` DROP CONSTRAINT no_row`); err != nil {
			t.Fatal(err)
		}
		if code != 503 || len(issued) != 1 || len(revoked) != 1 || revoked[0] != "cli-accessor" || sessions() != 0 || read() == nil {
			t.Errorf("%s not saved: %d, issued %d, revoked %v", table, code, len(issued), revoked)
		}
	}

	for source, limit := range map[time.Duration]time.Duration{12 * time.Minute: 12 * time.Minute, 5 * time.Hour: time.Hour} {
		end := time.Now().Add(source)
		code, out := post(httpx.RequestContext{SignInExpiry: end})
		if code != 200 || out["token"] != token || out["write"] != true || out["namespace"] != scope.Namespace.Path || len(issued) != 1 || len(revoked) != 0 {
			t.Fatal("no usable token", code, len(issued), revoked)
		}
		expires, err := time.Parse(time.RFC3339Nano, out["expiresAt"].(string))
		if ttl, _ := time.ParseDuration(issued[0]["ttl"].(string)); err != nil || expires.After(end) || ttl > limit || ttl < limit-time.Minute ||
			issued[0]["explicit_max_ttl"] != issued[0]["ttl"] || issued[0]["renewable"] != false || issued[0]["role"] != "pc-kv-cli-write" {
			t.Fatal("token outlives its source", err, expires, end, issued)
		}
		if err := read(); err != nil {
			t.Fatal("token does not read after the answer", err)
		}
		if _, err := db.C(vaultSessionTable).DeleteMany(ctx, pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
	}

	// One person cannot use up the sessions that the workloads share.
	var last string
	for range vaultPersonLimit {
		last = appDigest(vaultRandomID())
		if _, err := db.C(vaultSessionTable).InsertOne(ctx, vaultSessionRow{ID: last, PublicID: vaultRandomID(), Kind: vaultHumanSession, Scope: scope, Accessor: "open", Expires: time.Now().Add(time.Minute), Human: &vaultHuman{Subject: "customer"}}); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := post(httpx.RequestContext{SignInExpiry: time.Now().Add(time.Hour)}); code != 429 || len(issued) != 0 {
		t.Fatal("no limit per person", code, len(issued))
	}
	if ok, err := db.C(vaultSessionTable).SetByID(ctx, last, pgdoc.M{"human.subject": "colleague"}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if code, _ := post(httpx.RequestContext{SignInExpiry: time.Now().Add(time.Hour)}); code != 200 {
		t.Fatal("a colleague's token counts for the caller", code)
	}
	if _, err := db.C(vaultSessionTable).DeleteMany(ctx, pgdoc.M{}); err != nil {
		t.Fatal(err)
	}

	// The write right is an option of the caller's own rights.
	f.Patterns = []string{rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}
	a := vaultAudit{event: audit.ClientUserEvent("customer", "")}
	a.event.OrganizationID = owner.Organization
	issued = nil
	answer, err := v.issueCLI(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "customer", SignInExpiry: time.Now().Add(time.Minute)}), g.target, vaultRequest{write: true}, f, &a)
	if err != nil || answer().(map[string]any)["write"] != false || len(issued) != 1 || issued[0]["role"] != "pc-kv-cli-read" {
		t.Fatal("reader received a write token", err)
	}
}
