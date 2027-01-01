package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultReconcileRestored(t *testing.T) {
	created := time.Date(2026, 12, 30, 1, 2, 3, 4000, time.UTC)
	intent, err := vault.NewIntent(vaultProjectID, "store")
	if err != nil {
		t.Fatal(err)
	}
	const a, b, c, d, e = "aaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccc", "dddddddddddddddddddddddd", "eeeeeeeeeeeeeeeeeeeeeeee"
	l := vaultLedger{Binding: vault.Binding{Intent: intent, ID: "child"},
		Secrets: map[string]vaultSlot{"same": {ID: a, CreatedAt: created, Version: 2}, "older": {ID: b, CreatedAt: created, Version: 5}, "gone": {ID: c, CreatedAt: created, Version: 1},
			"replaced": {ID: d, CreatedAt: created, Version: 1}, "unsettled": {ID: e, Pending: true}},
		Keys:               map[string]vaultSlot{"same": {ID: "ffffffffffffffffffffffff", Version: 1}, "older": {ID: "111111111111111111111111", Version: 3}, "gone": {ID: "222222222222222222222222", Version: 1}},
		QuarantinedSecrets: []string{"held", "held/gone"}}
	item := func(id string, at time.Time, version uint64) vault.History {
		return vault.History{ItemID: id, CreatedAt: at, Current: version}
	}
	next, diff := l.reconcile(map[string]vault.History{"same": item(a, created, 2), "older": item(b, created, 4), "replaced": item(a, created.Add(-time.Hour), 9), "unsettled": item(e, created, 1),
		"held": item(c, created, 1), "new": item("", created, 1)}, map[string]uint64{"same": 1, "older": 2, "new": 1})
	want := `{"lostSecrets":["gone","replaced","held/gone"],"changedSecrets":[{"name":"older","recorded":5,"restored":4},{"name":"unsettled","recorded":0,"restored":1}],"unknownSecrets":["new","replaced"],` +
		`"lostKeys":["gone"],"changedKeys":[{"name":"older","recorded":3,"restored":2}],"unknownKeys":["new"]}`
	if got, err := json.Marshal(diff); err != nil || string(got) != want {
		t.Fatalf("difference %s", got)
	}
	if !next.valid(l.Binding) || !slices.Equal(vaultNames(next.Secrets), []string{"older", "same", "unsettled"}) || !slices.Equal(vaultNames(next.Keys), []string{"older", "same"}) ||
		!slices.Equal(next.QuarantinedSecrets, []string{"held", "new", "replaced"}) || !slices.Equal(next.QuarantinedKeys, []string{"new"}) ||
		next.Secrets["older"].Version != 4 || next.Secrets["unsettled"] != (vaultSlot{ID: e, CreatedAt: created, Version: 1}) || next.Keys["older"].Version != 2 {
		t.Fatalf("ledger %+v", next)
	}
	if len(l.Secrets) != 5 || next.counts() != (vaultCounts{Secrets: 6, Keys: 3}) {
		t.Fatal("changed the old ledger, or a quarantined name takes no place", next.counts())
	}
	next.Secrets["new"] = vaultSlot{ID: d}
	if next.valid(l.Binding) {
		t.Fatal("one name with a slot and in quarantine")
	}
}

