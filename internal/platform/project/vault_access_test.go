package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultAppRequestAndRights(t *testing.T) {
	for _, tc := range []struct {
		body string
		days int
	}{
		{`{"name":"orders","path":"shop/db"}`, 90}, {`{"name":"orders","path":"shop/db","days":365}`, 365},
		{`{"name":"orders","path":"shop/db","days":0}`, 0}, {`{"name":"orders","path":"shop/db","days":366}`, 0},
		{`{"name":"orders","path":"shop/*"}`, 0}, {`{"name":"orders","path":"shop/db","policy":"admin"}`, 0},
		{`{"name":"orders","path":"shop/db","roleId":"supplied"}`, 0}, {`{"name":"orders","path":"shop/db","days":null}`, 0},
	} {
		r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultAppCreate}
		if err := q.parse(r); (err == nil) != (tc.days > 0) || err == nil && q.days != tc.days {
			t.Error("invalid grant shape or TTL")
		}
	}
	_, _, _, f := runtimeFixture()
	for _, keys := range [][]string{{"*"}, {rbac.VaultAdmin}, {rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}, {rbac.VaultRead, rbac.VaultAdmin}, {rbac.VaultAdmin, rbac.ProjectCloudResourceAPIAcc}, {rbac.VaultRead, rbac.VaultAdmin, rbac.ProjectCloudResourceAPIAcc}} {
		f.Patterns = keys
		if (vaultRights(f, vaultAppCreate) == nil) != (len(keys) == 3) || vaultRights(f, vaultAppReplace) != vaultRights(f, vaultAppCreate) {
			t.Fatal("delegation exceeded source rights")
		}
		if (vaultRights(f, vaultAppRevoke) == nil) != slices.Contains(keys, rbac.VaultAdmin) {
			t.Fatal("revoke admin gate")
		}
	}
	f.Token = &httpx.ProjectToken{Level: "full", ProjectID: vaultProjectID, MembershipID: f.MembershipID}
	if vaultRights(f, vaultAppCreate) == nil {
		t.Fatal("project token permitted")
	}
}

func TestVaultGeneratedGrantRequests(t *testing.T) {
	_, _, _, f := runtimeFixture()
	f.Patterns = []string{rbac.VaultAdmin, rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}
	for _, tc := range []struct {
		path, grant  string
		valid, write bool
	}{
		{"shop/db", `{"kind":"kv-path","update":true}`, true, true},
		{"shop", `{"kind":"kv-prefix","list":true}`, true, false},
		{"shop", `{"kind":"kv-prefix","read":true,"update":true}`, true, true},
		{"key", `{"kind":"transit","encrypt":true}`, true, true},
		{"key", `{"kind":"transit","decrypt":true}`, true, false},
		{"shop/db", `{"kind":"kv-path","list":true}`, false, false},
		{"shop/*", `{"kind":"kv-prefix","read":true}`, false, false},
		{"shop/db", `{"kind":"transit","encrypt":true}`, false, false},
		{"key", `{"kind":"transit","read":true,"decrypt":true}`, false, false},
		{"shop", `{"kind":"kv-prefix","read":null}`, false, false},
		{"shop", `{"kind":"kv-prefix","read":true,"read":false}`, false, false},
		{"shop", `{"kind":"kv-prefix","read":true,"policy":"raw"}`, false, false},
		{"shop", `{}`, false, false},
	} {
		for _, action := range []string{vaultAppCreate, vaultAppPreview} {
			r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(`{"name":"orders","path":"`+tc.path+`","grant":`+tc.grant+`}`))
			r.Header.Set("Content-Type", "application/json")
			q := vaultRequest{project: vaultProjectID, action: action}
			if err := q.parse(r); (err == nil) != tc.valid {
				t.Fatalf("%s %s: %v", action, tc.grant, err)
			}
			if !tc.valid {
				continue
			}
			if denied := q.rights(f) != nil; denied != tc.write {
				t.Errorf("%s %s: wrong delegation decision", action, tc.grant)
			}
			writer := f
			writer.Patterns = append(slices.Clone(f.Patterns), rbac.VaultWrite)
			if q.rights(writer) != nil {
				t.Errorf("%s %s: writer denied", action, tc.grant)
			}
		}
	}
}

