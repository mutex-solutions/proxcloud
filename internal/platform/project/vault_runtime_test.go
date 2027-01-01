package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type runtimeGateFixture struct {
	vaultBindingFixture
	target vaultTarget
	in     platformlife.Installation
	growth bool
}

func (g *runtimeGateFixture) WithVaultAccess(ctx context.Context, id, service, location, region string, use func(context.Context, *platformlife.Installation, bool) error) error {
	if err := g.step("evidence"); err != nil {
		return err
	}
	if id != g.target.installation || service != g.target.service || location != g.target.location || region != g.target.region {
		return vault.ErrIdentity
	}
	if err := use(ctx, &g.in, g.growth); err != nil {
		return err
	}
	return g.step("exit")
}
func (g *runtimeGateFixture) WithVaultRead(ctx context.Context, id, service, location, region string, use func(context.Context, *platformlife.Installation, bool) error) error {
	return g.WithVaultAccess(ctx, id, service, location, region, use)
}
func (g *runtimeGateFixture) WithVaultProvisioner(_ context.Context, _ *platformlife.Installation, _ func(*vault.Client, string) error) error {
	g.step("login")
	return errors.New("private login error")
}
func (g *runtimeGateFixture) withChild(ctx context.Context, use func(vaultData, string, string) error) error {
	if err := g.step("issue"); err != nil {
		return err
	}
	ns := fixtureVaultData{write: func(token, path string, cas uint64, fields map[string]string) (uint64, error) {
		if token != "child" || path != "orders/db" || cas != 2 || fields["name"] != "example" {
			return 0, vault.ErrInvalid
		}
		return 3, g.step("mutation")
	}}
	if err := use(ns, "child", "service"); err != nil {
		return err
	}
	return g.step("revoke")
}
func runtimeFixture() (vaultProvider, *runtimeGateFixture, vaultOwner, rbac.Facts) {
	target := vaultTarget{vaultProjectID, "store", "site", "az1", "pi-1234abcd"}
	owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
	g := &runtimeGateFixture{target: target, growth: true}
	g.in.ID, g.in.ServiceID = target.installation, target.location
	g.in.Status.Providers = &platformlife.ProviderIDs{Vault: target.service}
	g.in.Status.Vault = &platformlife.VaultStatus{SealID: owner.Seal, Workload: platformlife.VaultWorkload{ClusterID: owner.Cluster}}
	f := rbac.Facts{OrgMember: true, MembershipID: "membership", Role: rbac.RoleAdmin, Patterns: rbac.RolePermissions(rbac.RoleAdmin), Project: &rbac.ProjectFacts{ID: target.project, Member: true}}
	v := vaultProvider{access: g, login: g, bindings: g, hasInventory: func(context.Context, string) (bool, error) { return false, nil }, quota: func(_ context.Context, id string, s vaultSite) (*vaultQuota, error) {
		if err := g.step("inventory"); err != nil {
			return nil, err
		}
		if g.row.ID != id || g.row.Phase != vaultReady || s.binding != g.row.Namespace {
			return nil, vault.ErrIdentity
		}
		return &vaultQuota{vaultLedger: vaultLedger{Binding: s.binding, Secrets: map[string]vaultSlot{"orders/db": {ID: pgdoc.NewID()}}, Keys: map[string]vaultSlot{}}, growth: true, secretLimit: 100, keyLimit: 10,
			save: func(context.Context, vaultLedger) error { return nil }}, nil
	}}
	return v, g, owner, f
}
func TestVaultRuntimeOuterGates(t *testing.T) {
	var logged strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	console, err := os.ReadFile("../../../web/client/src/pages/vault/client.ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode   string
		events []string
	}{
		{"INTENT", []string{"INTENT"}}, {"evidence", []string{"INTENT", "evidence"}}, {"drift", []string{"INTENT", "evidence"}},
		{"no space", []string{"INTENT", "evidence"}}, {"load", []string{"INTENT", "evidence", "load"}}, {"login", []string{"INTENT", "evidence", "load", "login"}},
		{"exit", []string{"INTENT", "evidence", "load", "exit"}}, {"disabled", []string{"INTENT", "evidence", "load", "exit"}},
	} {
		v, g, owner, f := runtimeFixture()
		g.fail = tc.mode
		q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: vaultEnable}
		switch tc.mode {
		case "drift":
			g.in.ServiceID = "other"
		case "no space":
			g.growth = false
		case "disabled", "exit":
			q.action = vaultOverview
		}
		a := vaultAudit{event: audit.ClientUserEvent("test", ""), service: q.service, attempt: pgdoc.NewID(), log: func(_ context.Context, e audit.AuditEvent) error { return g.step(e.Outcome) }}
		a.event.OrganizationID, a.event.ProjectID, a.event.Action = owner.Organization, q.project, q.action
		logged.Reset()
		answer, err := v.run(t.Context(), g.target, q, f, &a)
		if !slices.Equal(g.events, tc.events) {
			t.Errorf("%s: got %v", tc.mode, g.events)
		}
		if tc.mode == "no space" && (strings.Count(logged.String(), "\n") != 1 || !strings.Contains(logged.String(), `level=WARN msg="vault: request refused" project=`+q.project) || !strings.Contains(logged.String(), " gate=")) {
			t.Errorf("the operator cannot see why: %q", logged.String())
		}
		if tc.mode == "disabled" {
			if err != nil || answer == nil || answer().(vaultSummary).State != "disabled" {
				t.Error("missing disabled overview")
			}
		} else if err == nil || answer != nil {
			t.Errorf("%s: failed gate released answer", tc.mode)
		}
		// The customer reads that only new data is refused, and never the reason of the operator.
		w := httptest.NewRecorder()
		a.committed = true
		a.finish(w, t.Context(), answer, err)
		if says := strings.Contains(w.Body.String(), "takes no new data at the moment"); says != (tc.mode == "no space") || says && w.Code != 503 {
			t.Errorf("%s: %d %s", tc.mode, w.Code, w.Body)
		}
		// The console shows this answer only if its own copy is the same.
		var env struct{ Errors httpx.APIError }
		if json.Unmarshal(w.Body.Bytes(), &env); tc.mode == "no space" && !strings.Contains(string(console), "noNewData = '"+env.Errors.Message+"'\n") {
			t.Errorf("the console does not know %q", env.Errors.Message)
		}
	}
}
func TestVaultOverviewEnableEligibility(t *testing.T) {
	for _, mode := range []string{"absent", "retry", "stale generation", "unowned", "creating", "orphan inventory", "inventory outage", "growth", "missing admin", "missing manage", "membership lost", "wrong project", "token", "site drift", "fence lost"} {
		t.Run(mode, func(t *testing.T) {
			v, g, owner, f := runtimeFixture()
			q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: vaultOverview}
			a := vaultAudit{event: audit.ClientUserEvent("test", ""), service: q.service, attempt: pgdoc.NewID(), log: func(_ context.Context, e audit.AuditEvent) error { return g.step(e.Outcome) }}
			a.event.OrganizationID, a.event.ProjectID, a.event.Action = owner.Organization, q.project, q.action
			switch mode {
			case "retry", "stale generation", "unowned", "creating":
				i, _ := vault.NewIntent(q.project, q.service)
				g.row = vaultBindingRecord{ID: q.project + ":" + q.service, Owner: owner, Namespace: vault.Binding{Intent: i, ID: "child"}, Phase: vaultConfiguring}
				if mode == "creating" {
					g.row.Phase = vaultCreating
					g.row.Namespace.ID = ""
				}
				if mode == "unowned" {
					g.row.Owner.Organization = "other"
				}
			case "growth":
				g.growth = false
			case "missing admin":
				f.Patterns = []string{"*"}
			case "missing manage":
				f.Patterns = []string{rbac.ProjectCloudResourceRead, rbac.VaultAdmin}
			case "membership lost":
				f.MembershipID = ""
			case "wrong project":
				f.Project.ID = "different"
			case "token":
				f.Token = &httpx.ProjectToken{Level: "full", ProjectID: q.project}
			case "site drift":
				g.in.Status.Providers.Vault = "other"
			case "fence lost":
				g.fail = "exit"
			}
			before := g.row
			v.hasInventory = func(_ context.Context, id string) (bool, error) {
				if id != q.project+":"+q.service {
					t.Fatal("wrong inventory")
				}
				if mode == "inventory outage" {
					return false, vault.ErrUnavailable
				}
				return mode == "orphan inventory", nil
			}
			v.verifyPending = func(_ context.Context, in *platformlife.Installation, b vault.Binding) error {
				if in != &g.in || b != before.Namespace || mode != "retry" && mode != "stale generation" {
					t.Fatal("unexpected verify")
				}
				g.step("check")
				if mode == "stale generation" {
					return vault.ErrIdentity
				}
				return nil
			}
			answer, err := v.run(t.Context(), g.target, q, f, &a)
			if g.row != before || slices.Contains(g.events, "login") || slices.Contains(g.events, "intent") || slices.Contains(g.events, "lookup") || slices.Contains(g.events, "create") || slices.Contains(g.events, "prepare") {
				t.Fatal("GET provisioned or changed state")
			}
			want := mode == "absent" || mode == "retry" || mode == "creating"
			wantState := "disabled"
			if before.ID != "" {
				wantState = vaultPending
			}
			if err != nil {
				if want || answer != nil || mode == "stale generation" {
					t.Error("unexpected refusal or staged result")
				}
				return
			}
			s := answer().(vaultSummary)
			if s.State != wantState || s.Service != q.service || s.Location != q.location || s.CanEnable != want || s.current(f).CanEnable != want || s.Admin {
				t.Fatal("wrong projection")
			}
			if mode == "stale generation" && !s.CanRemove {
				t.Fatal("no way to remove a setup that cannot be resumed")
			}
			if mode == "retry" && !slices.Contains(g.events, "check") {
				t.Fatal("retry offered without ownership read")
			}
			f.Patterns = []string{"*"}
			if s.current(f).CanEnable {
				t.Fatal("retained permission after reduction")
			}
		})
	}
}

