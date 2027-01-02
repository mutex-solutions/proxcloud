//go:build integration

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The routes on real records of a voter that runs but whose kit nobody took: each refuses, says why and leaves its rows.
func TestVaultRoutesBeforeCustody(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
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
	rows := audit.NewRepo(db)
	h := &Handler{repo: NewRepo(db), audit: audit.NewService(rows, nil), adminIssuer: "operator", adminClientID: "console"}
	h.SetPlatform(platformlife.NewStore(db, textcrypt.New("fixture-key")))
	h.SetVaultRegistration(platformlife.NewVaultJobs(h.platform, true, nil, nil))
	for _, c := range []string{externalServiceCollection, "auditEvent"} {
		if err := db.C(c).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.platform.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": "loc", "type": "CLOUD", "status": "PUBLIC",
		"config": map[string]any{"provider": "proxmox", "region": "az1", "regions": map[string]any{"az1": map[string]any{}}}}); err != nil {
		t.Fatal(err)
	}
	const id = "pi-0123abcd"
	in := &platformlife.Installation{ID: id, Name: "site", ServiceID: "loc", Rev: 4}
	in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{Enabled: true}
	in.Status.StoreBootstrapDone = true
	in.Status.Vault = &platformlife.VaultStatus{SealID: "seal-1", Onboarding: platformlife.VaultOnboarding{Operation: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", Phase: "removing_bootstrap"}}
	if _, err := db.C(platformlife.InstallationCollection).InsertOne(ctx, in); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	h.routePlatform(r)
	const base = "/platform/installations/" + id + "/vault"
	for _, tc := range []struct{ method, path, body, action, says string }{
		{"POST", base + "/publish", `{"rev":4,"confirm":"PUBLISH ` + id + `"}`, "VAULT_PUBLISH_PROVIDER", "not confirmed"},
		{"POST", base + "/custody", `{"recipient":"key","fingerprint":"AB CD"}`, "VAULT_ISSUE_RECOVERY_KIT", "not enrolled yet"},
		{"POST", base + "/custody/confirm", `{"answer":"typed-answer"}`, "VAULT_CONFIRM_RECOVERY_KIT", "not confirmed"},
		{"POST", base + "/snapshot", ``, "VAULT_SNAPSHOT", "No snapshot"},
		{"POST", base + "/certificates/renew", ``, "VAULT_RENEW_CERTIFICATES", "no enrolled Vault"},
		{"GET", base + "/export", ``, "VAULT_EXPORT", "Nothing was exported"},
		{"POST", base + "/withdraw", `{"rev":4,"confirm":"WITHDRAW VAULT ` + id + `"}`, "VAULT_WITHDRAW", "not published"},
	} {
		w := tuDo(r, tc.method, tc.path, tc.body, &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tc.says) || strings.Contains(w.Body.String(), "typed-answer") {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
		left, err := rows.QueryAll(ctx, audit.Filter{Action: tc.action}, 10)
		if err != nil || !slices.ContainsFunc(left, func(ev audit.AuditEvent) bool { return ev.Outcome == audit.OutcomeFailure && ev.ResourceID == id }) {
			t.Error(tc.action, "failure not recorded", err)
		}
	}
	for _, body := range []string{`{}`, `{"recipient":"key","fingerprint":"ab","confirm":"yes"}`, `{"recipient":"key","fingerprint":"ab","breakGlassRoleId":"x"}`} {
		if w := tuDo(r, "POST", base+"/custody", body, &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"}); w.Code != http.StatusBadRequest {
			t.Error(body, w.Code)
		}
	}
	for _, body := range []string{`{}`, `{"rev":4,"confirm":"WITHDRAW VAULT pi-99999999"}`} {
		if w := tuDo(r, "POST", base+"/withdraw", body, &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"}); w.Code != http.StatusBadRequest {
			t.Error(body, w.Code)
		}
	}
	w := tuDo(r, "GET", base, "", &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"phase":"removing_bootstrap"`) || !strings.Contains(w.Body.String(), `"rev":4`) || !strings.Contains(w.Body.String(), "vault/continue") || !strings.Contains(w.Body.String(), `"metering":false`) {
		t.Error(w.Code, w.Body)
	}
	h.SetVaultMetering(true)
	if w := tuDo(r, "GET", base, "", &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"}); !strings.Contains(w.Body.String(), `"metering":true`) {
		t.Error(w.Code, w.Body)
	}
	if w := tuDo(r, "GET", "/platform/installations/pi-99999999/vault", "", &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"}); w.Code != http.StatusNotFound {
		t.Error("unknown installation", w.Code)
	}

	// A Check that cannot read where Vault stands says so, in place of leaving Vault out.
	h.esSvc = externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
	h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(pve.Config{APIURL: "http://127.0.0.1:1", TokenID: "t", Secret: "s"}, "loc", "pc-")
	}
	const unread = "Managed Vault: its state could not be read."
	check := func() string {
		w := tuDo(r, "POST", "/platform/installations/"+id+"/preflight", "", &httpx.RequestContext{Sub: "op", Issuer: "operator", Azp: "console"})
		if w.Code != http.StatusOK {
			t.Error("check", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if body := check(); strings.Contains(body, unread) {
		t.Error(body)
	}
	if _, err := db.Pool.Exec(ctx, `ALTER TABLE "platformVaultJobs" RENAME TO unread; CREATE VIEW "platformVaultJobs" AS SELECT * FROM unread OFFSET 1/(pg_backend_pid()*0)`); err != nil {
		t.Fatal(err)
	}
	if body := check(); !strings.Contains(body, unread) {
		t.Error("the check leaves out a Vault whose state could not be read:", body)
	}
	if _, err := db.Pool.Exec(ctx, `DROP VIEW "platformVaultJobs"; ALTER TABLE unread RENAME TO "platformVaultJobs"`); err != nil {
		t.Fatal(err)
	}

	// The caller goes away while the registration is checked: the failure row is written all the same.
	gone, leave := context.WithCancel(ctx)
	h.vaultRegistration = goneCaller{leave}
	req := httptest.NewRequestWithContext(httpx.WithRC(gone, &httpx.RequestContext{Sub: "gone", Issuer: "operator", Azp: "console"}),
		"POST", base+"/publish", strings.NewReader(`{"rev":4,"confirm":"PUBLISH `+id+`"}`))
	r.ServeHTTP(httptest.NewRecorder(), req)
	left, err := rows.QueryAll(ctx, audit.Filter{ActorID: "gone"}, 10)
	if err != nil || len(left) != 2 || left[0].Outcome != audit.OutcomeFailure || left[0].ResourceMetadata["attemptId"] != left[1].ResourceMetadata["attemptId"] {
		t.Errorf("rows of a caller that went away: %+v, %v", left, err)
	}
}

// goneCaller is a check of the registration during which the caller goes away.
type goneCaller struct{ leave context.CancelFunc }

func (g goneCaller) WithVaultRegistrationEvidence(ctx context.Context, _, _, _ string, _ func(context.Context, *platformlife.Installation) error) error {
	g.leave()
	return ctx.Err()
}