// The whole review over the routes of the console, with the real client.
func TestVaultReviewPostgres(t *testing.T) {
	f := vaultNativeFixture(t)
	db, ctx := f.db, t.Context()
	site := &cutoverSite{rows: map[string]any{}}
	client := revocationClient(t, site)
	h := f.handler(client)
	site.removalSite = removalSite{revocationGate: revocationGate{f.g, client}}
	f.v.access, f.v.login, f.v.bindings = site, site, vaultBindingStore{db}
	f.v.quota = func(ctx context.Context, id string, s vaultSite) (*vaultQuota, error) {
		return loadVaultQuota(ctx, db, id, s)
	}
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// A role that reads secrets, and an administrator who joins later.
	reader := rbac.RolePermissions(rbac.RoleMember)
	must(db.C("roleDefinition").InsertOne(ctx, org.Role{ID: "r1", OrganizationID: f.member.OrganizationID, Name: "READER", Permissions: append(slices.Clone(reader), rbac.VaultRead)}))
	must(db.C("organization_members").InsertOne(ctx, org.Member{ID: "m-reader", OrganizationID: f.member.OrganizationID, Sub: "reader", Roles: []string{"READER"}}))
	must(db.C("organization_members").InsertOne(ctx, org.Member{ID: "m-plain", OrganizationID: f.member.OrganizationID, Sub: "plain", Roles: []string{rbac.RoleMember}}))
	must(db.C("users").InsertOne(ctx, user.User{ID: "r", Sub: "reader", Email: "reader@example.invalid"}))
	must(db.C("project").SetByID(ctx, vaultProjectID, pgdoc.M{"name": "shop", "memberships": []Membership{{Sub: "reader", Role: "MEMBER"}, {Sub: "plain", Role: "MEMBER"}}}, nil))

	// The snapshot has an older version, an older key, and two names that the ledger does not know.
	ns, created := f.scope.Namespace.Path, time.Date(2026, 12, 30, 1, 2, 3, 0, time.UTC)
	item := func(id string) map[string]any {
		return map[string]any{"current_version": 1, "created_time": created, "custom_metadata": map[string]string{"pc_item": id},
			"versions": map[string]any{"1": map[string]any{"destroyed": false, "deletion_time": ""}}}
	}
	key := func(name string, latest int) map[string]any {
		return map[string]any{"name": name, "type": "aes256-gcm96", "latest_version": latest, "min_decryption_version": 1, "exportable": false, "allow_plaintext_backup": false, "deletion_allowed": false, "derived": false}
	}
	namespace := map[string]any{"id": f.scope.Namespace.ID, "path": ns + "/", "custom_metadata": map[string]string{"pc_project": vaultProjectID, "pc_service": f.scope.Namespace.ServiceID}}
	site.rows[" sys/namespaces/"+ns] = namespace
	if err := (&vaultSetup{client: client, token: "parent"}).prepare(ctx, f.scope.Namespace); err != nil {
		t.Fatal(err)
	}
	known, stranger := vaultSlot{ID: vaultRandomID(), CreatedAt: created, Version: 2}, vaultRandomID()
	for path, row := range map[string]any{"secret/metadata/shop/db": item(known.ID), "secret/metadata/shop/unknown": item(stranger), "transit/keys/orders": key("orders", 2), "transit/keys/stray": key("stray", 1),
		"secret/data/shop/db":      map[string]any{"data": map[string]string{"user": "private-value"}, "metadata": map[string]any{"version": 1}},
		"secret/data/shop/unknown": map[string]any{"data": map[string]string{"user": "private-value"}, "metadata": map[string]any{"version": 1}},
		"sys/auth":                 map[string]any{"approle/": map[string]string{"type": "approle"}}} {
		site.rows[ns+" "+path] = row
	}
	closed := f.scope
	closed.Phase, closed.Generation, closed.RecoveryCase = vaultReview, vaultRandomID(), "aa222222-2222-4222-a222-222222222222"
	must(db.C("vault_bindings").Replace(ctx, closed.ID, closed))
	must(nil, db.C("vault_inventory").Upsert(ctx, closed.ID, vaultLedger{Binding: closed.Namespace, InventoryRevision: pgdoc.NewID(),
		Secrets: map[string]vaultSlot{"shop/db": known, "shop/lost": {ID: vaultRandomID(), CreatedAt: created, Version: 1}}, Keys: map[string]vaultSlot{"orders": {ID: vaultRandomID(), Version: 3}}}))
	must(nil, closeVaultGrants(ctx, db, closed.ID, pgdoc.M{"state": loginBlocked, "role": "", "accessor": "", "scope.generation": closed.Generation, "scope.recoveryCase": closed.RecoveryCase}))

	router := chi.NewRouter()
	h.vaultRoutes(router)
	ask := func(sub, method, path, body string) (int, string) {
		h.vaultRates.mu.Lock()
		h.vaultRates.buckets = nil
		h.vaultRates.mu.Unlock()
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		r := httptest.NewRequest(method, "/project/"+vaultProjectID+"/vault"+path+sep+"serviceId=store&location=site", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub, SignInExpiry: time.Now().Add(time.Hour)})))
		return w.Code, w.Body.String()
	}
	expect := func(what string, code int, sub, method, path, body string) string {
		t.Helper()
		got, answer := ask(sub, method, path, body)
		if got != code {
			t.Errorf("%s: %s %s answered %d, want %d: %s", what, method, path, got, code, answer)
		}
		return answer
	}
	show := func() (view vaultReviewView) {
		t.Helper()
		var answer struct{ Data vaultReviewView }
		body := expect("review", 200, "customer", "GET", "/review", "")
		if strings.Contains(body, "private-value") || json.Unmarshal([]byte(body), &answer) != nil {
			t.Fatal("not a review", body)
		}
		return answer.Data
	}
	confirm := func(digest string) string { return fmt.Sprintf(`{"confirm":"shop","digest":%q}`, digest) }
	still := func(want vaultBindingRecord) {
		t.Helper()
		if row, _, err := f.v.bindings.load(ctx, closed.ID); err != nil || row != want {
			t.Fatal("binding", row, err)
		}
	}

	reveal, encrypt := `{"path":"shop/db","version":1}`, `{"plaintext":"AAAA"}`
	for _, q := range [][3]string{{"GET", "/metadata", ""}, {"POST", "/enable", "{}"}, {"GET", "/secrets", ""}, {"GET", "/versions?path=shop/db", ""}, {"POST", "/reveal", reveal},
		{"PUT", "/secrets", `{"path":"shop/db","cas":1,"fields":{"a":"b"}}`}, {"POST", "/versions/delete", reveal}, {"POST", "/versions/undelete", reveal}, {"POST", "/versions/restore", `{"path":"shop/db","version":1,"cas":2}`},
		{"POST", "/destroy", fmt.Sprintf(`{"path":"shop/db","version":1,"itemId":%q,"confirmation":"shop/db 1"}`, known.ID)}, {"POST", "/forget", fmt.Sprintf(`{"path":"shop/db","itemId":%q,"confirmation":"shop/db"}`, known.ID)},
		{"GET", "/keys", ""}, {"POST", "/keys", `{"name":"fresh"}`}, {"POST", "/keys/orders/rotate", `{"expectedVersion":2}`}, {"POST", "/keys/orders/encrypt", encrypt}, {"POST", "/keys/orders/decrypt", `{"ciphertext":"vault:v1:AAAA"}`},
		{"POST", "/keys/orders/delete", `{"expectedVersion":2,"confirm":"orders"}`}, {"GET", "/approles", ""}, {"POST", "/approles", `{"name":"app","path":"shop/db"}`}, {"GET", "/sessions", ""}, {"POST", "/token", "{}"},
		{"POST", "/quarantine/release", `{"path":"shop/unknown","confirmation":"shop/unknown"}`}} {
		expect("in review", 409, "customer", q[0], q[1], q[2])
	}
	if _, err := h.VaultAppRead(ctx, f.g.target.installation, ns, appToken, "shop/db", 1); err != vault.ErrDenied {
		t.Error("an application read during a review", err)
	}
	if body := expect("overview", 200, "customer", "GET", "", ""); !strings.Contains(body, `"state":"review"`) || !strings.Contains(body, `"canReview":true`) {
		t.Error(body)
	}
	if body := expect("overview", 200, "reader", "GET", "", ""); !strings.Contains(body, `"canReview":false`) {
		t.Error(body)
	}

	view := show()
	for _, sub := range []string{"reader", "plain"} {
		expect(sub, 403, sub, "GET", "/review", "")
		expect(sub, 403, sub, "POST", "/review", confirm(view.Digest))
	}
	if got, _ := json.Marshal(view.vaultDifference); !view.Usable || string(got) != `{"lostSecrets":["shop/lost"],"changedSecrets":[{"name":"shop/db","recorded":2,"restored":1}],"unknownSecrets":["shop/unknown"],"lostKeys":[],"changedKeys":[{"name":"orders","recorded":3,"restored":2}],"unknownKeys":["stray"]}` {
		t.Errorf("difference %s", got)
	}
	if want := []vaultReviewMember{{f.member.ID, "customer", true, true, true}, {"m-reader", "reader@example.invalid", true, false, false}}; !slices.Equal(view.Members, want) || !slices.Equal(view.Logins, []string{f.login.Name}) {
		t.Errorf("members %+v, logins %v", view.Members, view.Logins)
	}

	// Nothing opens for a wrong name, another list, an unreadable or a missing namespace.
	expect("wrong name", 400, "customer", "POST", "/review", strings.Replace(confirm(view.Digest), "shop", "other", 1))
	expect("another list", 409, "customer", "POST", "/review", confirm(strings.Repeat("0", 64)))
	site.busy = ns + " secret/metadata/shop/db"
	expect("no answer", 503, "customer", "GET", "/review", "")
	expect("no answer", 503, "customer", "POST", "/review", confirm(view.Digest))
	site.busy = ""
	delete(site.rows, " sys/namespaces/"+ns)
	gone := show()
	if gone.Usable || len(gone.LostSecrets) != 2 {
		t.Errorf("a namespace that the backup does not have: %+v", gone)
	}
	expect("missing namespace", 409, "customer", "POST", "/review", confirm(gone.Digest))
	site.rows[" sys/namespaces/"+ns] = namespace
	must(db.C("organization_members").InsertOne(ctx, org.Member{ID: "m-later", OrganizationID: f.member.OrganizationID, Sub: "later", Roles: []string{rbac.RoleAdmin}}))
	expect("another member since", 409, "customer", "POST", "/review", confirm(view.Digest))
	view = show()
	// The same person with a new membership is another decision.
	must(db.C("organization_members").DeleteByID(ctx, "m-later"))
	must(db.C("organization_members").InsertOne(ctx, org.Member{ID: "m-again", OrganizationID: f.member.OrganizationID, Sub: "later", Roles: []string{rbac.RoleAdmin}}))
	expect("another membership since", 409, "customer", "POST", "/review", confirm(view.Digest))
	still(closed)

	expect("confirmed", 200, "customer", "POST", "/review", confirm(show().Digest))
	ready := closed
	ready.Phase = vaultReady
	still(ready)
	expect("no review left", 409, "customer", "GET", "/review", "")
	if body := expect("restored secret", 200, "customer", "POST", "/reveal", reveal); !strings.Contains(body, "private-value") {
		t.Error(body)
	}
	expect("restored key", 200, "customer", "POST", "/keys/orders/encrypt", encrypt)
	if body := expect("list", 200, "customer", "GET", "/secrets", ""); !strings.Contains(body, `"paths":["shop/db"]`) || !strings.Contains(body, `"quarantined":["shop/unknown"]`) {
		t.Error("lost or unknown names", body)
	}
	if body := expect("list", 200, "customer", "GET", "/keys", ""); !strings.Contains(body, `"quarantined":["stray"]`) {
		t.Error(body)
	}
	if body := expect("overview", 200, "customer", "GET", "", ""); !strings.Contains(body, `"secretCount":2,"keyCount":2`) {
		t.Error("a quarantined name does not count", body)
	}

	// The restored namespace can be metered again, and nobody pays for a quarantined name.
	must(db.C("organization").InsertOne(ctx, pgdoc.M{"id": f.member.OrganizationID, "billingProfileId": "payer"}))
	must(db.C("billingProfile").InsertOne(ctx, billing.BillingProfile{ID: "payer", Status: billing.StatusActive}))
	const slowInstallation = "pi-4321dcba"
	var slowService externalservice.ExternalService
	if ok, err := db.C("externalService").Get(ctx, ready.Namespace.ServiceID, &slowService); err != nil || !ok {
		t.Fatal("load Vault provider", err)
	}
	slowService.ID = "slow-vault"
	slowService.Config["platformInstallationId"] = slowInstallation
	must(db.C("externalService").InsertOne(ctx, slowService))
	for i := range 3 {
		// These bindings all sort before the healthy project's binding.
		project := fmt.Sprintf("%024x", i+1)
		intent, err := vault.NewIntent(project, slowService.ID)
		must(nil, err)
		row := ready
		row.ID, row.Namespace, row.Owner.Installation = project+":"+slowService.ID, vault.Binding{Intent: intent, ID: "child"}, slowInstallation
		must(db.C("vault_bindings").InsertOne(ctx, row))
		must(db.C("project").InsertOne(ctx, Project{ID: project, OrganizationID: row.Owner.Organization, Status: StatusEnabled, Services: []any{
			pgdoc.M{"serviceId": slowService.ID, "provider": "vault", "region": row.Owner.Region},
			pgdoc.M{"serviceId": row.Owner.Location, "provider": "proxmox", "region": row.Owner.Region},
		}}))
	}
	slow := &slowMeteringSite{cutoverSite: site, installation: slowInstallation}
	f.v.access = slow
	pass, stop := context.WithTimeout(ctx, 5*time.Second)
	h.ReconcileVaultUsage(pass)
	stop()
	f.v.access = site
	if slow.visits != 1 {
		t.Fatalf("expected sampling to leave the installation after one timed-out visit, got %d visits", slow.visits)
	}
	var seen []cloud.VaultUsageObservation
	if err := db.C("vault_usage_observations").Find(ctx, pgdoc.M{}, &seen); err != nil || len(seen) != 1 || seen[0].Scope.Installation != ready.Owner.Installation || seen[0].Secrets != 1 || seen[0].Keys != 1 {
		t.Fatalf("metered %+v %v", seen, err)
	}

	// A quarantined name cannot be read, used or written over until it is released.
	unknown := strings.Replace(reveal, "shop/db", "shop/unknown", 1)
	expect("quarantined", 404, "customer", "POST", "/reveal", unknown)
	expect("quarantined", 404, "customer", "GET", "/versions?path=shop/unknown", "")
	expect("quarantined", 404, "customer", "POST", "/keys/stray/encrypt", encrypt)
	expect("quarantined", 409, "customer", "PUT", "/secrets", `{"path":"shop/unknown","cas":0,"fields":{"a":"b"}}`)
	expect("quarantined", 409, "customer", "POST", "/keys", `{"name":"stray"}`)
	release := `{"path":"shop/unknown","confirmation":"shop/unknown"}`
	expect("release", 403, "reader", "POST", "/quarantine/release", release)
	expect("release", 400, "customer", "POST", "/quarantine/release", `{"path":"shop/unknown","confirmation":"shop"}`)
	expect("release", 404, "customer", "POST", "/quarantine/release", `{"path":"shop/db","confirmation":"shop/db"}`)
	expect("release", 200, "customer", "POST", "/quarantine/release", release)
	expect("release", 200, "customer", "POST", "/quarantine/release", `{"key":"stray","confirmation":"stray"}`)
	expect("released", 200, "customer", "POST", "/reveal", unknown)
	expect("released", 200, "customer", "POST", "/keys/stray/encrypt", encrypt)
	l, err := loadVaultQuota(ctx, db, closed.ID, vaultSite{binding: closed.Namespace, secretLimit: 100, keyLimit: 10})
	if err != nil || len(l.QuarantinedSecrets)+len(l.QuarantinedKeys) != 0 || l.Secrets["shop/unknown"] != (vaultSlot{ID: stranger, CreatedAt: created, Version: 1}) {
		t.Fatal("not released", l, err)
	}

	// The login of before the restore stays ended, and its name gets free again.
	h.RetryVaultRevocations(ctx)
	var login vaultLogin
	if ok, err := db.C(vaultLoginTable).Get(ctx, f.login.ID, &login); err != nil || !ok || login.State != loginRevoked {
		t.Fatal("the earlier login was not retired", login.State, err)
	}
	if body := expect("logins", 200, "customer", "GET", "/approles", ""); !strings.Contains(body, `"logins":[]`) {
		t.Error("the name of the earlier login is not free", body)
	}

	// An intact wide tree stays usable when the recovery still requires review.
	for i := range 70 {
		path, id := fmt.Sprintf("app%d/db/prod/password", i), vaultRandomID()
		site.rows[ns+" secret/metadata/"+path] = item(id)
		l.Secrets[path] = vaultSlot{ID: id, CreatedAt: created, Version: 1}
	}
	must(nil, db.C("vault_inventory").Upsert(ctx, closed.ID, l.vaultLedger))
	must(db.C("vault_bindings").Replace(ctx, closed.ID, closed))
	if view := show(); !view.Usable || !view.vaultDifference.empty() {
		t.Fatalf("wide inventory should be usable with no differences: %+v", view.vaultDifference)
	} else {
		expect("wide inventory confirmed", 200, "customer", "POST", "/review", confirm(view.Digest))
	}
	still(ready)
}

