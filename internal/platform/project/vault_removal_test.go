package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func TestVaultRemoveContract(t *testing.T) {
	_, _, _, f := runtimeFixture()
	for _, grants := range [][]string{{rbac.VaultAdmin}, {rbac.ProjectCloudResourceManage}, {"*"}, {rbac.VaultAdmin, rbac.ProjectCloudResourceManage}} {
		f.Patterns = grants
		if (vaultRights(f, vaultRemove) == nil) != (len(grants) == 2) {
			t.Error("remove requires both rights")
		}
	}
	for body, want := range map[string]*vaultCounts{
		`{"confirm":"shop","secretCount":2,"keyCount":0}`:   {Secrets: 2},
		`{"confirm":"shop"}`:                                nil,
		`{}`:                                                {Secrets: -1},
		`{"confirm":""}`:                                    {Secrets: -1},
		`{"secretCount":2,"keyCount":0}`:                    {Secrets: -1},
		`{"confirm":"shop","secretCount":2}`:                {Secrets: -1},
		`{"confirm":"shop","secretCount":"2","keyCount":0}`: {Secrets: -1},
		`{"confirm":"shop","secretCount":2,"keyCount":0,"namespace":"other"}`: {Secrets: -1},
	} {
		r := httptest.NewRequest("POST", "/?serviceId=svc&location=site", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		q := vaultRequest{project: vaultProjectID, action: vaultRemove}
		err := q.parse(r)
		switch {
		case want != nil && want.Secrets < 0:
			if err == nil {
				t.Error("accepted", body)
			}
		case err != nil || (q.removal == nil) != (want == nil) || want != nil && *q.removal != *want:
			t.Error("refused or misread", body, err)
		}
	}
}

// removalSite is the site of revocationGate with a journal and backups.
type removalSite struct {
	revocationGate
	lastGood  time.Time
	snapshots int
	entries   []platformlife.VaultFenceEntry
	cut       bool // the journal has the entry, and the portal stops there
}

func (s *removalSite) VaultBackupTaken(context.Context, string) (time.Time, bool, error) {
	return s.lastGood, false, nil
}
func (s *removalSite) RunSnapshot(_ context.Context, id string, force bool) error {
	if id != s.in.ID || !force {
		return errors.New("wrong snapshot")
	}
	s.snapshots++
	s.lastGood = time.Now().UTC()
	return nil
}
func (s *removalSite) WithVaultGrantChange(ctx context.Context, _, _, _, _ string, e platformlife.VaultFenceEntry, prepare, apply func(context.Context, *platformlife.Installation, bool) error) error {
	if err := prepare(ctx, &s.in, false); err != nil {
		return err
	}
	s.entries = append(s.entries, e)
	if s.cut {
		return platformlife.ErrVaultAccessClosed
	}
	return apply(ctx, &s.in, false)
}

type freshVaultSetup struct{}

func (freshVaultSetup) reconcile(_ context.Context, i vault.Intent) (vault.Binding, error) {
	return vault.Binding{Intent: i, ID: "second"}, nil
}
func (freshVaultSetup) prepare(context.Context, vault.Binding) error { return nil }
func (freshVaultSetup) verify(context.Context, vault.Binding) error  { return nil }

// Every removal and every login change asks the real site for these methods at run time.
func TestVaultRealSiteCanRemove(t *testing.T) {
	var access vaultAccess = (*platformlife.VaultJobs)(nil)
	if _, ok := access.(vaultRemovalSite); !ok {
		t.Error("no removal can finish on a real site")
	}
	if _, ok := access.(vaultGrantJournal); !ok {
		t.Error("no login can be made or revoked on a real site")
	}
}

func TestVaultRemovalPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	v, g, owner, f := runtimeFixture()
	v.db, v.bindings = db, vaultBindingStore{db}
	id := g.target.project + ":" + g.target.service
	bindings, inventory, stones, logins, sessions := db.C("vault_bindings"), db.C("vault_inventory"), db.C(vaultTombstoneTable), db.C(vaultLoginTable), db.C(vaultSessionTable)

	// The namespace at the recorded path, as OpenBao has it.
	var live map[string]any
	var deletes int
	var hold bool // the deletion goes on in the background
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if live == nil || r.URL.Path != "/v1/sys/namespaces/"+strings.TrimSuffix(live["path"].(string), "/") {
			w.WriteHeader(404)
			w.Write([]byte(`{"errors":[]}`))
			return
		}
		switch r.Method {
		case http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"data": live})
		case http.MethodDelete:
			deletes++
			live["tainted"] = true
			if !hold {
				live = nil
			}
			panic(http.ErrAbortHandler) // applied, but no reply
		default:
			t.Error("unexpected request", r.Method)
		}
	}))
	site := &removalSite{revocationGate: revocationGate{g, client}}
	v.access, v.login = site, site
	h := Handler{vaultProvider: &v}

	bind := func(phase, namespaceID string, l vaultLedger) vaultBindingRecord {
		t.Helper()
		for _, table := range []*pgdoc.Store{bindings, inventory, stones, logins, sessions} {
			if _, err := table.DeleteMany(ctx, pgdoc.M{}); err != nil {
				t.Fatal(err)
			}
		}
		live, deletes, hold = nil, 0, false
		site.snapshots, site.entries, site.cut, site.lastGood = 0, nil, false, time.Now().Add(-time.Hour)
		intent, err := vault.NewIntent(g.target.project, g.target.service)
		if err != nil {
			t.Fatal(err)
		}
		row := vaultBindingRecord{ID: id, Owner: owner, Namespace: vault.Binding{Intent: intent, ID: namespaceID}, Phase: phase}
		if err := bindings.Upsert(ctx, id, row); err != nil {
			t.Fatal(err)
		}
		if phase == vaultReady {
			l.Binding = row.Namespace
			if err := inventory.Upsert(ctx, id, l); err != nil {
				t.Fatal(err)
			}
		}
		return row
	}
	namespace := func(row vaultBindingRecord, id string) {
		live = map[string]any{"id": id, "path": row.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": row.Namespace.ProjectID, "pc_service": row.Namespace.ServiceID}}
	}
	ask := func(action string, counts *vaultCounts) (vaultSummary, error) {
		q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: action, removal: counts}
		a := vaultAudit{event: audit.ClientUserEvent("admin", ""), service: q.service, log: func(context.Context, audit.AuditEvent) error { return nil }}
		a.event.OrganizationID, a.event.ProjectID, a.event.Action = owner.Organization, q.project, action
		answer, err := v.run(ctx, g.target, q, f, &a)
		if err != nil {
			return vaultSummary{}, err
		}
		return answer().(vaultSummary), nil
	}
	phase := func() string {
		t.Helper()
		row, found, err := v.bindings.load(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			return ""
		}
		return row.Phase
	}
	data := vaultLedger{Secrets: map[string]vaultSlot{"shop/db": {ID: pgdoc.NewID()}}, Keys: map[string]vaultSlot{"orders": {ID: pgdoc.NewID(), Pending: true}}}
	none := vaultLedger{Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{}}

	t.Run("confirmed, interrupted at every step, and enabled again", func(t *testing.T) {
		row := bind(vaultReady, "child", data)
		namespace(row, "child")
		login := vaultLogin{ID: vaultRandomID(), Scope: row, State: loginActive}
		session := vaultSessionRow{ID: appDigest("token"), PublicID: vaultRandomID(), Kind: vaultAppSession, LoginID: login.ID, Scope: row, Accessor: "accessor", Expires: time.Now().Add(time.Hour)}
		if _, err := logins.InsertOne(ctx, login); err != nil {
			t.Fatal(err)
		}
		if _, err := sessions.InsertOne(ctx, session); err != nil {
			t.Fatal(err)
		}
		if _, err := ask(vaultRemove, &vaultCounts{Secrets: 1}); err != vault.ErrConflict || phase() != vaultReady {
			t.Fatal("removed with another count", err)
		}
		for range 2 { // a repeat is the same answer
			if s, err := ask(vaultRemove, &vaultCounts{1, 1}); err != nil || s.State != vaultRemoving || phase() != vaultRemoving {
				t.Fatal("not fenced", s, err)
			}
		}
		if s, err := ask(vaultOverview, nil); err != nil || s.State != vaultRemoving || s.CanEnable || s.CanRemove {
			t.Fatal("overview", s, err)
		}
		if _, err := ask(vaultEnable, nil); err != vault.ErrConflict {
			t.Fatal("enabled during the removal", err)
		}
		if _, _, err := v.appTarget(ctx, owner.Installation, row.Namespace.Path); err != vault.ErrDenied {
			t.Fatal("native access during the removal", err)
		}
		var saved vaultLogin
		if ok, err := logins.Get(ctx, login.ID, &saved); err != nil || !ok || saved.State != loginRevoked {
			t.Fatal("login survived", saved.State, err)
		}
		if n, err := sessions.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
			t.Fatal("session survived", n, err)
		}

		site.cut, hold = true, true
		h.FinishVaultRemovals(ctx)
		if phase() != vaultRemoving || site.snapshots != 1 || len(site.entries) != 1 || deletes != 0 {
			t.Fatal("deleted without the binding's record", phase(), site.snapshots, site.entries, deletes)
		}
		e := site.entries[0]
		if e.Action != "delete_namespace" || e.ProjectID != row.Namespace.ProjectID || !strings.HasSuffix(row.Namespace.Path, "-"+e.SubjectID) || len(e.SubjectID) != 24 {
			t.Fatal("wrong journal entry", e)
		}
		other := e
		other.SubjectID = strings.Repeat("0", 24)
		if v.blockPendingGrant(ctx, &g.in, owner.Region, other) == nil || phase() != vaultRemoving {
			t.Fatal("another generation resumed")
		}
		if err := v.blockPendingGrant(ctx, &g.in, owner.Region, e); err != nil || phase() != vaultDeleting {
			t.Fatal("not resumed from the journal", err)
		}
		site.cut = false
		h.FinishVaultRemovals(ctx)
		if phase() != vaultDeleting || deletes != 1 {
			t.Fatal("ended while OpenBao still has the namespace", phase(), deletes)
		}
		live = nil
		h.FinishVaultRemovals(ctx)
		if phase() != "" || deletes != 1 || site.snapshots != 1 || len(site.entries) != 1 {
			t.Fatal("absent after a recorded deletion", phase(), deletes, site.snapshots, site.entries)
		}
		if ok, err := inventory.Exists(ctx, pgdoc.M{"_id": id}); err != nil || ok {
			t.Fatal("inventory left", err)
		}
		var stone vaultTombstone
		if ok, err := stones.Get(ctx, row.Namespace.Path, &stone); err != nil || !ok || stone.RemovedAt.IsZero() || stone.Binding != row || stone.RequestedBy != "admin" || stone.Inventory.counts() != (vaultCounts{1, 1}) {
			t.Fatal("no tombstone", stone, err)
		}
		again, err := resolveVaultBinding(ctx, v.bindings, freshVaultSetup{}, g.target, owner, true)
		if err != nil || again.Path == row.Namespace.Path || phase() != vaultReady {
			t.Fatal("not enabled with a fresh generation", err)
		}
		if rows, _, err := v.apps(ctx, vaultBindingRecord{ID: id}); err != nil || len(rows) != 0 {
			t.Fatal("logins of the removed Vault block the new one", err)
		}
	})

	t.Run("never deletes what is not proven ours", func(t *testing.T) {
		for _, found := range []string{"other", ""} {
			row := bind(vaultReady, "child", none)
			if found != "" {
				namespace(row, found)
			}
			if _, err := ask(vaultRemove, new(vaultCounts)); err != nil {
				t.Fatal(err)
			}
			h.FinishVaultRemovals(ctx)
			if phase() != vaultRemoving || deletes != 0 || len(site.entries) != 0 || site.snapshots != 0 {
				t.Fatalf("namespace %q: %s, %d deletes, %v", found, phase(), deletes, site.entries)
			}
		}
	})

	t.Run("a setup that did not finish", func(t *testing.T) {
		bind(vaultCreating, "", none)
		if _, err := ask(vaultRemove, new(vaultCounts)); err != nil {
			t.Fatal(err)
		}
		h.FinishVaultRemovals(ctx)
		if phase() != "" || deletes != 0 || len(site.entries) != 0 {
			t.Fatal("a namespace that was never made", phase(), deletes)
		}
		row := bind(vaultCreating, "", none)
		namespace(row, "late")
		if _, err := ask(vaultRemove, new(vaultCounts)); err != nil {
			t.Fatal(err)
		}
		h.FinishVaultRemovals(ctx)
		if phase() != "" || deletes != 1 || len(site.entries) != 1 {
			t.Fatal("the namespace of a lost answer", phase(), deletes)
		}
	})

	t.Run("an attachment that was never enabled", func(t *testing.T) {
		repo := NewRepo(db)
		h.svc, h.cloud = NewService(repo, nil, nil, nil, nil), cloud.NewRepo(db)
		if _, err := repo.Insert(ctx, &Project{ID: g.target.project, Services: []any{
			map[string]any{"serviceId": g.target.service, "provider": "vault"}, map[string]any{"serviceId": g.target.location, "provider": "proxmox"}}}); err != nil {
			t.Fatal(err)
		}
		q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location}
		bind(vaultReady, "child", none)
		if _, err := h.detachVault(ctx, q); err != vault.ErrConflict {
			t.Fatal("detached with a namespace", err)
		}
		if _, err := bindings.DeleteByID(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := h.detachVault(ctx, q); err != vault.ErrConflict {
			t.Fatal("detached with an inventory", err)
		}
		if _, err := inventory.DeleteByID(ctx, id); err != nil {
			t.Fatal(err)
		}
		answer, err := h.detachVault(ctx, q)
		if err != nil || answer().(vaultSummary).State != vaultDetached {
			t.Fatal(err)
		}
		p, err := repo.FindByID(ctx, q.project)
		if err != nil || len(p.Services) != 1 || p.ServiceIDs()[0] != q.location {
			t.Fatal("wrong attachments left", p.Services, err)
		}
	})
}
