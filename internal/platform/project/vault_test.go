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
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const vaultProjectID = "0123456789abcdef01234567"

func TestVaultRequiresVisibilityAndDistinctRights(t *testing.T) {
	f := rbac.Facts{OrgMember: true, Role: "CUSTOM", Project: &rbac.ProjectFacts{ID: vaultProjectID, Member: true}}
	for _, tc := range []struct {
		keys    []string
		actions []string
	}{
		{[]string{"*"}, []string{vaultOverview}},
		{rbac.RolePermissions(rbac.RoleMember), []string{vaultOverview}},
		{[]string{rbac.VaultRead}, []string{vaultPaths, vaultVersions, vaultReveal, vaultDecrypt, vaultKeys}},
		{[]string{rbac.VaultWrite}, []string{vaultWrite, vaultDelete, vaultUndo, vaultEncrypt}},
		{[]string{rbac.VaultAdmin}, []string{vaultCreate, vaultRotate, vaultKeyConfig, vaultKeyDelete, vaultDestroy, vaultForget, vaultReviewShow, vaultReviewEnd, vaultRelease}},
	} {
		f.Patterns = tc.keys
		for _, op := range []string{vaultOverview, vaultPaths, vaultVersions, vaultReveal, vaultWrite, vaultRestore, vaultUndo, vaultDelete, vaultKeys, vaultCreate, vaultRotate, vaultKeyConfig, vaultKeyDelete, vaultEncrypt, vaultDecrypt, vaultDestroy, vaultForget, vaultReviewShow, vaultReviewEnd, vaultRelease, "unknown"} {
			if (vaultRights(f, op) == nil) != slices.Contains(tc.actions, op) {
				t.Errorf("%s with %v", op, tc.keys)
			}
		}
	}
	f.Patterns = []string{rbac.VaultRead, rbac.VaultWrite}
	if vaultRights(f, vaultRestore) != nil {
		t.Fatal("restore denied")
	}
	f.Project.Member = false
	if vaultRights(f, vaultReveal) != vault.ErrNotFound {
		t.Fatal("invisible project disclosed")
	}
	f.Project.Member = true
	f.Project.Owner = true
	f.Token = &httpx.ProjectToken{ProjectID: vaultProjectID, Level: "full"}
	if vaultRights(f, vaultReveal) == nil || vaultRights(f, vaultOverview) == nil {
		t.Fatal("token elevation")
	}
}

func TestVaultNoFallbackOrUnboundService(t *testing.T) {
	p := &Project{ID: vaultProjectID}
	var providers []projectProvider
	for _, region := range []string{"r1", "r2"} {
		for _, kind := range []string{"vault", "proxmox"} {
			id := kind + region
			p.Services = append(p.Services, map[string]any{"serviceId": id, "provider": kind, "region": region})
			providers = append(providers, projectProvider{&externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: map[string]any{
				"provider": kind, "platformInstallationId": "installation-" + region, "services": map[string]any{"vault": map[string]any{region: true}},
				"region": region, "regions": map[string]any{region: map[string]any{}}, externalservice.AttachPolicyKey: false,
			}}, "proxmox" + region})
		}
	}
	q := vaultRequest{project: p.ID, service: "vaultr1", location: "proxmoxr2"}
	if got := vaultServices(p); len(got) != 2 || got[0] != "vaultr1" || got[1] != "vaultr2" || vaultServices(&Project{}) != nil {
		t.Fatal("wrong attached Vaults", got)
	}
	providers[0].Secret = "private-token"
	providers[0].Config["regions"] = map[string]any{"r1": "private-address"}
	projection, _ := json.Marshal(externalServiceDto(providers[0].ExternalService))
	if strings.Contains(string(projection), "private-") || strings.Contains(string(projection), "installation-") {
		t.Fatal("service discovery exposed provider data")
	}
	if _, _, err := vaultAttachment(p, providers, q); err != vault.ErrNotFound {
		t.Fatal("cross-region operation allowed")
	}
	q.location = "proxmoxr1"
	if _, on, _ := vaultAttachment(p, providers, q); on {
		t.Fatal("service document credential admitted")
	}
	providers[0].Secret = nil
	target, enabled, err := vaultAttachment(p, providers, q)
	if err != nil || !enabled || target.region != "r1" {
		t.Fatal("matching location rejected")
	}
	providers[0].Status = externalservice.StatusDisabled
	if _, on, _ := vaultAttachment(p, providers, q); on {
		t.Fatal("staged provider accepted")
	}
	providers[0].Status = externalservice.StatusPrivate
	delete(providers[0].Config, "services")
	if _, on, _ := vaultAttachment(p, providers, q); on {
		t.Fatal("legacy default-on applied")
	}
	delete(providers[0].Config, "platformInstallationId")
	if _, _, err := vaultAttachment(p, providers, q); err != vault.ErrNotFound {
		t.Fatal("unmanaged provider accepted")
	}
}

