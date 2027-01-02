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
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// twoRegions answers for one installation in each region.
type twoRegions struct {
	removalSite
	sites map[string]*platformlife.Installation
	down  string
}

func (s *twoRegions) WithVaultAccess(ctx context.Context, id, _, _, _ string, use func(context.Context, *platformlife.Installation, bool) error) error {
	if id == s.down || s.sites[id] == nil {
		return platformlife.ErrVaultAccessClosed
	}
	return use(ctx, s.sites[id], false)
}
func (s *twoRegions) WithVaultGrantChange(ctx context.Context, id, _, _, _ string, e platformlife.VaultFenceEntry, prepare, apply func(context.Context, *platformlife.Installation, bool) error) error {
	if err := prepare(ctx, s.sites[id], false); err != nil {
		return err
	}
	s.entries = append(s.entries, e)
	return apply(ctx, s.sites[id], false)
}
func (s *twoRegions) RunSnapshot(context.Context, string, bool) error { s.snapshots++; return nil }

func TestVaultProjectDeletionPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	for _, table := range []string{"auditEvent", "cloudResource", "vault_bindings", "vault_inventory"} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRepo(db)
	if err := repo.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	live, deletes := map[string]map[string]any{}, map[string]int{}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/sys/namespaces/")
		if live[path] == nil {
			w.WriteHeader(404)
			return
		}
		if r.Method == http.MethodDelete {
			deletes[path]++
			delete(live, path)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": live[path]})
	}))
	_, g, owner, _ := runtimeFixture()
	site := &twoRegions{removalSite: removalSite{revocationGate: revocationGate{g, client}}, sites: map[string]*platformlife.Installation{}}
	v := &vaultProvider{db: db, bindings: vaultBindingStore{db}, access: site, login: site}
	svc := NewService(repo, nil, nil, nil, nil)
	h := &Handler{svc: svc, cloud: cloud.NewRepo(db), vaultProvider: v}

	p := &Project{ID: vaultProjectID, Name: "shop", Status: StatusEnabled, OrganizationID: owner.Organization}
	var paths []string
	for _, region := range []string{"az1", "az2"} {
		in := g.in
		in.ID, in.ServiceID = "pi-0000000"+region[2:], "site-"+region
		in.Status.Providers = &platformlife.ProviderIDs{Vault: "vault-" + region}
		site.sites[in.ID] = &in
		p.Services = append(p.Services, map[string]any{"serviceId": "vault-" + region, "provider": "vault", "region": region})
		intent, err := vault.NewIntent(p.ID, "vault-"+region)
		if err != nil {
			t.Fatal(err)
		}
		row := vaultBindingRecord{ID: p.ID + ":vault-" + region, Phase: vaultReady, Namespace: vault.Binding{Intent: intent, ID: "child"},
			Owner: vaultOwner{owner.Organization, in.ID, in.ServiceID, region, owner.Cluster, owner.Seal}}
		if err := errors.Join(db.C("vault_bindings").Upsert(ctx, row.ID, row), db.C("vault_inventory").Upsert(ctx, row.ID,
			vaultLedger{Binding: row.Namespace, Secrets: map[string]vaultSlot{"db": {ID: pgdoc.NewID()}}, Keys: map[string]vaultSlot{}})); err != nil {
			t.Fatal(err)
		}
		live[intent.Path] = map[string]any{"id": "child", "path": intent.Path + "/", "custom_metadata": map[string]string{"pc_project": p.ID, "pc_service": intent.ServiceID}}
		paths = append(paths, intent.Path)
	}
	if _, err := repo.Insert(ctx, p); err != nil {
		t.Fatal(err)
	}
	stored := func() *Project {
		t.Helper()
		got, err := repo.FindByID(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	confirmed := func(query string) context.Context {
		return WithVaultConfirmation(httptest.NewRequest("DELETE", "/?"+query, nil).WithContext(ctx))
	}
	clock := time.Now().UTC()
	charges, rest := 0, 0
	job := NewDeletionJob(repo, resourceDeleterFunc(func(ctx context.Context, id string) error {
		if err := h.removeProjectVaults(ctx, stored()); err != nil {
			return err
		}
		rest++
		return nil
	}), nil)
	job.now = func() time.Time { return clock }
	job.SetFinalCharger(func(context.Context, *Project) error { charges++; return nil })
	sweep := func() int {
		t.Helper()
		n, err := job.ExecuteAll(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, query := range []string{"", "vaultSecretCount=1&vaultKeyCount=0"} {
		if _, err := svc.ScheduleDeletion(confirmed(query), stored(), false); err == nil || !strings.Contains(err.Error(), "2 secret paths") {
			t.Fatal("scheduled without the counts", err)
		}
	}
	if _, err := svc.DeleteNow(ctx, p.ID); err == nil || stored().Status != StatusEnabled {
		t.Fatal("deleted now without the counts", err)
	}
	const counts = "vaultSecretCount=2&vaultKeyCount=0"
	before := appEpoch(stored())
	if _, err := svc.ScheduleDeletion(confirmed(counts), stored(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.checkAppProject(ctx, vaultTarget{project: p.ID}, vaultBindingRecord{Owner: vaultOwner{Organization: owner.Organization}}); err != vault.ErrDenied {
		t.Fatal("a login works during the grace period", err)
	}
	if sweep() != 0 || len(deletes) != 0 || charges != 0 || removeRefused(h.removeProjectVaults(ctx, stored())) != nil || len(live) != 2 {
		t.Fatal("touched during the grace period")
	}
	if _, err := svc.CancelDeletion(ctx, p.ID); err != nil || !stored().IsEnabled() || appEpoch(stored()) == before {
		t.Fatal("a cancellation brings old logins back", err)
	}
	if n, err := db.C("vault_bindings").Count(ctx, pgdoc.M{"phase": vaultReady}); err != nil || n != 2 {
		t.Fatal("a cancellation lost the data", n, err)
	}

	if _, err := svc.ScheduleDeletion(confirmed(counts), stored(), false); err != nil {
		t.Fatal(err)
	}
	clock = time.Now().UTC().Add(2 * deletionGrace)
	site.down = "pi-00000002"
	if sweep() != 0 || charges != 1 || rest != 0 {
		t.Fatal("went on past the Vaults", charges, rest)
	}
	h.FinishVaultRemovals(ctx)
	if deletes[paths[0]] != 1 || deletes[paths[1]] != 0 || sweep() != 0 || rest != 0 {
		t.Fatal("did not wait for the second region", deletes)
	}
	if err := repo.Delete(ctx, p.ID); err != errVaultAttached {
		t.Fatal("the project went before its Vault", err)
	}
	site.down = ""
	if sweep() != 0 { // starts the second removal
		t.Fatal("ended with the second region left")
	}
	// FinishVaultRemovals holds the lock while it works: the deletion waits for the removal, not for the lock.
	if err := db.WithTryAdvisoryLock(ctx, "vault:"+p.ID+":vault-az2", func(context.Context) error {
		return h.removeProjectVaults(ctx, stored())
	}); err != errVaultRemoving {
		t.Fatal("a removal that runs: ", err)
	}
	h.FinishVaultRemovals(ctx)
	h.FinishVaultRemovals(ctx)
	if deletes[paths[0]] != 1 || deletes[paths[1]] != 1 || site.snapshots != 2 || len(site.entries) != 2 {
		t.Fatal("not once for each region", deletes, site.snapshots, len(site.entries))
	}
	if sweep() != 1 || rest != 1 || stored() != nil {
		t.Fatal("project not deleted", rest)
	}
}

type resourceDeleterFunc func(context.Context, string) error

func (f resourceDeleterFunc) DeleteProjectResources(ctx context.Context, id string) error {
	return f(ctx, id)
}

// removeRefused is nil for the refusal that keeps a Vault while its project can still come back.
func removeRefused(err error) error {
	if errors.Is(err, errVaultAttached) {
		return nil
	}
	return errors.New("not refused")
}
