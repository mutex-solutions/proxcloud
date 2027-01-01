//go:build integration

package project

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// describedSite is an open site with a backup and a workload edge.
type describedSite struct {
	*openSite
	taken   time.Time
	late    bool
	edge    error
	console bool
}

func (s *describedSite) VaultBackupTaken(context.Context, string) (time.Time, bool, error) {
	return s.taken, s.late, nil
}
func (s *describedSite) VaultNativeReady(context.Context, *platformlife.Installation) error {
	return s.edge
}
func (s *describedSite) VaultUIReady(context.Context, *platformlife.Installation) bool {
	return s.console
}

// lostBindings fails from the third read on: the one that the answer makes.
type lostBindings struct {
	vaultBindings
	reads int
}

func (b *lostBindings) load(ctx context.Context, id string) (vaultBindingRecord, bool, error) {
	if b.reads++; b.reads > 2 {
		return vaultBindingRecord{}, false, vault.ErrUnavailable
	}
	return b.vaultBindings.load(ctx, id)
}

func TestVaultOverviewDetails(t *testing.T) {
	e := newFnEnv(t)
	upsert := vaultProject(e)
	if _, err := e.db.C("organization_members").InsertOne(e.ctx, pgdoc.M{"organizationId": "org", "sub": "plain", "roles": []string{"MEMBER"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.C("project").SetByID(e.ctx, vaultProjectID, pgdoc.M{"memberships": []Membership{{Sub: "vault-admin", Role: RoleOwner}, {Sub: "plain", Role: RoleMember}}}, nil); err != nil {
		t.Fatal(err)
	}
	intent, err := vault.NewIntent(vaultProjectID, "store")
	if err != nil {
		t.Fatal(err)
	}
	id, now := vaultProjectID+":store", time.Now().UTC().Truncate(time.Second)
	row := vaultBindingRecord{ID: id, Owner: vaultOwner{"org", "pi-1234abcd", "pve", "az1", "cluster", "seal"}, Namespace: vault.Binding{Intent: intent, ID: "child"}, Phase: vaultReady}
	rows := map[string]any{
		"sys/namespaces/" + intent.Path: map[string]any{"id": "child", "path": intent.Path + "/", "custom_metadata": map[string]string{"pc_project": vaultProjectID, "pc_service": "store"}},
		"sys/mounts/secret":             map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":            map[string]string{"type": "transit"},
		"secret/config":                 map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":           map[string]bool{"disable_upsert": true},
	}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := rows[strings.TrimPrefix(r.URL.Path, "/v1/")]
		if policy, ok := strings.CutPrefix(r.URL.Path, "/v1/sys/policies/acl/"); ok && r.Method != http.MethodGet {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			in["name"] = policy
			rows["sys/policies/acl/"+policy] = in
			w.WriteHeader(204)
			return
		} else if role, ok := strings.CutPrefix(r.URL.Path, "/v1/auth/token/roles/"); ok && r.Method != http.MethodGet {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			rows["auth/token/roles/"+role] = in
			w.WriteHeader(204)
			return
		}
		if data == nil {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	ns, err := client.VerifyNamespace(e.ctx, "parent", row.Namespace)
	if err != nil || ns.PrepareProjectPolicies(e.ctx, "parent") != nil {
		t.Fatal("setup", err)
	}
	site := &describedSite{openSite: &openSite{client: client}, taken: now.Add(-3 * time.Hour)}
	site.in.ID, site.in.ServiceID = "pi-1234abcd", "pve"
	site.in.Spec.Vault = &platformlife.VaultSpec{Host: "vault.example.test"}
	site.in.Status.Providers = &platformlife.ProviderIDs{Vault: "store"}
	site.in.Status.Vault = &platformlife.VaultStatus{SealID: "seal", Workload: platformlife.VaultWorkload{ClusterID: "cluster"}}
	e.h.vaultGuard = func(context.Context, *httpx.RequestContext) error { return nil }
	e.h.vaultProvider = &vaultProvider{db: e.db, access: site, login: site, bindings: vaultBindingStore{e.db},
		hasInventory: func(context.Context, string) (bool, error) { return false, nil },
		quota: func(ctx context.Context, id string, s vaultSite) (*vaultQuota, error) {
			return loadVaultQuota(ctx, e.db, id, s)
		}}
	get := func(sub string) (s vaultSummary, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/project/"+vaultProjectID+"/vault?serviceId=store&location=pve", nil)
		e.router.ServeHTTP(w, r.WithContext(httpx.WithRC(e.ctx, &httpx.RequestContext{Sub: sub})))
		var out struct{ Data vaultSummary }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatal(sub, w.Code, w.Body, err)
		}
		return out.Data, w.Body.String()
	}

	// Before enabling: limits, backup and voters, but no price is invented.
	s, body := get("vault-admin")
	if s.State != "disabled" || !s.CanEnable || s.SecretLimit != 100 || s.KeyLimit != 10 || s.Voters != 1 || !s.BackupAt.Equal(site.taken) || s.BackupStale ||
		s.Price != nil || s.Connection != nil || !s.MeasuredAt.IsZero() || strings.Contains(body, "vault.example.test") {
		t.Fatal("before enabling", body)
	}

	upsert("organization", "org", pgdoc.M{"id": "org", "billingProfileId": "payer"})
	upsert("billingConfiguration", "cfg", pgdoc.M{"id": "cfg", "baseCurrency": "EUR"})
	upsert("billingProfile", "payer", &billing.BillingProfile{ID: "payer", Status: billing.StatusActive, PricePlanConfig: &billing.PricePlanConfiguration{IncludePublicPricePlans: true}})
	upsert("pricePlan", "public", pgdoc.M{"id": "public", "enabled": true, "accessMode": "PUBLIC"})
	rule := func(id, secret, key string) {
		upsert("pricePlanRule", id, pgdoc.M{"id": id, "pricePlanId": "public", "resourceType": "vault", "timeUnit": "hour", "applyMethod": "ADD_TO_TOTAL", "prices": []any{
			pgdoc.M{"attributeName": "secret_count", "tiers": []any{pgdoc.M{"value": secret}}}, pgdoc.M{"attributeName": "key_count", "tiers": []any{pgdoc.M{"value": key}}}}})
	}
	rule("rate", "0", "0")
	if s, body = get("plain"); s.Price == nil || *s.Price != (vaultPriceView{"0", "0", "EUR"}) {
		t.Fatal("an explicit zero is a price", body)
	}
	rule("rate", "0.000547945", "0.001369863")
	if s, body = get("plain"); s.Price == nil || *s.Price != (vaultPriceView{"0.000547945", "0.001369863", "EUR"}) {
		t.Fatal("price", body)
	}
	rule("second", "1", "1")
	if s, body = get("plain"); s.Price != nil {
		t.Fatal("two rates that charge nothing are shown as a price", body)
	}
	if _, err := e.db.C("pricePlanRule").DeleteByID(e.ctx, "second"); err != nil {
		t.Fatal(err)
	}

	// The namespace is ready, with logins and a sample of the meter.
	upsert("vault_bindings", id, row)
	slot := vaultSlot{ID: vaultRandomID(), CreatedAt: now}
	upsert("vault_inventory", id, struct {
		ID string `json:"id"`
		vaultLedger
	}{id, vaultLedger{Binding: row.Namespace, Secrets: map[string]vaultSlot{"orders/db": slot}, Keys: map[string]vaultSlot{}}})
	const uid = "11111111-2222-3333-4444-55555555555"
	login := func(left time.Duration, change func(*vaultLogin)) {
		l := vaultLogin{ID: vaultRandomID(), Name: "orders", Path: "orders/db", Item: slot.ID, Scope: row, State: loginActive, Credential: vaultRandomID(), Role: uid + "6", Accessor: uid + "7", Expires: now.Add(left), Days: 1, Epoch: ":initial"}
		change(&l)
		upsert(vaultLoginTable, l.ID, l)
	}
	login(72*time.Hour, func(*vaultLogin) {})
	login(48*time.Hour, func(*vaultLogin) {})
	login(time.Hour, func(l *vaultLogin) { l.ReplacedBy = vaultRandomID() })
	login(time.Hour, func(l *vaultLogin) { l.State = loginBlocked })
	login(time.Hour, func(l *vaultLogin) { l.Epoch = "before-a-transfer" })
	login(-time.Hour, func(*vaultLogin) {})
	sample := cloud.VaultUsageObservation{ID: id, Observed: now.Add(-20 * time.Minute), Scope: cloud.VaultUsageScope{Generation: "child", Installation: "pi-1234abcd"}}
	upsert("vault_usage_observations", id, sample)

	s, body = get("vault-admin")
	if s.State != vaultReady || s.SecretCount != 1 || s.Price == nil || !s.MeasuredAt.Equal(sample.Observed) || s.MeasuredStale || !s.NextLoginExpiry.Equal(now.Add(48*time.Hour)) ||
		s.Connection == nil || *s.Connection != (vaultConnectionView{"https://vault.example.test", intent.Path, "az1", "secret", "transit", ""}) {
		t.Fatal("ready", body)
	}
	// The link opens this namespace and carries nothing else.
	site.console = true
	if s, body = get("vault-admin"); s.Connection == nil || s.Connection.ConsoleURL != "https://vault.example.test/ui/vault/auth?namespace="+intent.Path+"&with=oidc%2F" {
		t.Fatal("browser console", body)
	}
	// Who may only see the overview learns numbers and times.
	s, body = get("plain")
	if s.Read || s.SecretCount != 1 || s.Price == nil || s.MeasuredAt.IsZero() || s.BackupAt.IsZero() || s.Connection != nil || !s.NextLoginExpiry.IsZero() ||
		strings.Contains(body, "vault.example.test") || strings.Contains(body, intent.Path) || strings.Contains(body, "orders") {
		t.Fatal("overview only", body)
	}

	// Late numbers say so, and those of an earlier namespace are not shown.
	sample.Observed = now.Add(-2 * time.Hour)
	upsert("vault_usage_observations", id, sample)
	site.late, site.in.Spec.Vault.Replicas, site.edge = true, 3, vault.ErrUnavailable
	if s, body = get("vault-admin"); !s.MeasuredStale || !s.BackupStale || s.Voters != 3 || s.Connection != nil {
		t.Fatal("late", body)
	}
	sample.Scope.Generation = "earlier"
	upsert("vault_usage_observations", id, sample)
	if s, body = get("vault-admin"); !s.MeasuredAt.IsZero() || s.MeasuredStale {
		t.Fatal("sample of an earlier namespace", body)
	}

	// A record that the answer cannot read again is refused, and the log says so.
	var logged strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	e.h.vaultProvider.bindings = &lostBindings{vaultBindings: e.h.vaultProvider.bindings}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/project/"+vaultProjectID+"/vault?serviceId=store&location=pve", nil)
	e.router.ServeHTTP(w, r.WithContext(httpx.WithRC(e.ctx, &httpx.RequestContext{Sub: "vault-admin"})))
	if w.Code != 503 || !strings.Contains(logged.String(), "gate=binding") {
		t.Fatal(w.Code, logged.String())
	}
}
