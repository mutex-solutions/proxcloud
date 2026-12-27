//go:build integration

package integration

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

func TestServiceAccountLogins(t *testing.T) {
	f := newRegFixture(t)
	f.enableE2B()
	f.h.SetSandboxGates(gatesHold)
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	ctx := t.Context()
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": sbxB, "roles": []string{"OWNER"}})
	mustInsert(t, f.db, "users", pgdoc.M{"sub": "member"})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": "member", "roles": []string{"MEMBER"}})
	if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "pa"}, "memberships", pgdoc.M{"sub": "member", "role": project.RoleMember}); err != nil {
		t.Fatal(err)
	}
	const accounts = "/project/pa/service-accounts"
	const push = `{"name":"runner","push":true}`
	const pull = `{"name":"runner","push":false}`
	const sandboxCreate = `{"templateID":"base","timeout":300}`
	call := func(sub, method, path, body string, status int) string {
		t.Helper()
		code, raw := f.do(sub, method, path, body)
		if code != status {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, code, status, raw)
		}
		return raw
	}
	type result struct{ ID, Token, Key, Kind, ServiceAccountID, MadeBy string }
	decode := func(raw string) result {
		t.Helper()
		var out struct{ Data result }
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Data.ID == "" {
			t.Fatalf("missing credential metadata: %v", err)
		}
		return out.Data
	}
	account := func(level string) string {
		t.Helper()
		return accounts + "/" + decode(call(sbxA, "POST", accounts, `{"name":"runner","level":"`+level+`"}`, 200)).ID
	}
	read, manage := account("read"), account("manage")
	type credentials struct{ reg, sb, access result }
	issue := func(sub, path, registryBody string) credentials {
		t.Helper()
		return credentials{
			decode(call(sub, "POST", path+"/registry/tokens", registryBody, 200)),
			decode(call(sub, "POST", path+"/sandbox-api-keys", `{"name":"runner"}`, 200)),
			decode(call(sub, "POST", path+"/access-tokens", `{"name":"runner","level":"read"}`, 200)),
		}
	}
	pass := func(secret, action string, status int) {
		t.Helper()
		code, _, msg, claims := f.pass("runner", secret, regHost, scopeOf("pa/worker", action))
		if code != status {
			t.Fatalf("registry %s: %d (%s), want %d", action, code, msg, status)
		}
		if status == 200 && (len(claims.Access) != 1 || claims.Access[0].Actions[0] != action) {
			t.Fatalf("wrong scope in pass: %+v", claims.Access)
		}
	}
	sandbox := func(key, method, path, body string, status int) {
		t.Helper()
		if code, raw := f.e2b(key, method, path, body); code != status {
			t.Fatalf("sandbox %s %s: %d, want %d: %s", method, path, code, status, raw)
		}
	}
	present := func(c credentials, want bool) {
		t.Helper()
		for _, row := range []struct{ table, id string }{{"registry_tokens", c.reg.ID}, {"sandbox_api_keys", c.sb.ID}, {"access_tokens", c.access.ID}} {
			if found, err := f.db.C(row.table).Exists(ctx, pgdoc.M{"_id": row.id}); err != nil || found != want {
				t.Fatalf("%s: credential present = %t, want %t: %v", row.table, found, want, err)
			}
		}
	}
	refused := func(c credentials) {
		t.Helper()
		pass(c.reg.Token, "pull", 401)
		sandbox(c.sb.Key, "GET", "/sandboxes", "", 401)
	}

	for _, suffix := range []string{"/registry/tokens", "/sandbox-api-keys"} {
		call("member", "GET", manage+suffix, "", 403)
		call("member", "POST", manage+suffix, pull, 403)
		call("member", "DELETE", manage+suffix+"/credential", "", 403)
		call(sbxB, "GET", strings.Replace(manage, "/pa/", "/pb/", 1)+suffix, "", 404)
	}
	call(sbxA, "POST", read+"/registry/tokens", push, 403)
	ro, rw := issue(sbxA, read, pull), issue(sbxA, manage, push)
	legacyRegID, legacyReg := f.mint(sbxB, "pa", pull)
	legacySB := f.mintKey(sbxB, "pa")
	frontToken := regexp.MustCompile(`^pcr_[0-9a-f]{40}$`) // Registry fronts already in use require this shape.
	for _, check := range []struct {
		path, table string
		login       result
		secret      string
	}{
		{"/registry/tokens", "registry_tokens", rw.reg, rw.reg.Token},
		{"/sandbox-api-keys", "sandbox_api_keys", rw.sb, rw.sb.Key},
	} {
		list := call(sbxA, "GET", manage+check.path, "", 200)
		legacy := call(sbxA, "GET", "/project/pa"+check.path, "", 200)
		if check.login.Kind != "service_account" || check.login.ServiceAccountID != strings.TrimPrefix(manage, accounts+"/") || check.login.MadeBy != sbxA ||
			!strings.Contains(list, check.login.ID) || !strings.Contains(list, `"madeBy":"`+sbxA+`"`) || strings.Contains(list, `"sub":`) ||
			strings.Contains(list, check.secret) || strings.Contains(legacy, check.login.ID) {
			t.Fatal("the nested list must show the owner and issuer, not a member sub or secret")
		}
		store := f.db.C(check.table)
		legacyID := auth.HashClientKeySecret(check.secret)
		if check.table == "registry_tokens" {
			if !frontToken.MatchString(check.secret) {
				t.Fatal("existing registry fronts must accept the token format")
			}
			// Released API replicas look up this ID and do not require a known kind.
			if found, err := store.Exists(ctx, pgdoc.M{"_id": legacyID}); err != nil || found {
				t.Fatalf("the registry token must be absent from the legacy lookup: found %t, err %v", found, err)
			}
		} else {
			if check.login.ID != legacyID || !strings.HasPrefix(check.secret, "e2b_sa_") || len(check.secret) != len("e2b_sa_")+40 {
				t.Fatal("the sandbox digest or shape changed, or an older replica could read the key")
			}
			// Released member list, delete and provider-stamping paths all select projectId.
			if found, err := store.Exists(ctx, pgdoc.M{"_id": legacyID, "projectId": pgdoc.M{"$exists": true}}); err != nil || found {
				t.Fatalf("the sandbox key must be absent from legacy member management: found %t, err %v", found, err)
			}
		}
	}
	call(sbxA, "DELETE", read+"/registry/tokens/"+rw.reg.ID, "", 404)
	call(sbxA, "DELETE", read+"/sandbox-api-keys/"+rw.sb.ID, "", 200)
	present(rw, true)
	f.h.SetProjectTokens(f.db.C("access_tokens"), 0)
	call(sbxA, "POST", manage+"/registry/tokens", pull, 403)
	call(sbxA, "POST", manage+"/sandbox-api-keys", `{"name":"runner"}`, 403)
	pass(rw.reg.Token, "push", 200)
	sandbox(rw.sb.Key, "GET", "/sandboxes", "", 200)
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	pass(ro.reg.Token, "pull", 200)
	pass(ro.reg.Token, "push", 403)
	standalone := issue(sbxA, manage, push)
	call(sbxA, "DELETE", manage+"/registry/tokens/"+standalone.reg.ID, "", 200)
	call(sbxA, "DELETE", manage+"/sandbox-api-keys/"+standalone.sb.ID, "", 200)
	refused(standalone)
	id := f.e2bCreate(rw.sb.Key)
	for _, ev := range auditRows(t, f.db, audit.Filter{ProjectID: "pa", ActorID: sbxA, ResourceType: audit.ResourceProject}, 8) {
		if owner := ev.ResourceMetadata["serviceAccountId"]; owner != ro.reg.ServiceAccountID && owner != rw.reg.ServiceAccountID {
			t.Fatalf("credential audit event lost the owner: %v", owner)
		}
		raw, _ := json.Marshal(ev)
		for _, c := range []credentials{ro, rw, standalone} {
			if strings.Contains(string(raw), c.reg.Token) || strings.Contains(string(raw), c.sb.Key) {
				t.Fatal("audit event logged a login secret")
			}
		}
	}
	used := auditRows(t, f.db, audit.Filter{ProjectID: "pa", ActorID: rw.sb.ServiceAccountID}, 1)[0]
	if used.Actor.Type != audit.ActorServiceAccount || used.Actor.Credential != rw.sb.ID {
		t.Fatal("sandbox writes must be audited as the service account")
	}
	sandbox(ro.sb.Key, "GET", "/sandboxes", "", 200)
	sandbox(ro.sb.Key, "POST", "/sandboxes", sandboxCreate, 403)
	sandbox(ro.sb.Key, "GET", "/sandboxes/"+id, "", 403)
	sandbox(ro.sb.Key, "GET", "/templates/example/files/01234567", "", 403)

	if _, err := f.db.C("organization_members").DeleteMany(ctx, pgdoc.M{"organizationId": "oa", "sub": sbxA}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("users").DeleteOne(ctx, pgdoc.M{"sub": sbxA}); err != nil {
		t.Fatal(err)
	}
	pass(rw.reg.Token, "push", 200)
	sandbox(rw.sb.Key, "GET", "/sandboxes", "", 200)
	set := func(table, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(ctx, id, fields, nil); err != nil || !ok {
			t.Fatalf("set %s: %v", table, err)
		}
	}
	manageID := strings.TrimPrefix(manage, accounts+"/")
	set("service_accounts", manageID, pgdoc.M{"projectId": "pb"})
	refused(rw)
	set("service_accounts", manageID, pgdoc.M{"projectId": "pa", "level": "read"})
	pass(rw.reg.Token, "push", 403)
	sandbox(rw.sb.Key, "POST", "/sandboxes", sandboxCreate, 403)
	set("service_accounts", manageID, pgdoc.M{"level": "manage", "disabled": true})
	refused(rw) // The owner check cannot rely on deleting the login rows, even on an older admin replica.
	set("service_accounts", manageID, pgdoc.M{"disabled": false})
	restore := unreadable(t, f.db, "service_accounts")
	pass(rw.reg.Token, "pull", 503)
	sandbox(rw.sb.Key, "GET", "/sandboxes", "", 503)
	restore()
	restore = unreadable(t, f.db, "sandbox_api_keys")
	call(sbxB, "PATCH", manage, `{"disabled":true}`, 500)
	restore()
	present(rw, true)
	pass(rw.reg.Token, "push", 200)
	call(sbxB, "PATCH", manage, `{"disabled":true}`, 200)
	call(sbxB, "POST", manage+"/registry/tokens", pull, 403)
	call(sbxB, "POST", manage+"/sandbox-api-keys", `{"name":"runner"}`, 403)
	present(rw, false)
	refused(rw)
	call(sbxB, "PATCH", manage, `{"disabled":false}`, 200)
	refused(rw)
	rw = issue(sbxB, manage, push)
	call(sbxB, "DELETE", manage, "", 200)
	present(rw, false)
	refused(rw)

	set("project", "pa", pgdoc.M{"organizationId": "ob"}) // Older move, without account revocation.
	refused(ro)
	present(ro, true)
	set("project", "pa", pgdoc.M{"organizationId": "oa"})
	call(sbxB, "PUT", "/project/pa/organization", `{"organizationId":"ob"}`, 200)
	present(ro, false)
	refused(ro)
	pass(legacyReg, "pull", 200)
	sandbox(legacySB, "GET", "/sandboxes", "", 200)
	call(sbxB, "PATCH", read, `{"disabled":false}`, 200)
	refused(ro)
	ro = issue(sbxB, read, pull)
	set("project", "pa", pgdoc.M{"status": project.StatusScheduledForDeletion})
	refused(ro)
	present(ro, true)
	pass(legacyReg, "pull", 200)
	set("project", "pa", pgdoc.M{"status": project.StatusEnabled})
	pass(ro.reg.Token, "pull", 200)
	sandbox(ro.sb.Key, "GET", "/sandboxes", "", 200)
	set("project", "pa", pgdoc.M{"status": project.StatusDeleteInProgress})
	sandbox(ro.sb.Key, "GET", "/sandboxes", "", 401)
	pass(ro.reg.Token, "pull", 403)
	if err := f.projs.Delete(ctx, "pa"); err != nil {
		t.Fatal(err)
	}
	present(ro, false)
	refused(ro)
	if found, err := f.db.C("registry_tokens").Exists(ctx, pgdoc.M{"_id": legacyRegID}); err != nil || !found {
		t.Fatal("account revocation removed a member's token", err)
	}
}