func TestVaultRequests(t *testing.T) {
	const selectors = "?serviceId=store&location=pve"
	const good = `{"path":"shop/db","cas":0,"fields":{"user":"private-field"}}`
	for _, tc := range []struct {
		method, action, extra, body, header string
		want                                bool
	}{
		{"PUT", vaultWrite, "", good, "", true},
		{"PUT", vaultWrite, "&location=other", good, "", false},
		{"PUT", vaultWrite, "&token=other", good, "", false},
		{"PUT", vaultWrite, "", good, "X-Service-Id", false},
		{"PUT", vaultWrite, "", good, "X-Vault-Namespace", false},
		{"PUT", vaultWrite, "", good + "{}", "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, "shop/db", "../a", 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `"private-field"`, `null`, 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `"cas":0,`, ``, 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `"cas":0`, `"cas":null`, 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `"cas":0`, `"cas":2,"cas":0`, 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `"user"`, `"user":"x","user"`, 1), "", false},
		{"PUT", vaultWrite, "", strings.Replace(good, `private-field`, strings.Repeat("x", 33000), 1), "", false},
		{"GET", vaultVersions, "&path=shop%2Fdb", "", "", true},
		{"GET", vaultVersions, "&path=shop%2F%2Fdb", "", "", false},
		{"POST", vaultDestroy, "", `{"path":"shop/db","version":4,"itemId":"0123456789abcdef01234567","confirmation":"shop/db 4"}`, "", true},
		{"POST", vaultDestroy, "", `{"path":"shop/db","version":4,"itemId":"0123456789abcdef01234567","confirmation":"shop/db 5"}`, "", false},
		{"POST", vaultDestroy, "", `{"path":"shop/db","version":4}`, "", false},
		{"POST", vaultForget, "", `{"path":"shop/db","itemId":"0123456789abcdef01234567","confirmation":"shop/db"}`, "", true},
		{"POST", vaultForget, "", `{"path":"shop/db","itemId":"0123456789abcdef01234567","confirmation":"db"}`, "", false},
		{"POST", vaultForget, "", `{"path":"shop/db","confirmation":"shop/db"}`, "", false},
		{"GET", vaultReviewShow, "", "", "", true},
		{"POST", vaultReviewEnd, "", `{"confirm":"shop","digest":"abc"}`, "", true},
		{"POST", vaultReviewEnd, "", `{"confirm":"shop"}`, "", false},
		{"POST", vaultReviewEnd, "", `{"digest":"abc"}`, "", false},
		{"POST", vaultRelease, "", `{"path":"shop/db","confirmation":"shop/db"}`, "", true},
		{"POST", vaultRelease, "", `{"key":"orders","confirmation":"orders"}`, "", true},
		{"POST", vaultRelease, "", `{"key":"orders","path":"shop/db","confirmation":"orders"}`, "", false},
		{"POST", vaultRelease, "", `{"key":"orders","confirmation":"order"}`, "", false},
		{"POST", vaultRestore, "", `{"path":"db","version":1,"cas":2}`, "", true},
		{"POST", vaultRestore, "", `{"path":"db","version":2,"cas":2}`, "", false},
		{"POST", vaultReveal, "", `{"path":"db","version":1,"namespace":"other"}`, "", false},
		{"POST", vaultCreate, "", `{"name":"k","exportable":true}`, "", false},
		{"POST", vaultCreate, "", `{"name":"k"}`, "", true},
		{"POST", vaultCreate, "", `{"name":"_shop.orders-2"}`, "", true},
		{"POST", vaultCreate, "", `{"name":"orders-"}`, "", false},
		{"POST", vaultCreate, "", `{"name":"orders."}`, "", false},
		{"POST", vaultCreate, "", `{"name":"-orders"}`, "", false},
		{"POST", vaultEncrypt, "", `{"plaintext":"YWJj"}`, "", true},
		{"POST", vaultEncrypt, "", `{"plaintext":"not valid"}`, "", false},
		{"POST", vaultDecrypt, "", `{"ciphertext":"private-field"}`, "", true},
		{"POST", vaultRotate, "", `{"expectedVersion":2}`, "", true},
		{"POST", vaultKeyConfig, "", `{"expectedVersion":2,"minDecryptionVersion":2}`, "", true},
		{"POST", vaultKeyConfig, "", `{"expectedVersion":2,"minDecryptionVersion":3}`, "", false},
		{"POST", vaultKeyConfig, "", `{"expectedVersion":2,"minDecryptionVersion":0}`, "", false},
		{"POST", vaultKeyConfig, "", `{"expectedVersion":2,"minDecryptionVersion":1,"deletion_allowed":true}`, "", false},
		{"POST", vaultKeyDelete, "", `{"expectedVersion":2,"confirm":"orders"}`, "", true},
		{"POST", vaultKeyDelete, "", `{"confirm":"orders"}`, "", false},
		{"POST", vaultKeyDelete, "", `{"expectedVersion":2}`, "", false},
		{"POST", vaultKeyDelete, "", `{"expectedVersion":2,"confirm":"Orders"}`, "", false},
	} {
		r := httptest.NewRequest(tc.method, "/"+selectors+tc.extra, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		if tc.header != "" {
			r.Header.Set(tc.header, "store")
		}
		route := chi.NewRouteContext()
		route.URLParams.Add("key", "orders")
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
		q := vaultRequest{action: tc.action, project: vaultProjectID}
		if (q.parse(r) == nil) != tc.want || strings.Contains(fmt.Sprintf("%+v %#v", q, q), "private-") {
			t.Errorf("%s incorrect validation/redaction", tc.action)
		}
	}
}

func TestVaultClosedRouter(t *testing.T) {
	r := chi.NewRouter()
	new(Handler).vaultRoutes(r)
	for _, tc := range []struct {
		suffix string
		code   int
	}{{"/reveal", 503}, {"/keys/demo/encrypt", 503}, {"/keys/demo/config", 503}, {"/keys/demo/delete", 503}, {"/keys/demo/trim", 404}, {"/keys/demo/export", 404}, {"/enable", 503}, {"/destroy", 503}, {"/forget", 503}, {"/sys/init", 404}, {"/token", 503}} {
		req := httptest.NewRequest("POST", "/project/"+vaultProjectID+"/vault"+tc.suffix, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "user"})))
		if w.Code != tc.code || tc.code == 503 && w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("route %s: %d", tc.suffix, w.Code)
		}
	}
}

