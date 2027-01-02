//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestAdminOutboundMail(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	must(err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pg) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	must(err)
	db, err := pgdoc.Connect(ctx, dsn)
	must(err)
	t.Cleanup(func() { db.Close(context.Background()) })

	audits := audit.NewRepo(db)
	h := &Handler{adminIssuer: "operator", repo: NewRepo(db), audit: audit.NewService(audits, nil)}
	must(db.C("adminPermission").Upsert(ctx, "reader", &AdminPermission{Sub: "reader", Role: "VIEWER", Accounts: []string{"reader"}}))
	router := chi.NewRouter()
	h.Routes(router)
	manager := &httpx.RequestContext{Sub: "manager", Issuer: "operator"}
	reader := &httpx.RequestContext{Sub: "reader", Issuer: "operator"}
	customer := &httpx.RequestContext{Sub: "customer", Issuer: "customer"}
	call := func(method, path, body string, caller *httpx.RequestContext, status int) []byte {
		t.Helper()
		w := tuDo(router, method, path, body, caller)
		if w.Code != status {
			t.Fatalf("%s %s %s: got %d %s, want %d", method, path, body, w.Code, w.Body, status)
		}
		return w.Body.Bytes()
	}
	const list, app, held = "/admin/outbound-mail", "/admin/outbound-mail/app1", "/admin/outbound-mail/held/app0-gateway"
	empty := func() {
		t.Helper()
		if got := strings.TrimSpace(string(call("GET", list, "", reader, 200))); got != `{"data":{"requests":[],"held":[]}}` {
			t.Fatalf("expected two empty lists, got %s", got)
		}
	}
	empty() // this portal has no apps

	p := project.NewHandler(nil, nil, nil, nil, h.audit, nil, nil, externalservice.NewService(externalservice.NewRepo(db), nil), nil, nil, "")
	must(p.SetApps(ctx, nil, db, nil))
	p.SetPublicIPs(project.NewPublicIPRepo(db))
	h.SetApps(p)
	empty() // nor has anybody installed one

	// No lock connection is set, as with a database or host that does not answer: a decision is stored, the firewall is not written.
	at := time.Now().UTC().Truncate(time.Microsecond)
	must(db.C("project").Upsert(ctx, "p1", pgdoc.M{"name": "Aurora"}))
	must(db.C(externalServiceCollection).Upsert(ctx, "svc", &externalservice.ExternalService{Name: "Primary", Type: externalservice.TypeCloud}))
	must(db.C("app_mail_grant").Upsert(ctx, "app1", pgdoc.M{
		"projectId": "p1", "serviceId": "svc", "rowId": "row1", "appName": "mail", "domain": "example.org", "hostName": "mx.example.org",
		"serverId": "101", "uuid": "uuid-1", "publicIp": "203.0.113.5", "mailboxIp": "203.0.113.6", "wanted": true,
		"state": "ALLOWED", "askedAt": at, "rev": 2, "doneRev": 2, "doneUuid": "uuid-1", "open": true,
	}))
	address := pgdoc.M{"serviceId": "svc", "networkId": "pub", "ip": "203.0.113.9", "createdAt": at}
	allocation, note := pgdoc.M{"projectId": "", "serverId": "mail:app0", "nic": "mail-hold"}, pgdoc.M{
		"addressId": "svc/pub/203.0.113.9", "projectId": "p0", "appId": "app0", "domain": "old.example.org", "points": "mx.old.example.org leads here"}
	for k, v := range address {
		allocation[k], note[k] = v, v
	}
	must(db.C("pvePublicIp").Upsert(ctx, "svc/pub/203.0.113.9", allocation))
	must(db.C("app_mail_address").Upsert(ctx, "app0-gateway", note))

	read := func(caller *httpx.RequestContext) outboundMailView {
		t.Helper()
		var reply struct{ Data outboundMailView }
		must(json.Unmarshal(call("GET", list, "", caller, 200), &reply))
		return reply.Data
	}
	call("DELETE", held, "", manager, 404) // recorded, not held yet
	note["heldSince"] = at
	must(db.C("app_mail_address").Upsert(ctx, "app0-gateway", note))

	const refuse = `{"state":"REFUSED","uuid":"uuid-1","note":"  Use the relay. "}`
	for _, caller := range []*httpx.RequestContext{customer, reader} {
		call("PUT", app, refuse, caller, 403)
		call("DELETE", held, "", caller, 403)
	}
	call("GET", list, "", customer, 403)
	for body, status := range map[string]int{
		`{"state":"REFUSED","uuid":"uuid-1","all":true}`:                                400,
		`{"state":"ASKED","uuid":"uuid-1"}`:                                             400,
		`{"state":"REFUSED","uuid":"uuid-1","note":"` + strings.Repeat("n", 301) + `"}`: 400,
		`{"state":"REFUSED","uuid":"uuid-2"}`:                                           409,
		`{"state":"REFUSED"}`:                                                           409,
	} {
		call("PUT", app, body, manager, status)
	}
	call("PUT", list+"/other", refuse, manager, 404)
	call("DELETE", list+"/held/other", "", manager, 404)
	got := read(reader)
	if len(got.Requests) != 1 || len(got.Held) != 1 {
		t.Fatalf("expected one request and one held address: %+v", got)
	}
	if r := got.Requests[0]; r.State != "ALLOWED" || !r.Applied || !r.Open || r.ProjectName != "Aurora" || r.ServiceName != "Primary" ||
		r.PublicIP != "203.0.113.5" || r.MailboxIP != "203.0.113.6" {
		t.Fatalf("a refused call changed the request: %+v", r)
	}
	if a := got.Held[0]; a.IP != "203.0.113.9" || a.Domain != "old.example.org" || a.Points != "mx.old.example.org leads here" || a.ServiceName != "Primary" {
		t.Fatalf("held address: %+v", a)
	}

	exec := func(sql string) {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql)
		must(err)
	}
	// Without its audit event a decision is not stored.
	must(db.C("auditEvent").Ensure(ctx))
	exec(`ALTER TABLE "auditEvent" ADD CONSTRAINT refused CHECK (false) NOT VALID`)
	call("PUT", app, refuse, manager, 500)
	exec(`ALTER TABLE "auditEvent" DROP CONSTRAINT refused`)
	if r := read(reader).Requests[0]; r.State != "ALLOWED" || !r.Applied {
		t.Fatalf("a decision without an audit event: %+v", r)
	}

	var decided struct{ Data project.MailGrantView }
	must(json.Unmarshal(call("PUT", app, refuse, manager, 200), &decided))
	for _, r := range []project.MailGrantView{decided.Data, read(reader).Requests[0]} {
		if r.State != "REFUSED" || r.Applied || !r.Open || r.Note != "Use the relay." || r.By != "manager" || r.DecidedAt == nil {
			t.Fatalf("a refusal that is not written yet must say that the port is open: %+v", r)
		}
	}
	// A caller who leaves once the body is read: the decision is stored, so the audit trail must have it.
	gone, leave := context.WithCancel(httpx.WithRC(ctx, manager))
	body := io.MultiReader(strings.NewReader(`{"state":"ALLOWED","uuid":"uuid-1"}`), leaver(leave))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("PUT", app, body).WithContext(gone))
	if r := read(reader).Requests[0]; gone.Err() == nil || w.Code != 200 || r.State != "ALLOWED" || r.Note != "" {
		t.Fatalf("decision of a caller who left: %d %s, %+v", w.Code, w.Body, r)
	}
	// The answer cannot be read after the decision is stored: the event is there all the same.
	exec(`ALTER TABLE project RENAME TO offline`)
	call("PUT", app, `{"state":"REFUSED","uuid":"uuid-1","note":"unread"}`, manager, 500)
	exec(`ALTER TABLE offline RENAME TO project`)
	if r := read(reader).Requests[0]; r.State != "REFUSED" || r.Note != "unread" {
		t.Fatalf("decision without an answer: %+v", r)
	}
	call("DELETE", held, "", manager, 200)
	call("DELETE", held, "", manager, 404)
	if got := read(manager); len(got.Held) != 0 {
		t.Fatalf("address still held: %+v", got.Held)
	}
	if found, err := db.C("pvePublicIp").Exists(ctx, pgdoc.M{"_id": "svc/pub/203.0.113.9"}); err != nil || found {
		t.Fatalf("address did not return to the pool: %t %v", found, err)
	}

	var events []audit.AuditEvent
	for deadline := time.Now().Add(3 * time.Second); len(events) < 4 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		events, err = audits.QueryAll(ctx, audit.Filter{}, 10)
		must(err)
	}
	seen := map[string]int{}
	for _, ev := range events {
		if ev.Actor == nil || ev.Actor.ID != "manager" || ev.Actor.IPAddress == "" || ev.EventContext != audit.ContextPlatform || ev.Outcome != audit.OutcomeSuccess {
			t.Fatalf("event: %+v, actor %+v", ev, ev.Actor)
		}
		for _, c := range ev.Changes {
			seen[fmt.Sprintf("%s %s %s %s %v>%v", ev.Action, ev.ResourceType, ev.ResourceID, c.Field, c.OldValue, c.NewValue)]++
		}
	}
	for want, n := range map[string]int{
		"UPDATE APP_OUTBOUND_MAIL app1 state <nil>>REFUSED": 2, "UPDATE APP_OUTBOUND_MAIL app1 state <nil>>ALLOWED": 1,
		"UPDATE APP_OUTBOUND_MAIL app1 appName <nil>>mail": 3, "DELETE HELD_MAIL_ADDRESS app0-gateway ip 203.0.113.9><nil>": 1,
	} {
		if len(events) != 4 || seen[want] != n {
			t.Fatalf("expected four events, %d with %q, got %+v", n, want, events)
		}
	}
}

type leaver context.CancelFunc

func (leave leaver) Read([]byte) (int, error) { leave(); return 0, io.EOF }