// Rights can shrink while the site is checked: the last read of them decides.
func TestVaultOverviewNarrowsToCurrentRights(t *testing.T) {
	_, _, _, f := runtimeFixture()
	s := vaultSummary{State: vaultReady, vaultDetails: vaultDetails{NextLoginExpiry: time.Now(), Connection: &vaultConnectionView{Address: "https://vault.example.test"}}}
	for _, tc := range []struct {
		patterns           []string
		connection, expiry bool
	}{
		{rbac.RolePermissions(rbac.RoleAdmin), true, true},
		{[]string{rbac.VaultRead, rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceAPIAcc}, true, false},
		{[]string{rbac.VaultRead, rbac.ProjectCloudResourceRead}, false, false},
		{[]string{rbac.VaultAdmin, rbac.ProjectCloudResourceRead}, false, true},
		{rbac.RolePermissions(rbac.RoleMember), false, false},
	} {
		f.Patterns = tc.patterns
		if got := s.current(f); (got.Connection != nil) != tc.connection || got.NextLoginExpiry.IsZero() == tc.expiry {
			t.Errorf("%v: %+v", tc.patterns, got)
		}
	}
}

func TestVaultResumeRefusesUnexpectedInventory(t *testing.T) {
	v, g, owner, f := runtimeFixture()
	q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: vaultEnable}
	i, _ := vault.NewIntent(q.project, q.service)
	g.row = vaultBindingRecord{ID: q.project + ":" + q.service, Owner: owner, Namespace: vault.Binding{Intent: i}, Phase: vaultCreating}
	v.hasInventory = func(context.Context, string) (bool, error) { return true, nil }
	a := vaultAudit{event: audit.ClientUserEvent("test", ""), service: q.service, attempt: pgdoc.NewID(), log: func(_ context.Context, e audit.AuditEvent) error { return g.step(e.Outcome) }}
	a.event.OrganizationID, a.event.ProjectID, a.event.Action = owner.Organization, q.project, q.action
	if answer, err := v.run(t.Context(), g.target, q, f, &a); err != vault.ErrUnavailable || answer != nil || slices.Contains(g.events, "login") {
		t.Fatalf("resume should stop before contacting the namespace: %v %v", err, g.events)
	}
}