func TestVaultDurableAuditBeforeRelease(t *testing.T) {
	for _, failure := range []string{"INTENT", "SUCCESS", "upstream", ""} {
		var phases []string
		a := vaultAudit{event: audit.ClientUserEvent("customer", ""), attempt: pgdoc.NewID(), service: "service", item: pgdoc.NewID(), version: 2}
		a.event.Action = vaultReveal
		a.log = func(_ context.Context, ev audit.AuditEvent) error {
			phases = append(phases, ev.Outcome)
			b, _ := json.Marshal(ev)
			if strings.Contains(string(b), "private-") || ev.ResourceID != a.item || ev.ResourceMetadata["serviceId"] != "service" {
				t.Fatal("incorrect audit metadata")
			}
			if ev.Outcome == failure {
				return errors.New("private-audit-error")
			}
			return nil
		}
		answer, err := a.dispatch(t.Context(), func() (vaultAnswer, error) {
			phases = append(phases, "read")
			if failure == "upstream" {
				return nil, errors.New("private-provider-error")
			}
			return func() any { phases = append(phases, "release"); return "private-value" }, nil
		})
		w := httptest.NewRecorder()
		a.finish(w, t.Context(), answer, err)
		if failure != "" {
			if w.Code != 503 || strings.Contains(w.Body.String(), "private-") || slices.Contains(phases, "release") || failure == "INTENT" && slices.Contains(phases, "read") {
				t.Fatal("failed audit did not close operation")
			}
		} else if w.Code != 200 || !strings.Contains(w.Body.String(), "private-value") || !slices.Equal(phases, []string{"INTENT", "read", "SUCCESS", "release"}) {
			t.Fatal("wrong audit order")
		}
	}
}