func TestVaultKubernetesRequestAndRights(t *testing.T) {
	const account = `{"clusterId":"row-1","namespace":"shop","serviceAccount":"eso"}`
	for body, want := range map[string]bool{
		account: true, `null`: false, `{}`: false, `"row-1"`: false,
		`{"clusterId":"row-1","namespace":"shop"}`:                                                     false,
		`{"clusterId":"row-1","namespace":"shop","serviceAccount":"*"}`:                                false,
		`{"clusterId":"row-1","namespace":"../shop","serviceAccount":"eso"}`:                           false,
		`{"clusterId":"row/1","namespace":"shop","serviceAccount":"eso"}`:                              false,
		`{"clusterId":"row-1","namespace":"shop","serviceAccount":"eso","audience":"mine"}`:            false,
		`{"clusterId":"row-1","namespace":"shop","serviceAccount":"eso","serviceAccount":"other"}`:     false,
		`{"clusterId":"row-1","namespace":"shop","kubeconfig":"https://tenant.example"}`:               false,
		`{"clusterId":"row-1","namespace":"shop","serviceAccount":{"name":"eso","uid":"uid-of-mine"}}`: false,
	} {
		r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(`{"name":"orders","path":"shop/db","days":30,"kubernetes":`+body+`}`))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultAppCreate}
		if err := q.parse(r); (err == nil) != want || want && (q.workload != (vaultWorkload{ClusterID: "row-1", Namespace: "shop", ServiceAccount: "eso"}) || !slices.Equal(q.esoFields, []string{"value"})) {
			t.Errorf("%s: %v", body, err)
		}
	}
	for fields, want := range map[string]bool{
		`["username","db.password"]`: true, `[]`: false, `["password","password"]`: false,
		`["../password"]`: false, `[null]`: false, `null`: false, `"password"`: false,
	} {
		body := `{"name":"orders","path":"shop/db","kubernetes":` + strings.TrimSuffix(account, "}") + `,"fields":` + fields + `}}`
		r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultAppCreate}
		if err := q.parse(r); (err == nil) != want || want && !slices.Equal(q.esoFields, []string{"username", "db.password"}) {
			t.Errorf("Kubernetes fields %s: %v", fields, err)
		}
	}
	// Manifests copy fields of one secret, so only an exact-path read has them.
	for grant, exact := range map[string]bool{
		`{"kind":"kv-path","read":true,"update":true}`: true, `{"kind":"kv-path","update":true}`: false,
		`{"kind":"kv-prefix","read":true}`: false, `{"kind":"transit","decrypt":true}`: false,
	} {
		path := "shop/db"
		if strings.Contains(grant, "transit") {
			path = "orders"
		}
		for _, fields := range []string{"", `,"fields":["password"]`} {
			body := `{"name":"orders","path":"` + path + `","grant":` + grant + `,"kubernetes":` + strings.TrimSuffix(account, "}") + fields + `}}`
			r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			q := vaultRequest{project: vaultProjectID, action: vaultAppCreate}
			want := error(nil)
			if !exact && fields != "" {
				want = errVaultESOFields
			}
			if err := q.parse(r); err != want || err == nil && (q.esoFields != nil) != exact {
				t.Errorf("%s%s: %v %v", grant, fields, err, q.esoFields)
			}
		}
	}
	_, _, _, f := runtimeFixture()
	f.Patterns = []string{rbac.VaultRead, rbac.VaultAdmin, rbac.ProjectCloudResourceAPIAcc}
	q := vaultRequest{action: vaultAppCreate}
	if q.rights(f) != nil {
		t.Fatal("an AppRole needs no right on clusters")
	}
	q.workload.ClusterID = "row-1"
	if q.rights(f) != vault.ErrDenied {
		t.Fatal("a cluster was read without the right to")
	}
	f.Patterns = append(f.Patterns, rbac.ProjectCloudResourceManage)
	if q.rights(f) != nil {
		t.Fatal("enrolment refused with every right")
	}
}