func TestServiceAccountLoginIssuers(t *testing.T) {
	f := newRegFixture(t)
	f.enableE2B()
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	ctx := t.Context()
	const accounts = "/project/pa/service-accounts"
	call := func(method, path, body string, want int) string {
		t.Helper()
		code, raw := f.do(sbxA, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, code, want, raw)
		}
		return raw
	}
	idOf := func(raw string) string {
		t.Helper()
		var out struct{ Data struct{ ID string } }
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Data.ID == "" {
			t.Fatalf("missing id: %v", err)
		}
		return out.Data.ID
	}
	registryAccount := idOf(call("POST", accounts, `{"name":"registry","level":"read"}`, 200))
	sandboxAccount := idOf(call("POST", accounts, `{"name":"sandbox","level":"read"}`, 200))
	unused := idOf(call("POST", accounts, `{"name":"unused","level":"read"}`, 200))
	regPath, sbPath := accounts+"/"+registryAccount, accounts+"/"+sandboxAccount
	reg := idOf(call("POST", regPath+"/registry/tokens", `{"name":"runner"}`, 200))
	call("POST", sbPath+"/sandbox-api-keys", `{"name":"runner"}`, 200)
	find := func(sub string, wantRegistry, wantSandbox bool) {
		t.Helper()
		raw := call("GET", accounts+"?tokenMadeBy="+sub, "", 200)
		if strings.Contains(raw, registryAccount) != wantRegistry || strings.Contains(raw, sandboxAccount) != wantSandbox || strings.Contains(raw, unused) {
			t.Fatalf("unexpected issuer matches: %s", raw)
		}
	}
	find(sbxA, true, true)
	find(sbxB, false, false)
	if ok, err := f.db.C("registry_tokens").SetByID(ctx, reg, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)}, nil); err != nil || !ok {
		t.Fatalf("expire registry token: %v", err)
	}
	find(sbxA, false, true)
	call("PATCH", regPath, `{"disabled":true}`, 200)
	if found, err := f.db.C("registry_tokens").Exists(ctx, pgdoc.M{"_id": "revoked/pa/reg"}); err != nil || !found {
		t.Fatalf("account revocation lost the registry's retained-use marker: found %t, err %v", found, err)
	}
	call("PATCH", sbPath, `{"disabled":true}`, 200)
	find(sbxA, false, false)

	// A service account key must pick a provider at issue, because legacy provider stamping cannot see it.
	if ok, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"services": []any{}}, nil); err != nil || !ok {
		t.Fatalf("detach providers: %v", err)
	}
	call("POST", accounts+"/"+unused+"/sandbox-api-keys", `{"name":"runner"}`, 400)
	call("POST", "/project/pa/sandbox-api-keys", `{"name":"runner"}`, 200) // Existing member behavior.
}