type fixtureVaultData struct {
	vaultData
	read    func(string, string, uint64) (vault.Secret, error)
	write   func(string, string, uint64, map[string]string) (uint64, error)
	history func(string, string) (vault.History, error)
	stamp   func(string, string, string) error
	key     func(string, string) (vault.Key, error)
	rotate  func(string, string, uint64) (vault.Key, error)
}

func (f fixtureVaultData) Read(_ context.Context, token, path string, version uint64) (vault.Secret, error) {
	return f.read(token, path, version)
}

func TestVaultRevealAuditsReturnedVersion(t *testing.T) {
	const path, item = "private-path", "opaque-item"
	quota := vaultQuota{vaultLedger: vaultLedger{Secrets: map[string]vaultSlot{path: {ID: item}}}}
	for _, rejected := range []bool{false, true} {
		var phases []string
		a := vaultAudit{item: item, log: func(_ context.Context, ev audit.AuditEvent) error {
			phases = append(phases, ev.Outcome)
			want := uint64(0)
			if ev.Outcome == audit.OutcomeSuccess {
				want = 7
			}
			data, _ := json.Marshal(ev)
			if ev.ResourceID != item || ev.ResourceMetadata["version"] != want || strings.Contains(string(data), "private-") {
				t.Fatal("wrong or unsafe audit metadata")
			}
			if rejected && ev.Outcome == audit.OutcomeSuccess {
				return vault.ErrUnavailable
			}
			return nil
		}}
		fake := fixtureVaultData{read: func(token, got string, version uint64) (vault.Secret, error) {
			if token != "private-token" || got != path || version != 0 {
				t.Fatal("expected a current-version read")
			}
			return vault.Secret{Version: 7}, nil
		}}
		answer, err := a.dispatch(t.Context(), func() (vaultAnswer, error) {
			return quota.execute(t.Context(), fake, "private-token", "service", vaultRequest{action: vaultReveal, path: path}, &a)
		})
		w := httptest.NewRecorder()
		a.finish(w, t.Context(), answer, err)
		if !slices.Equal(phases, []string{"INTENT", audit.OutcomeSuccess}) {
			t.Fatalf("audit phases: %v, read error: %v", phases, err)
		}
		if rejected && (w.Code != 503 || strings.Contains(w.Body.String(), `"version":7`)) ||
			!rejected && (w.Code != 200 || !strings.Contains(w.Body.String(), `"version":7`)) {
			t.Fatalf("unexpected response status %d for rejected=%v", w.Code, rejected)
		}
	}
}

func (f fixtureVaultData) Write(_ context.Context, token, name string, cas uint64, fields map[string]string) (uint64, error) {
	return f.write(token, name, cas, fields)
}

func (f fixtureVaultData) History(_ context.Context, token, path string) (vault.History, error) {
	return f.history(token, path)
}

func (f fixtureVaultData) StampItem(_ context.Context, token, path, id string) error {
	return f.stamp(token, path, id)
}

