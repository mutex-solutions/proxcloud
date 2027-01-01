package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// restoredData is a restored namespace by secret path and key.
type restoredData struct {
	items   map[string]vault.History
	keys    map[string]uint64
	forgets []string
	err     error
}

func (d *restoredData) Inventory(context.Context, string) ([]string, []string, error) {
	return slices.Sorted(maps.Keys(d.items)), slices.Sorted(maps.Keys(d.keys)), d.err
}
func (d *restoredData) History(_ context.Context, _, path string) (vault.History, error) {
	return d.items[path], nil
}
func (d *restoredData) Key(_ context.Context, _, name string) (vault.Key, error) {
	return vault.Key{Name: name, Latest: d.keys[name]}, nil
}
func (d *restoredData) ForgetItem(_ context.Context, _, path, id string, created time.Time) error {
	h, ok := d.items[path]
	if !ok {
		return nil
	}
	if !h.MatchesItem(id, created) {
		return vault.ErrIdentity
	}
	delete(d.items, path)
	d.forgets = append(d.forgets, path)
	return nil
}

func TestVaultRestoredInventory(t *testing.T) {
	created := time.Date(2026, 12, 30, 1, 2, 3, 4000, time.UTC)
	older := created.Add(-time.Hour)
	intent, err := vault.NewIntent(vaultProjectID, "store")
	if err != nil {
		t.Fatal(err)
	}
	const now, before = "1234567890abcdef12345678", "aaaaaaaaaaaaaaaaaaaaaaaa"
	receipt := func(id string, at time.Time) platformlife.VaultFenceEntry {
		e, err := platformlife.ForgetReceipt(vaultProjectID, "shop/db", id, at.Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	other := receipt(before, older)
	other.ProjectID = strings.Repeat("b", 24)
	item := func(id string, at time.Time, version uint64) vault.History {
		return vault.History{Current: version, ItemID: id, CreatedAt: at}
	}
	current := map[string]vaultSlot{"shop/db": {ID: now, CreatedAt: created, Version: 2}}
	for name, tc := range map[string]struct {
		data    map[string]vault.History
		keys    map[string]uint64
		ledger  map[string]vaultSlot
		journal []platformlife.VaultFenceEntry
		same    bool
		forgets int
		slots   int
	}{
		"same":                    {map[string]vault.History{"shop/db": item(now, created, 2)}, nil, current, nil, true, 0, 1},
		"overwritten since":       {map[string]vault.History{"shop/db": item(now, created, 1)}, nil, current, nil, false, 0, 1},
		"written since":           {nil, nil, current, nil, false, 0, 1},
		"item without identity":   {map[string]vault.History{"shop/db": {}}, nil, current, nil, false, 0, 1},
		"another item":            {map[string]vault.History{"shop/db": item(before, older, 2)}, nil, current, nil, false, 0, 1},
		"unknown name":            {map[string]vault.History{"shop/db": item(now, created, 2), "x": item(before, older, 1)}, nil, current, nil, false, 0, 1},
		"key rotated since":       {nil, map[string]uint64{"orders": 1}, nil, nil, false, 0, 0},
		"key the same":            {nil, map[string]uint64{"orders": 3}, nil, nil, true, 0, 0},
		"forgotten since":         {map[string]vault.History{"shop/db": item(before, older, 5)}, nil, nil, []platformlife.VaultFenceEntry{receipt(before, older)}, true, 1, 0},
		"receipt of another item": {map[string]vault.History{"shop/db": item(now, created, 2)}, nil, current, []platformlife.VaultFenceEntry{receipt(before, older), other}, true, 0, 1},
		"receipt not applied yet": {map[string]vault.History{"shop/db": item(now, created, 2)}, nil, current, []platformlife.VaultFenceEntry{receipt(now, created)}, true, 1, 0},
		"forgotten and made anew": {map[string]vault.History{"shop/db": item(before, older, 5)}, nil, current, []platformlife.VaultFenceEntry{receipt(before, older)}, false, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := &restoredData{items: maps.Clone(tc.data), keys: tc.keys}
			l := &vaultQuota{vaultLedger: vaultLedger{Binding: vault.Binding{Intent: intent, ID: "child"}, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{}},
				save: func(context.Context, vaultLedger) error { return nil }}
			maps.Copy(l.Secrets, tc.ledger)
			if tc.keys != nil {
				l.Keys["orders"] = vaultSlot{ID: before, Version: 3}
			}
			same, err := l.settleRestored(t.Context(), d, "service", tc.journal)
			if err != nil || same != tc.same || len(d.forgets) != tc.forgets || len(l.Secrets) != tc.slots {
				t.Fatal(same, err, d.forgets, l.Secrets)
			}
		})
	}
}

// cutoverSite is a restored voter with everything that this test writes to it.
type cutoverSite struct {
	removalSite
	mu   sync.Mutex
	rows map[string]any // namespace, a space, path
	down bool
	busy string // one of rows that is not readable now
}

func (s *cutoverSite) WithVaultAccess(ctx context.Context, _, _, _, _ string, use func(context.Context, *platformlife.Installation, bool) error) error {
	return use(ctx, &s.in, true)
}
func (s *cutoverSite) WithVaultRead(ctx context.Context, _, _, _, _ string, use func(context.Context, *platformlife.Installation, bool) error) error {
	return use(ctx, &s.in, true)
}

func (s *cutoverSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, space := strings.TrimPrefix(r.URL.Path, "/v1/"), r.Header.Get("X-Vault-Namespace")
	if s.down {
		w.WriteHeader(503)
		return
	}
	if path == "sys/health" {
		fmt.Fprintf(w, `{"initialized":true,"sealed":false,"standby":false,"version":%q,"cluster_id":%q}`, vault.ServerVersion, s.in.Status.Vault.Workload.ClusterID)
		return
	}
	key := space + " " + path
	if key == s.busy {
		w.WriteHeader(503)
		return
	}
	if s.serveUse(w, r, path) {
		return
	}
	switch r.Method {
	case http.MethodPost:
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if rest, ok := strings.CutPrefix(path, "sys/policies/acl/"); ok {
			in["name"] = rest
		}
		s.rows[key] = in
		w.WriteHeader(204)
		return
	case http.MethodDelete:
		delete(s.rows, key)
		w.WriteHeader(204)
		return
	}
	data := s.rows[key]
	if r.URL.Query().Get("list") == "true" {
		seen := map[string]bool{}
		for k := range s.rows {
			if rest, ok := strings.CutPrefix(k, key+"/"); ok {
				dir, _, nested := strings.Cut(rest, "/")
				if nested {
					dir += "/"
				}
				seen[dir] = true
			}
		}
		if data = nil; len(seen) > 0 {
			data = map[string]any{"keys": slices.Sorted(maps.Keys(seen))}
		}
	}
	if data == nil {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"errors":[]}`)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func TestVaultCutoverPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	const cluster, caseOne, caseTwo = "10000000-0000-4000-8000-000000000001", "aa222222-2222-4222-a222-222222222222", "bb222222-2222-4222-a222-222222222222"
	v, g, owner, f := runtimeFixture()
	owner.Cluster, g.in.Status.Vault.Workload.ClusterID = cluster, cluster
	site := &cutoverSite{rows: map[string]any{}}
	client := revocationClient(t, site)
	site.removalSite = removalSite{revocationGate: revocationGate{g, client}, lastGood: time.Now().Add(-time.Hour)}
	v.db, v.bindings, v.access, v.login = db, vaultBindingStore{db}, site, site
	v.quota = func(ctx context.Context, id string, s vaultSite) (*vaultQuota, error) {
		return loadVaultQuota(ctx, db, id, s)
	}
	h := Handler{vaultProvider: &v}

	created := time.Date(2026, 12, 30, 1, 2, 3, 0, time.UTC)
	item := func(id string, version int) map[string]any {
		return map[string]any{"current_version": version, "created_time": created, "custom_metadata": map[string]string{"pc_item": id},
			"versions": map[string]any{fmt.Sprint(version): map[string]any{"destroyed": false, "deletion_time": ""}}}
	}
	// bind is one project: its ledger holds shop/db, and so does the snapshot.
	slot := vaultSlot{ID: vaultRandomID(), CreatedAt: created, Version: 1}
	rows := map[string]vaultBindingRecord{}
	projectOf := map[string]string{}
	bind := func(name, phase string, inSnapshot bool) vaultBindingRecord {
		t.Helper()
		project := vaultRandomID()
		projectOf[name] = project
		intent, err := vault.NewIntent(project, g.target.service)
		if err != nil {
			t.Fatal(err)
		}
		b := vault.Binding{Intent: intent, ID: "child"}
		if inSnapshot {
			site.rows[" sys/namespaces/"+intent.Path] = map[string]any{"id": b.ID, "path": intent.Path + "/", "custom_metadata": map[string]string{"pc_project": project, "pc_service": intent.ServiceID}}
			if err := (&vaultSetup{client: client, token: "parent"}).prepare(ctx, b); err != nil {
				t.Fatal(err)
			}
			site.rows[intent.Path+" secret/metadata/shop/db"] = item(slot.ID, 1)
		}
		if phase == vaultCreating {
			b.ID = ""
		}
		row := vaultBindingRecord{ID: project + ":" + g.target.service, Owner: owner, Namespace: b, Phase: phase}
		if err := db.C("vault_bindings").Upsert(ctx, row.ID, row); err != nil {
			t.Fatal(err)
		}
		if phase == vaultReady {
			if err := db.C("vault_inventory").Upsert(ctx, row.ID, vaultLedger{Binding: b, Secrets: map[string]vaultSlot{"shop/db": slot}, Keys: map[string]vaultSlot{}}); err != nil {
				t.Fatal(err)
			}
		}
		rows[name] = row
		return row
	}
	load := func(name string) vaultBindingRecord {
		t.Helper()
		row, _, err := v.bindings.load(ctx, rows[name].ID)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	same := bind("same", vaultReady, true)
	paths := map[string]vaultSlot{"shop/db": slot}
	for i := range 70 {
		path := fmt.Sprintf("app%d/db/prod/password", i)
		s := vaultSlot{ID: vaultRandomID(), CreatedAt: created, Version: 1}
		paths[path] = s
		site.rows[same.Namespace.Path+" secret/metadata/"+path] = item(s.ID, 1)
	}
	if err := db.C("vault_inventory").Upsert(ctx, same.ID, vaultLedger{Binding: same.Namespace, Secrets: paths, Keys: map[string]vaultSlot{}}); err != nil {
		t.Fatal(err)
	}
	written := bind("written since", vaultReady, true)
	if err := db.C("vault_inventory").Upsert(ctx, written.ID, vaultLedger{Binding: written.Namespace, Secrets: map[string]vaultSlot{"shop/db": slot, "shop/new": {ID: vaultRandomID(), CreatedAt: created, Version: 1}}, Keys: map[string]vaultSlot{}}); err != nil {
		t.Fatal(err)
	}
	bind("made since", vaultReady, false)
	forgotten := bind("forgotten since", vaultReady, true)
	gone := vaultRandomID()
	site.rows[forgotten.Namespace.Path+" secret/metadata/old/one"] = item(gone, 3)
	receipt, err := platformlife.ForgetReceipt(forgotten.Namespace.ProjectID, "old/one", gone, created.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	removed := bind("removed since", vaultReady, true)
	broken := bind("no ledger", vaultReady, true)
	if ok, err := db.C("vault_inventory").DeleteByID(ctx, broken.ID); err != nil || !ok {
		t.Fatal(err)
	}
	bind("creating", vaultCreating, false)
	bind("configuring", vaultConfiguring, false)
	foreign := bind("another cluster", vaultReady, true)
	foreign.Owner.Cluster = "20000000-0000-4000-8000-000000000002"
	if err := db.C("vault_bindings").Upsert(ctx, foreign.ID, foreign); err != nil {
		t.Fatal(err)
	}

	login := vaultLogin{ID: vaultRandomID(), Scope: same, Epoch: "epoch", Name: "app", Path: "shop/db", Item: slot.ID, Credential: vaultRandomID(), Days: 30, State: loginActive,
		Role: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", Accessor: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", Expires: time.Now().Add(time.Hour)}
	session := vaultSessionRow{ID: appDigest("old token"), PublicID: vaultRandomID(), Kind: vaultAppSession, LoginID: login.ID, Scope: same, Credential: login.Credential, Item: login.Item, Accessor: "accessor", Expires: time.Now().Add(time.Minute)}
	if _, err := db.C(vaultLoginTable).InsertOne(ctx, login); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C(vaultSessionTable).InsertOne(ctx, session); err != nil {
		t.Fatal(err)
	}

	q := platformlife.VaultCutover{CaseID: caseOne, Proven: true, Journal: []platformlife.VaultFenceEntry{{Action: "genesis"}, receipt, removalEntry(removed.Namespace)}}
	site.down = true
	if _, err := v.cutoverProjects(ctx, &g.in, q); err == nil || load("same") != same {
		t.Fatal("settled without the voter", err)
	}
	site.down = false
	// One answer that is missing now says nothing about the project: try again later.
	site.busy = same.Namespace.Path + " secret/metadata/shop/db"
	if _, err := v.cutoverProjects(ctx, &g.in, q); err == nil || load("same") != same {
		t.Fatal("a passing error settled a sound project", err)
	}
	site.busy = ""
	if err := db.WithTryAdvisoryLock(ctx, "vault:"+same.ID, func(context.Context) error {
		if _, err := v.cutoverProjects(ctx, &g.in, q); !errors.Is(err, platformlife.ErrVaultBusy) {
			t.Error("did not wait for a request of a project", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := v.cutoverProjects(ctx, &g.in, q)
	if err != nil || len(entries) != 8 {
		t.Fatal(entries, err)
	}
	for name, phase := range map[string]string{"same": vaultReady, "written since": vaultReview, "made since": vaultReview, "no ledger": vaultReview, "forgotten since": vaultReady,
		"removed since": vaultDeleting, "creating": vaultCreating, "configuring": vaultCreating} {
		row := load(name)
		want := platformlife.VaultFenceEntry{Action: "cutover", ProjectID: projectOf[name], SubjectID: row.Generation}
		if phase == vaultDeleting {
			want = removalEntry(row.Namespace)
		}
		if row.Phase != phase || row.RecoveryCase != caseOne || !vaultObjectID.MatchString(row.Generation) || !slices.Contains(entries, want) || !row.at(&g.in) {
			t.Errorf("%s: %+v", name, row)
		}
	}
	if load("another cluster") != foreign {
		t.Error("touched the binding of another Vault")
	}
	if site.rows[forgotten.Namespace.Path+" secret/metadata/old/one"] != nil || site.rows[forgotten.Namespace.Path+" secret/metadata/shop/db"] == nil {
		t.Error("the recorded deletion was not applied again, or more than it")
	}
	if ok, err := db.C(vaultTombstoneTable).Exists(ctx, pgdoc.M{"_id": removed.Namespace.Path}); err != nil || !ok {
		t.Error("no record of the removed namespace", err)
	}
	again, err := v.cutoverProjects(ctx, &g.in, q)
	if err != nil || !slices.Equal(again, entries) {
		t.Fatal("a repeat settled a project twice", err)
	}

	// The old token and login are refused, and the login's name gets free again.
	if n, err := db.C(vaultSessionTable).Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatal("a session outlived the restore", n, err)
	}
	var saved vaultLogin
	if ok, err := db.C(vaultLoginTable).Get(ctx, login.ID, &saved); err != nil || !ok || saved.State != loginBlocked || saved.active(time.Now()) || saved.Scope != load("same") || session.allows(saved, time.Now()) {
		t.Fatal("an earlier login works", saved, err)
	}
	site.rows[same.Namespace.Path+" sys/auth"] = map[string]any{"approle/": map[string]string{"type": "approle"}}
	h.RetryVaultRevocations(ctx)
	if ok, err := db.C(vaultLoginTable).Get(ctx, login.ID, &saved); err != nil || !ok || saved.State != loginRevoked {
		t.Fatal("the login that the snapshot does not have was not retired", saved.State, err)
	}

	// A project in review answers with its state, and can only be removed.
	ask := func(action string, counts *vaultCounts) (vaultSummary, error) {
		target, facts, project := g.target, f, *f.Project
		target.project, project.ID, facts.Project = projectOf["made since"], projectOf["made since"], &project
		q := vaultRequest{project: target.project, service: target.service, location: target.location, action: action, path: "shop/db", version: 1, removal: counts}
		a := vaultAudit{event: audit.ClientUserEvent("admin", ""), service: q.service, log: func(context.Context, audit.AuditEvent) error { return nil }}
		a.event.OrganizationID, a.event.ProjectID, a.event.Action = owner.Organization, q.project, action
		answer, err := v.run(ctx, target, q, facts, &a)
		if err != nil {
			return vaultSummary{}, err
		}
		s, _ := answer().(vaultSummary)
		return s, nil
	}
	for _, action := range []string{vaultReveal, vaultEnable, vaultKeys, vaultAppList, vaultSessionList} {
		if _, err := ask(action, nil); err != vault.ErrConflict {
			t.Error(action, "during a review", err)
		}
	}
	if s, err := ask(vaultOverview, nil); err != nil || s.State != vaultReview || s.SecretCount != 1 || s.CanEnable || !s.CanRemove || s.Read || s.Connection != nil {
		t.Fatal("overview of a review", s, err)
	}
	if _, _, err := v.appTarget(ctx, owner.Installation, rows["made since"].Namespace.Path); err != vault.ErrDenied {
		t.Fatal("native access during a review", err)
	}
	if s, err := ask(vaultRemove, &vaultCounts{Secrets: 1}); err != nil || s.State != vaultRemoving {
		t.Fatal("cannot remove a Vault in review", s, err)
	}
	h.FinishVaultRemovals(ctx)
	for _, name := range []string{"made since", "removed since"} {
		if _, found, err := v.bindings.load(ctx, rows[name].ID); err != nil || found {
			t.Error(name, "was not removed to its end", err)
		}
	}

	// A history that proves nothing opens nothing, and the next case starts over.
	q.CaseID, q.Proven = caseTwo, false
	generation := load("same").Generation
	if entries, err = v.cutoverProjects(ctx, &g.in, q); err != nil || len(entries) != 6 {
		t.Fatal(entries, err)
	}
	for _, name := range []string{"same", "forgotten since", "written since"} {
		if row := load(name); row.Phase != vaultReview || row.RecoveryCase != caseTwo {
			t.Error(name, "opened on an unproven history", row.Phase)
		}
	}
	if load("same").Generation == generation {
		t.Error("two restores with one generation")
	}
}