func TestVaultRuntimeScopedMutation(t *testing.T) {
	for _, fail := range []string{"", "verify", "inventory", "issue", "revoke"} {
		v, g, owner, f := runtimeFixture()
		if _, err := resolveVaultBinding(t.Context(), g, g, g.target, owner, true); err != nil {
			t.Fatal(err)
		}
		g.events = nil
		g.fail = fail
		q := vaultRequest{action: vaultWrite, path: "orders/db", cas: 2, fields: map[string]string{"name": "example"}}
		a := new(vaultAudit)
		answer, err := v.serve(t.Context(), g, g.target, owner, true, q, f, a)
		switch fail {
		case "":
			if err != nil || answer == nil || a.item == "" || a.version != 3 || !slices.Equal(g.events, []string{"load", "verify", "inventory", "issue", "mutation", "revoke"}) {
				t.Error("incorrect mutation sequence", g.events)
			}
		default:
			if answer != nil || err == nil || fail != "revoke" && slices.Contains(g.events, "mutation") {
				t.Error("failed gate released result", fail)
			}
		}
	}
}
func TestVaultEnableContract(t *testing.T) {
	_, _, _, f := runtimeFixture()
	for _, grants := range [][]string{{rbac.VaultAdmin}, {rbac.ProjectCloudResourceManage}, {"*"}, {rbac.VaultAdmin, rbac.ProjectCloudResourceManage}} {
		f.Patterns = grants
		if (vaultRights(f, vaultEnable) == nil) != (len(grants) == 2) {
			t.Error("enable requires both rights")
		}
	}
	for _, body := range []string{"{}", "", `{"namespace":"mine"}`, `{"growth":true}`, `{"serviceId":"other"}`} {
		r := httptest.NewRequest("POST", "/?serviceId=svc&location=site", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultEnable}
		if (q.parse(r) == nil) != (body == "{}") {
			t.Error("enable accepted an alternative selector")
		}
	}
	for action, role := range map[string]string{vaultVersions: vault.ProjectKVRead, vaultReveal: vault.ProjectKVRead, vaultWrite: vault.ProjectKVWrite, vaultDelete: vault.ProjectKVWrite, vaultUndo: vault.ProjectKVWrite, vaultRestore: vault.ProjectKVRestore, vaultDestroy: vault.ProjectKVAdmin, vaultDecrypt: vault.ProjectTransitRead, vaultKeys: vault.ProjectTransitRead, vaultEncrypt: vault.ProjectTransitWrite, vaultRotate: vault.ProjectTransitAdmin, vaultKeyConfig: vault.ProjectTransitManage, vaultKeyDelete: vault.ProjectTransitManage, vaultCreate: vault.ProjectTransitAdmin, vaultPaths: "", vaultOverview: "", vaultEnable: "", vaultForget: "", "unknown": ""} {
		if vaultOperationRole(action) != role {
			t.Error("operation role mismatch", action)
		}
	}
}