func TestVaultAppSessionCurrentGrant(t *testing.T) {
	v, g, owner, _ := runtimeFixture()
	now := time.Now().UTC()
	if _, err := resolveVaultBinding(t.Context(), g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	row, q, err := v.appScope(t.Context(), g.target, owner.Organization, &g.in)
	if err != nil {
		t.Fatal(err)
	}
	p := &Project{ID: vaultProjectID}
	l := vaultLogin{ID: vaultRandomID(), Scope: row, Epoch: appEpoch(p), Item: q.Secrets["orders/db"].ID, Path: "orders/db", Name: "orders", Creator: "actor", Credential: vaultRandomID(), State: loginActive, Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Days: 90, Expires: now.Add(time.Hour)}
	const token = "synthetic-session-token"
	s := vaultSessionRow{ID: appDigest(token), PublicID: vaultRandomID(), Kind: vaultAppSession, Scope: row, LoginID: l.ID, Credential: l.Credential, Item: l.Item, Accessor: "synthetic-accessor", Expires: now.Add(5 * time.Minute)}
	if !l.matches(row, q) || !s.allows(l, now) || s.allows(l, s.Expires) || len(l.Grant.Capabilities(l.Path, "secret/data/orders/cache")) != 0 {
		t.Fatal("wrong path or expiry decision")
	}
	b, id, err := pgdoc.Marshal(s)
	if err != nil || strings.Contains(string(b), token) || id == token || len(id) != 64 {
		t.Fatal("raw token persisted")
	}
	out, _ := json.Marshal(l.view(now))
	for _, secret := range []string{l.Accessor, l.Role, l.Credential, l.Creator, l.Item, row.Namespace.Path} {
		if strings.Contains(string(out), secret) {
			t.Fatal("private field exposed")
		}
	}
	for _, mutate := range []func(*vaultLogin){
		func(l *vaultLogin) { l.Scope.Namespace.Path = "another" }, func(l *vaultLogin) { l.Scope.Owner.Seal = "changed" }, func(l *vaultLogin) { l.Item = vaultRandomID() }, func(l *vaultLogin) { l.Credential = vaultRandomID() }, func(l *vaultLogin) { l.ID = vaultRandomID() }, func(l *vaultLogin) { l.Expires = now }, func(l *vaultLogin) { l.State = loginBlocked }, func(l *vaultLogin) { l.State = loginAuthorized }, func(l *vaultLogin) { l.State = loginPending }, func(l *vaultLogin) { l.State = loginRevoked },
	} {
		other := l
		mutate(&other)
		if s.allows(other, now) {
			t.Fatal("stale or blocked login revived")
		}
	}
	k8s := l
	k8s.Kind, k8s.Accessor, k8s.Audience = loginKubernetes, "", loginAudience(l.ID)
	k8s.Workload = vaultWorkload{ClusterID: "row-1", Namespace: "shop", ServiceAccount: "eso", AccountUID: "uid-eso"}
	if !k8s.matches(row, q) || !k8s.active(now) || !s.allows(k8s, now) {
		t.Fatal("Kubernetes login refused")
	}
	for name, mutate := range map[string]func(*vaultLogin){
		"no account":           func(l *vaultLogin) { l.Workload = vaultWorkload{} },
		"audience of another":  func(l *vaultLogin) { l.Audience = loginAudience(vaultRandomID()) },
		"unknown kind":         func(l *vaultLogin) { l.Kind = "jwt" },
		"AppRole with account": func(l *vaultLogin) { l.Kind = "" },
		"with a SecretID":      func(l *vaultLogin) { l.Accessor = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb" },
	} {
		other := k8s
		mutate(&other)
		if other.matches(row, q) && other.active(now) {
			t.Errorf("%s: accepted", name)
		}
	}
	q.Secrets[l.Path] = vaultSlot{ID: vaultRandomID()}
	if l.matches(row, q) || k8s.matches(row, q) {
		t.Fatal("recreated path inherited grant")
	}
	p.BillingStoppedAt = &now
	if appEpoch(p) == l.Epoch {
		t.Fatal("suspension did not invalidate grant")
	}
	before := appEpoch(p)
	p.VaultTransferID = pgdoc.NewID()
	if before == appEpoch(p) {
		t.Fatal("transfer did not invalidate grant")
	}
}

func TestVaultReplacementOnlyShortensTheOldGrant(t *testing.T) {
	now := time.Now().UTC()
	old := vaultLogin{ID: vaultRandomID(), Epoch: "epoch", Item: vaultRandomID(), Path: "orders/db", Name: "orders", Credential: vaultRandomID(), State: loginActive, Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Days: 90, Expires: now.Add(10 * time.Hour)}
	next := old
	next.ID, next.Credential, next.Replaces = vaultRandomID(), vaultRandomID(), old.ID
	next.Role, next.Accessor = "cccccccc-cccc-4ccc-cccc-cccccccccccc", "dddddddd-dddd-4ddd-dddd-dddddddddddd"
	for hours, want := range map[int]time.Duration{0: 0, 2: 2 * time.Hour, 24: 10 * time.Hour} {
		l := old
		if err := l.replace(next, hours, now); err != nil || !l.Expires.Equal(now.Add(want)) || l.active(now.Add(want)) || l.active(now) != (hours > 0) || l.ReplacedBy != next.ID {
			t.Errorf("overlap of %d hours: %v, ends %v", hours, err, l.Expires.Sub(now))
		}
		if l.replace(next, hours, now) == nil {
			t.Error("replaced twice")
		}
	}
	for _, mutate := range []func(l, n *vaultLogin, hours *int){
		func(_, _ *vaultLogin, hours *int) { *hours = 25 }, func(_, _ *vaultLogin, hours *int) { *hours = -1 }, func(l, _ *vaultLogin, _ *int) { l.Expires = now }, func(l, _ *vaultLogin, _ *int) { l.State = loginBlocked },
		func(_, n *vaultLogin, _ *int) { n.Path = "orders/other" }, func(_, n *vaultLogin, _ *int) { n.Item = vaultRandomID() }, func(_, n *vaultLogin, _ *int) { n.Replaces = "" }, func(_, n *vaultLogin, _ *int) { n.Accessor = old.Accessor },
	} {
		l, n, hours := old, next, 1
		mutate(&l, &n, &hours)
		if before := l; l.replace(n, hours, now) != vault.ErrConflict || l != before {
			t.Error("unproven replacement accepted")
		}
	}
	for body, want := range map[string]bool{`{"overlapHours":0}`: true, `{"overlapHours":24}`: true, `{}`: false, `{"overlapHours":25}`: false, `{"overlapHours":-1}`: false, `{"overlapHours":1.5}`: false, `{"overlapHours":null}`: false, `{"overlapHours":1,"path":"orders/other"}`: false} {
		r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		route := chi.NewRouteContext()
		route.URLParams.Add("loginId", old.ID)
		q := vaultRequest{project: vaultProjectID, action: vaultAppReplace}
		if err := q.parse(r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))); (err == nil) != want {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestVaultAppCreateProjection(t *testing.T) {
	for _, mode := range []string{"eligible", "growth", "full", "no paths", "pending", "invalid inventory", "other binding", "not ready", "no proof", "missing admin", "missing read", "missing api", "project token", "lost membership", "wrong project"} {
		t.Run(mode, func(t *testing.T) {
			v, g, owner, f := runtimeFixture()
			if _, err := resolveVaultBinding(t.Context(), g, g, g.target, owner, true); err != nil {
				t.Fatal(err)
			}
			row, quota, err := v.appScope(t.Context(), g.target, owner.Organization, &g.in)
			if err != nil {
				t.Fatal(err)
			}
			original := f
			count := 19
			switch mode {
			case "full":
				count = 20
			case "no paths":
				clear(quota.Secrets)
			case "pending":
				quota.Secrets["orders/db"] = vaultSlot{ID: pgdoc.NewID(), Pending: true}
			case "invalid inventory":
				quota.Secrets["orders/db"] = vaultSlot{}
			case "other binding":
				quota.Binding.ID = "other"
			case "not ready":
				row.Phase = vaultConfiguring
			case "missing admin":
				f.Patterns = []string{rbac.VaultRead, rbac.ProjectCloudResourceAPIAcc}
			case "missing read":
				f.Patterns = []string{rbac.VaultAdmin, rbac.ProjectCloudResourceAPIAcc}
			case "missing api":
				f.Patterns = []string{rbac.VaultRead, rbac.VaultAdmin}
			case "project token":
				f.Token = &httpx.ProjectToken{ProjectID: f.Project.ID, Level: "full"}
			case "lost membership":
				f.MembershipID = ""
			case "wrong project":
				f.Project = &rbac.ProjectFacts{ID: "other", Member: true}
			}
			checked := false
			can := appIssuanceEligible(f, row, quota, mode != "growth", func() bool { checked = true; return mode != "no proof" }) && count < 20
			if can != (mode == "eligible" || mode == "no paths" || mode == "pending") || checked != (mode == "eligible" || mode == "no proof" || mode == "full" || mode == "no paths" || mode == "pending") {
				t.Fatal("unexpected workload admission")
			}
			view := vaultAppListView{Logins: []vaultLoginView{}, CanCreateApp: can}
			if view.current(original).CanCreateApp != can {
				t.Fatal("final rights upgraded eligibility")
			}
			original.Patterns = []string{rbac.VaultAdmin}
			if view.current(original).CanCreateApp {
				t.Fatal("final rights retained reduced grant")
			}
			wire, _ := json.Marshal(view)
			if !strings.Contains(string(wire), `"canCreateApp":`) {
				t.Fatal("missing explicit decision")
			}
		})
	}
}

type fakeGrantGate struct {
	*runtimeGateFixture
	entry platformlife.VaultFenceEntry
}

func (g *fakeGrantGate) WithVaultGrantChange(ctx context.Context, id, service, location, region string, e platformlife.VaultFenceEntry, prepare, use func(context.Context, *platformlife.Installation, bool) error) error {
	g.entry = e
	if err := g.step("journal"); err != nil {
		return err
	}
	if err := prepare(ctx, &g.in, g.growth); err != nil {
		return err
	}
	g.step("unexpected grant")
	return errors.New("unverified")
}
func TestVaultAppRefusesMissingProofAndToolDispatch(t *testing.T) {
	for _, mode := range []string{"intent", "journal", "no space", "no edge"} {
		v, g, o, f := runtimeFixture()
		v.db = &pgdoc.DB{}
		if _, err := resolveVaultBinding(t.Context(), g, g, g.target, o, true); err != nil {
			t.Fatal(err)
		}
		gate := &fakeGrantGate{runtimeGateFixture: g}
		v.access = gate
		g.events = nil
		g.fail = mode
		g.growth = mode != "no space"
		if mode == "intent" {
			g.fail = "INTENT"
		}
		q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: vaultAppCreate, path: "orders/db", days: 90, appName: "checkout", appEpoch: "epoch"}
		a := vaultAudit{attempt: pgdoc.NewID(), service: q.service, event: audit.ClientUserEvent("owner", ""), log: func(_ context.Context, ev audit.AuditEvent) error { return g.step(ev.Outcome) }}
		a.event.Action, a.event.ProjectID, a.event.OrganizationID = q.action, q.project, o.Organization
		answer, err := v.run(t.Context(), g.target, q, f, &a)
		if answer != nil || err == nil || a.staged != nil || slices.Contains(g.events, "login") || slices.Contains(g.events, "unexpected grant") {
			t.Fatal("missing proof accepted")
		}
		if mode == "intent" {
			if len(g.events) != 1 {
				t.Fatal("journal before intent")
			}
		} else if gate.entry.Action != "create_login" || !vaultObjectID.MatchString(gate.entry.SubjectID) || gate.entry.ProjectID != q.project {
			t.Fatal("wrong grant journal identity")
		}
	}
	h := &Handler{vaultProvider: &vaultProvider{db: &pgdoc.DB{}}, audit: &audit.Service{}}
	for _, ctx := range []context.Context{auth.WithMCPDispatch(t.Context()), httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "user"})} {
		if _, err := h.VaultAppRead(ctx, "pi-1234abcd", "p-"+vaultProjectID+"-"+vaultProjectID, "dummy", "shop/db", 1); err != vault.ErrDenied {
			t.Fatal("non-edge caller reached data plane")
		}
	}
}