func (f fixtureVaultData) Key(_ context.Context, token, name string) (vault.Key, error) {
	return f.key(token, name)
}

func (f fixtureVaultData) RotateKey(_ context.Context, token, name string, version uint64) (vault.Key, error) {
	return f.rotate(token, name, version)
}

type destroyFixture struct {
	vaultData
	destroy func(string, string, uint64, string, time.Time) error
}

func (f destroyFixture) Destroy(_ context.Context, token, path string, version uint64, id string, created time.Time) error {
	return f.destroy(token, path, version, id, created)
}

func TestVaultDestroyKeepsQuotaAndRejectsReplacement(t *testing.T) {
	const path = "shop/db"
	slot := vaultSlot{ID: vaultProjectID, CreatedAt: time.Now().UTC()}
	l := vaultQuota{vaultLedger: vaultLedger{Secrets: map[string]vaultSlot{path: slot}}, secretLimit: 1}
	q := vaultRequest{action: vaultDestroy, path: path, version: 2, itemID: "111111111111111111111111"}
	changes := 0
	ns := destroyFixture{destroy: func(token, gotPath string, version uint64, id string, created time.Time) error {
		if token != "child" || gotPath != path || version != 2 || id != slot.ID || !created.Equal(slot.CreatedAt) {
			t.Fatal("wrong destroy scope or target")
		}
		changes++
		return nil
	}}
	a := &vaultAudit{}
	if _, err := l.execute(t.Context(), ns, "child", "service", q, a); err != vault.ErrConflict || changes != 0 {
		t.Fatal("an old confirmation reached the replacement")
	}
	q.itemID = slot.ID
	if answer, err := l.execute(t.Context(), ns, "child", "service", q, a); err != nil || answer == nil || changes != 1 || len(l.Secrets) != 1 || l.Secrets[path] != slot {
		t.Fatal("destroy did not keep the existing paid slot")
	}
}

func TestVaultReservationAndCAS(t *testing.T) {
	intent, _ := vault.NewIntent(vaultProjectID, "vault")
	binding := vault.Binding{Intent: intent, ID: "ns"}
	var saves []bool
	l := vaultQuota{vaultLedger: vaultLedger{Binding: binding, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{}}, secretLimit: 1, keyLimit: 1, growth: true, save: func(_ context.Context, row vaultLedger) error {
		b, _, err := pgdoc.Marshal(row)
		if err != nil || strings.Contains(string(b), "private-") || !row.valid(binding) {
			t.Fatal("unsafe inventory")
		}
		saves = append(saves, row.Secrets["shop/db"].Pending)
		return nil
	}}
	other := binding
	other.ID = "other"
	if l.valid(other) {
		t.Fatal("ledger survived generation switch")
	}
	q := vaultRequest{action: vaultWrite, path: "shop/db", fields: map[string]string{"user": "private-value"}}
	var current uint64
	fake := fixtureVaultData{write: func(token, name string, cas uint64, fields map[string]string) (uint64, error) {
		if token != "child" || name != q.path || fields["user"] != "private-value" {
			t.Fatal("wrong scoped request")
		}
		if cas == 0 && !slices.Equal(saves, []bool{true}) {
			t.Fatal("missing durable reservation")
		}
		if current != cas {
			return 0, vault.ErrConflict
		}
		current++
		return current, nil
	}}
	created := time.Now().UTC()
	var stamped string
	fake.history = func(token, path string) (vault.History, error) {
		if token != "service" || path != q.path {
			t.Fatal("wrong metadata scope")
		}
		return vault.History{Current: current, Versions: []vault.Version{{Number: current}}, ItemID: stamped, CreatedAt: created}, nil
	}
	fake.stamp = func(token, path, id string) error {
		if token != "service" || path != q.path || stamped != "" || id != l.Secrets[path].ID {
			t.Fatal("wrong metadata stamp")
		}
		stamped = id
		return nil
	}
	var a vaultAudit
	if _, err := l.execute(t.Context(), fake, "child", "service", q, &a); err != nil || !slices.Equal(saves, []bool{true, false}) || a.item != stamped || !l.Secrets[q.path].CreatedAt.Equal(created) {
		t.Fatal("reservation did not commit")
	}
	if _, err := l.admit(t.Context(), vaultRequest{action: vaultWrite, path: "next"}, time.Now()); err != vault.ErrConflict {
		t.Fatal("admitted above quota")
	}
	q.cas = 1
	for _, want := range []error{nil, vault.ErrConflict} {
		if _, err := l.execute(t.Context(), fake, "child", "service", q, &a); err != want {
			t.Fatal("CAS not forwarded")
		}
	}
	if len(saves) != 3 || l.Secrets[q.path].ID != stamped || !l.Secrets[q.path].CreatedAt.Equal(created) || l.Secrets[q.path].Version != 2 {
		t.Fatal("update changed the reserved identity or its version was not kept")
	}
	l.growth = false
	if _, err := l.admit(t.Context(), q, time.Now()); err != vault.ErrNoNewData {
		t.Fatal("unsafe storage growth")
	}
	q.action = vaultReveal
	if _, err := l.admit(t.Context(), q, time.Now()); err != nil {
		t.Fatal("capacity floor blocked reads")
	}
	l.growth = true
	l.secretLimit = 2
	q.action = vaultWrite
	q.path = "pending"
	q.cas = 0
	fake.write = func(string, string, uint64, map[string]string) (uint64, error) { return 0, context.DeadlineExceeded }
	if _, err := l.execute(t.Context(), fake, "child", "service", q, &a); err == nil || !l.Secrets[q.path].Pending || len(vaultNames(l.Secrets)) != 1 {
		t.Fatal("lost pending reservation")
	}
	for _, q.path = range []string{"pending", "third"} {
		if _, err := l.admit(t.Context(), q, time.Now()); err != vault.ErrConflict {
			t.Fatal("reused ambiguous slot")
		}
	}
}

