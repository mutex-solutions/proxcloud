//go:build integration

package integration

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type issuedAccountToken struct {
	ID, Token, MadeBy, Level string
	Principal                struct{ ID, Type string }
	CreatedAt, ExpiresAt     time.Time
}

func TestServiceAccountLifecycle(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	store := f.db.C("access_tokens")
	f.projH.SetProjectTokens(store, 15)
	src := f.org("source", map[string]string{"owner": rbac.RoleOwner, "maker": rbac.RoleAdmin, "member": rbac.RoleMember, "limited": "LIMITED"})
	dst := f.org("target", map[string]string{"owner": rbac.RoleOwner})
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: src, Name: "LIMITED", Permissions: []string{"iam:manage", rbac.ProjectCloudResourceRead}}); err != nil {
		t.Fatal(err)
	}
	p, err := f.projSvc.CreateProject(ctx, "owner", "build", src, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.projSvc.CreateProject(ctx, "owner", "other", src, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := "/project/" + p.ID
	accounts := base + "/service-accounts"
	const create = `{"name":" deploy ","level":"manage"}`
	const read = `{"name":"check","level":"read"}`
	const full = `{"name":"check","level":"full"}`
	for _, body := range []string{`{}`, `{"level":"read","name":" "}`, `{"level":"all","name":"x"}`, `{"level":"read","name":"x","madeBy":"owner"}`, create + `{}`} {
		f.want("owner", "POST", accounts, body, 400)
	}
	f.want("member", "POST", accounts, create, 403)
	f.want("member", "GET", accounts, "", 403)
	f.want("limited", "POST", accounts, create, 403)
	f.person("outsider")
	f.want("outsider", "GET", accounts, "", 404)
	if code, _ := f.doRC(&httpx.RequestContext{Sub: "owner", PAT: true}, "POST", accounts, create); code != 403 {
		t.Fatal("personal token created a service account")
	}
	newAccount := func() string {
		t.Helper()
		code, body := f.do("maker", "POST", accounts, create)
		var out struct {
			Data struct {
				ID, ProjectID, MadeBy, Name, Level string
				Disabled                           bool
			}
		}
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data.ID == "" || out.Data.ProjectID != p.ID || out.Data.MadeBy != "maker" || out.Data.Name != "deploy" || out.Data.Level != "manage" || out.Data.Disabled {
			t.Fatalf("account: %d %s", code, body)
		}
		return out.Data.ID
	}
	id, second := newAccount(), newAccount()
	account := accounts + "/" + id
	tokens := account + "/access-tokens"
	mint := func(sub, path, body string) issuedAccountToken {
		t.Helper()
		code, result := f.do(sub, "POST", path, body)
		var out struct{ Data issuedAccountToken }
		if code != 200 || json.Unmarshal([]byte(result), &out) != nil {
			t.Fatalf("issue: %d", code)
		}
		tok := out.Data
		if tok.Token == "" || strings.Count(result, tok.Token) != 1 || tok.ID != auth.HashClientKeySecret(tok.Token) || tok.Principal.Type != "service_account" || tok.Principal.ID == "" || tok.MadeBy != sub || tok.ExpiresAt.Sub(tok.CreatedAt) != 15*24*time.Hour {
			t.Fatal("bad service token metadata or lifetime")
		}
		return tok
	}
	f.want("owner", "POST", tokens, full, 403)
	f.want("limited", "POST", tokens, create, 403)
	f.want("member", "POST", tokens, read, 403)
	f.want("owner", "POST", "/project/"+other.ID+"/service-accounts/"+id+"/access-tokens", read, 404)
	tok := mint("maker", tokens, create)
	another := mint("owner", accounts+"/"+second+"/access-tokens", read)
	if tok.Principal.ID != id || another.Principal.ID != second {
		t.Fatal("wrong account")
	}
	if code, _ := f.do("owner", "DELETE", tokens+"/"+tok.Token, ""); code != 404 {
		t.Fatal("revocation requires the ID, not the bearer")
	}
	f.want("owner", "DELETE", tokens+"/"+another.ID, "", 404)
	f.want("owner", "DELETE", "/project/"+other.ID+"/service-accounts/"+id, "", 404)
	f.want("member", "DELETE", account, "", 403)
	f.want("member", "PATCH", account, `{"disabled":true}`, 403)
	f.want("maker", "DELETE", base+"/access-tokens/"+tok.ID, "", 404)
	if code, body := f.do("owner", "GET", accounts+"?tokenMadeBy=maker", ""); code != 200 || !strings.Contains(body, id) || strings.Contains(body, second) {
		t.Fatal("exit review did not identify just the accounts whose tokens the member saw")
	}
	if code, body := f.do("owner", "GET", tokens, ""); code != 200 || !strings.Contains(body, tok.ID) || strings.Contains(body, `"token"`) || strings.Contains(body, tok.Token) || strings.Contains(body, another.ID) {
		t.Fatal("token list not limited to account metadata")
	}
	if code, body := f.do("maker", "GET", base+"/access-tokens", ""); code != 200 || strings.Contains(body, tok.ID) {
		t.Fatal("machine token on personal list")
	}
	for _, table := range []string{"access_tokens", "service_accounts", "auditEvent"} {
		var rows []pgdoc.M
		if err := f.db.C(table).Find(ctx, nil, &rows); err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(rows); strings.Contains(string(raw), tok.Token) {
			t.Fatalf("secret saved in %s", table)
		}
	}
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.projH.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Mount("/api/v1", f.router)
	call := func(tok issuedAccountToken, path string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("GET %s: got %d want %d", path, w.Code, want)
		}
	}
	counts := base + "/resources/counts"
	call(tok, counts, 200)
	// A token is not a snapshot of the account. An old portal can move its project without knowing about accounts.
	for _, change := range []struct {
		fields pgdoc.M
		status int
	}{
		{pgdoc.M{"disabled": true}, 401},
		{pgdoc.M{"disabled": false, "level": "read"}, 401},
		{pgdoc.M{"level": "manage", "projectId": other.ID}, 401},
		{pgdoc.M{"projectId": p.ID, "organizationId": dst}, 404},
		{pgdoc.M{"organizationId": src}, 200},
	} {
		if _, err := f.db.C("service_accounts").SetByID(ctx, id, change.fields, nil); err != nil {
			t.Fatal(err)
		}
		call(tok, counts, change.status)
	}
	sub, token, _, err := f.projH.LookupProjectToken(ctx, tok.ID)
	if err != nil || sub != id || !token.IsServiceAccount() {
		t.Fatal("token not resolved as its own principal")
	}
	machineCtx := httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub, ProjectToken: &token})
	users := user.NewRepo(f.db) // no issuer restriction
	if _, err := users.Require(machineCtx, sub); err != user.ErrNotCustomer {
		t.Fatalf("customer lookup: %v", err)
	}
	if _, err := users.FromClaims(machineCtx, user.Claims{Sub: sub}); err != user.ErrNotCustomer {
		t.Fatalf("customer creation: %v", err)
	}
	if _, err := f.projSvc.GetProject(machineCtx, sub, p.ID); err == nil {
		t.Fatal("visibility alone opened the project")
	}
	call(tok, accounts, 404)
	call(tok, "/project/"+other.ID+"/resources/counts", 404)
	call(tok, "/organizations/"+src+"/members", 403)
	expired := mint("maker", tokens, read)
	if _, err := store.SetByID(ctx, expired.ID, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	call(expired, counts, 401)
	f.want("owner", "DELETE", "/organizations/"+src+"/member/maker", "", 200)
	if _, err := f.db.C("users").DeleteOne(ctx, pgdoc.M{"sub": "maker"}); err != nil {
		t.Fatal(err)
	}
	call(tok, counts, 200)
	if found, err := f.db.C("users").Exists(ctx, pgdoc.M{"sub": pgdoc.M{"$in": []string{id, "maker"}}}); err != nil || found {
		t.Fatal("created a customer for a machine or its maker")
	}
	restore := unreadable(t, f.db, "service_accounts")
	call(tok, counts, 503)
	restore()
	f.projH.SetProjectTokens(store, 0)
	f.want("owner", "POST", accounts, create, 403)
	f.want("owner", "POST", tokens, read, 403)
	call(tok, counts, 200)
	f.want("owner", "DELETE", tokens+"/"+tok.ID, "", 200)
	call(tok, counts, 401)
	if code, body := f.do("owner", "GET", accounts+"?tokenMadeBy=maker", ""); code != 200 || !strings.Contains(body, `"data":[]`) {
		t.Fatalf("revoked token in departure review: %d %s", code, body)
	}
	f.projH.SetProjectTokens(store, 15)
	tok = mint("owner", tokens, read)
	f.want("owner", "PATCH", account, `{"disabled":null}`, 400)
	f.want("owner", "PATCH", account, `{"disabled":true}`, 200)
	call(tok, counts, 401)
	f.want("owner", "POST", tokens, read, 403)
	f.want("limited", "PATCH", account, `{"disabled":false}`, 403)
	f.want("owner", "PATCH", account, `{"disabled":false}`, 200)
	call(tok, counts, 401)
	// A move by an older portal disables the account in the view only. An explicit disable must still take effect.
	tok = mint("owner", tokens, read)
	if _, err := f.db.C("service_accounts").SetByID(ctx, id, pgdoc.M{"organizationId": dst}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "PATCH", account, `{"disabled":true}`, 200)
	if found, err := store.Exists(ctx, pgdoc.M{"_id": tok.ID}); err != nil || found {
		t.Fatalf("disable after a move kept the token: %v", err)
	}
	if ok, err := f.db.C("service_accounts").Exists(ctx, pgdoc.M{"_id": id, "disabled": true}); err != nil || !ok {
		t.Fatalf("disable after a move was not stored: %v", err)
	}
	f.want("owner", "PATCH", account, `{"disabled":false}`, 200)
	// Enabling it straight after such a move must not bring back the tokens of the organization it left.
	tok = mint("owner", tokens, read)
	if _, err := f.db.C("service_accounts").SetByID(ctx, id, pgdoc.M{"organizationId": dst}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "PATCH", account, `{"disabled":false}`, 200)
	call(tok, counts, 401)
	if found, err := store.Exists(ctx, pgdoc.M{"_id": tok.ID}); err != nil || found {
		t.Fatalf("enable after a move kept the token: %v", err)
	}
	tok = mint("owner", tokens, read)
	restore = unreadable(t, f.db, "auditEvent")
	f.want("owner", "DELETE", account, "", 500)
	restore()
	call(tok, counts, 200)
	f.want("owner", "DELETE", account, "", 200)
	call(tok, counts, 401)
	f.want("owner", "GET", tokens, "", 404)
	call(another, counts, 200)
	// A failed revocation or audit write must roll back the account change and the move too.
	for _, table := range []string{"access_tokens", "auditEvent"} {
		restore = unreadable(t, f.db, table)
		f.want("owner", "PUT", base+"/organization", `{"organizationId":"`+dst+`"}`, 500)
		restore()
		if f.project(p.ID).OrganizationID != src {
			t.Fatal("partial project move")
		}
		call(another, counts, 200)
	}
	f.want("owner", "PUT", base+"/organization", `{"organizationId":"`+dst+`"}`, 200)
	call(another, counts, 401)
	checkCredentialAudit(t, f.db, src, p.ID, audit.ActionUpdate, audit.ActorUser, "owner", "project_moved")
	if code, body := f.do("owner", "GET", accounts, ""); code != 200 || !strings.Contains(body, second) || !strings.Contains(body, `"disabled":true`) || !strings.Contains(body, `"disabledReason":"project_moved"`) {
		t.Fatalf("after move: %d %s", code, body)
	}
	secondPath := accounts + "/" + second
	f.want("owner", "POST", secondPath+"/access-tokens", read, 403)
	setStatus := func(status string) {
		t.Helper()
		if _, err := f.db.C("project").SetByID(ctx, p.ID, pgdoc.M{"status": status}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []string{project.StatusDisabled, project.StatusScheduledForDeletion} {
		setStatus(status)
		f.want("owner", "PATCH", secondPath, `{"disabled":false}`, 409)
	}
	setStatus(project.StatusEnabled)
	f.want("owner", "PATCH", secondPath, `{"disabled":false}`, 200)
	call(another, counts, 401)
	last := mint("owner", secondPath+"/access-tokens", read)
	call(last, counts, 200)
	for _, status := range []string{project.StatusScheduledForDeletion, project.StatusDeleteInProgress} {
		setStatus(status)
		call(last, counts, 404)
	}
	setStatus(project.StatusEnabled)
	call(last, counts, 200)
	for _, table := range []string{"service_accounts", "auditEvent"} {
		restore = unreadable(t, f.db, table)
		if err := f.projects.Delete(ctx, p.ID); err == nil {
			t.Fatalf("project deleted without %s", table)
		}
		restore()
		call(last, counts, 200)
	}
	if err := f.projects.Delete(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	call(last, counts, 401)
	checkCredentialAudit(t, f.db, dst, p.ID, audit.ActionDelete, audit.ActorSystem, "system", "project_deleted")
	for _, table := range []string{"access_tokens", "service_accounts"} {
		if n, err := f.db.C(table).Count(ctx, pgdoc.M{}); err != nil || n != 0 {
			t.Fatalf("project left %d rows in %s: %v", n, table, err)
		}
	}
}

func checkCredentialAudit(t *testing.T, db *pgdoc.DB, orgID, projectID, action, actorType, actorID, reason string) {
	t.Helper()
	var events []audit.AuditEvent
	filter := pgdoc.M{"projectId": projectID, "resourceType": "PROJECT_CREDENTIALS", "action": action}
	if err := db.C("auditEvent").Find(t.Context(), filter, &events); err != nil || len(events) != 1 {
		t.Fatalf("%s: got %d credential events, want one at commit: %v", reason, len(events), err)
	}
	ev := events[0]
	if ev.OrganizationID != orgID || ev.EventContext != audit.ContextProject || ev.ResourceID != projectID || ev.Outcome != audit.OutcomeSuccess ||
		ev.Actor == nil || ev.Actor.Type != actorType || ev.Actor.ID != actorID || ev.Actor.Credential != "" {
		t.Fatalf("%s: wrong audit scope or actor", reason)
	}
	m := ev.ResourceMetadata
	if len(m) != 3 || m["reason"] != reason || m["serviceAccounts"] != 1.0 || m["revokedTokens"] != 1.0 {
		t.Fatalf("%s: expected only the reason and affected account and token counts", reason)
	}
}

func TestServiceAccountStaleProjectMove(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	owner := map[string]string{"owner": rbac.RoleOwner}
	src, dst, other := f.org("source", owner), f.org("first", owner), f.org("second", owner)
	for id, source := range map[string]any{"assigned": src, "empty": "", "missing": nil} {
		doc := pgdoc.M{"_id": id, "status": "ENABLED"}
		if source != nil {
			doc["organizationId"] = source
		}
		mustInsert(t, f.db, "project", doc)
		first, stale := f.project(id), f.project(id)
		if _, err := f.projSvc.MoveToOrganization(ctx, first, dst, "owner", first.Status); err != nil {
			t.Fatalf("%s: first move: %v", id, err)
		}
		// Credentials issued by the new organization must survive the stale move.
		mustInsert(t, f.db, "service_accounts", pgdoc.M{"_id": id, "projectId": id, "organizationId": dst, "disabled": false})
		mustInsert(t, f.db, "access_tokens", pgdoc.M{"projectId": id, "principal": pgdoc.M{"type": "service_account", "id": id}})
		_, err := f.projSvc.MoveToOrganization(ctx, stale, other, "owner", stale.Status)
		if e, ok := err.(*httpx.HTTPError); !ok || e.Status != 409 || f.project(id).OrganizationID != dst {
			t.Fatalf("%s: stale move should conflict: %v", id, err)
		}
		if ok, err := f.db.C("service_accounts").Exists(ctx, pgdoc.M{"_id": id, "disabled": false}); err != nil || !ok {
			t.Fatalf("%s: account no longer active: %v", id, err)
		}
		if ok, err := f.db.C("access_tokens").Exists(ctx, pgdoc.M{"projectId": id}); err != nil || !ok {
			t.Fatalf("%s: token no longer present: %v", id, err)
		}
		if ok, err := f.db.C("auditEvent").Exists(ctx, pgdoc.M{"projectId": id, "resourceType": "PROJECT_CREDENTIALS"}); err != nil || ok {
			t.Fatalf("%s: unexpected credential event: %v", id, err)
		}
	}
}

func TestServiceAccountResourceAudit(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	f.cluster.autoReady = true
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	const accounts = "/project/pa/service-accounts"
	const create = `{"name":"runner","level":"manage"}`
	code, body := f.do(sbxA, "POST", accounts, create)
	var account struct{ Data struct{ ID string } }
	if code != 200 || json.Unmarshal([]byte(body), &account) != nil {
		t.Fatalf("create: %d", code)
	}
	id := account.Data.ID
	code, body = f.do(sbxA, "POST", accounts+"/"+id+"/access-tokens", create)
	var out struct{ Data issuedAccountToken }
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("mint: %d", code)
	}
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.h.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Route("/api/v1", f.h.Routes)
	req := httptest.NewRequest("POST", "/api/v1/project/pa/cloud", strings.NewReader(`{"type":"SANDBOX","data":{"template":"python","timeoutSeconds":600}}`))
	req.Header.Set("Authorization", "Bearer "+out.Data.Token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 || f.cluster.count() != 1 {
		t.Fatalf("write: %d", w.Code)
	}
	rows := auditRows(t, f.db, audit.Filter{ProjectID: "pa"}, 3)
	for _, ev := range rows {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), out.Data.Token) {
			t.Fatal("logged secret")
		}
		if ev.ResourceType == "ACCESS_TOKEN" && (ev.ResourceMetadata["serviceAccountId"] != id || ev.ResourceID != out.Data.ID) {
			t.Fatal("issue event lost the account or token ID")
		}
		if ev.ResourceType == "ACCESS_TOKEN" || ev.ResourceType == "SERVICE_ACCOUNT" {
			if ev.Actor.Type != "USER" || ev.Actor.ID != sbxA {
				t.Fatal("wrong management actor")
			}
		} else if ev.Actor.Type != "SERVICE_ACCOUNT" || ev.Actor.ID != id || ev.Actor.DisplayName != "runner" || ev.Actor.Credential != out.Data.ID {
			t.Fatalf("incorrect resource audit actor: %+v", ev.Actor)
		}
	}
}