type slowMeteringSite struct {
	*cutoverSite
	installation string
	visits       int
}

func (s *slowMeteringSite) WithVaultAccess(ctx context.Context, installation, service, location, region string, use func(context.Context, *platformlife.Installation, bool) error) error {
	if installation == s.installation {
		s.visits++ // This installation must always be visited sequentially.
		check, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		<-check.Done()
		return errors.Join(platformlife.ErrVaultAccessClosed, check.Err())
	}
	return s.cutoverSite.WithVaultAccess(ctx, installation, service, location, region, use)
}

func (s *cutoverSite) WithVaultMetadata(_ context.Context, _, _, _, _ string, read func(string, string) error) error {
	return read(s.in.Status.Vault.Workload.ClusterID, s.in.Status.Vault.SealID)
}

func (s *cutoverSite) VaultUsageContinuity(context.Context, *platformlife.Installation, string, string) (string, error) {
	return strings.Repeat("a", 64), nil
}

// serveUse answers what an ordinary request does after a restore.
func (s *cutoverSite) serveUse(w http.ResponseWriter, r *http.Request, path string) bool {
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(path, "auth/token/create/"):
		role := []string{strings.TrimPrefix(path, "auth/token/create/")}
		json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "console-child", "accessor": "child", "policies": role, "token_policies": role, "token_type": "service", "lease_duration": 60, "renewable": false}})
	case r.Method == http.MethodPost && path == "auth/token/revoke-self":
		w.WriteHeader(204)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "transit/encrypt/"):
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"ciphertext": "vault:v2:AAAA"}})
	default:
		return false
	}
	return true
}