func TestVaultKeyBudgetAndRate(t *testing.T) {
	var rates vaultRates
	now := time.Now()
	var wg sync.WaitGroup
	accepted := make(chan bool, 40)
	for range 40 {
		wg.Go(func() {
			if rates.allow("p:v", now) {
				accepted <- true
			}
		})
	}
	wg.Wait()
	if len(accepted) != 20 || !rates.allow("p:other", now) || !rates.allow("p:v", now.Add(51*time.Millisecond)) {
		t.Fatal("incorrect per-project rate")
	}
	l := vaultQuota{vaultLedger: vaultLedger{Keys: map[string]vaultSlot{}}, keyLimit: 1, growth: true, save: func(context.Context, vaultLedger) error { return nil }}
	q := vaultRequest{action: vaultCreate, key: "demo"}
	slot, err := l.admit(t.Context(), q, now)
	if err != nil || !slot.Pending || l.complete(t.Context(), q, slot) != nil {
		t.Fatal("failed key reservation")
	}
	if _, err := l.admit(t.Context(), vaultRequest{action: vaultCreate, key: "another"}, now); err != vault.ErrConflict {
		t.Fatal("key limit ignored")
	}
	q.action = vaultRotate
	q.version = 1
	slot, err = l.admit(t.Context(), q, now)
	if err != nil || l.complete(t.Context(), q, slot) != nil {
		t.Fatal("failed rotation reservation")
	}
	if _, err := l.admit(t.Context(), q, now); err != errVaultRotatedLately {
		t.Fatal("rotation too frequent")
	}
	w := httptest.NewRecorder()
	(&vaultAudit{committed: true}).finish(w, t.Context(), nil, errVaultRotatedLately)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), errVaultRotatedLately.Error()) {
		t.Fatalf("the answer does not name the wait: %d %s", w.Code, w.Body)
	}
	q.version = 100
	if _, err := l.admit(t.Context(), q, now.Add(time.Hour)); err != vault.ErrConflict {
		t.Fatal("unbounded rotation history")
	}
}
