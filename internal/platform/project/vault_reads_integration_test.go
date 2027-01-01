//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// openSite admits everybody and counts who came as a reader.
type openSite struct {
	in            platformlife.Installation
	client        *vault.Client
	reads, writes atomic.Int32
}

func (s *openSite) WithVaultAccess(ctx context.Context, _, _, _, _ string, use func(context.Context, *platformlife.Installation, bool) error) error {
	s.writes.Add(1)
	return use(ctx, &s.in, true)
}
func (s *openSite) WithVaultRead(ctx context.Context, _, _, _, _ string, use func(context.Context, *platformlife.Installation, bool) error) error {
	s.reads.Add(1)
	return use(ctx, &s.in, true)
}
func (s *openSite) WithVaultProvisioner(_ context.Context, _ *platformlife.Installation, use func(*vault.Client, string) error) error {
	return use(s.client, "parent")
}
func (s *openSite) VaultNativeReady(context.Context, *platformlife.Installation) error { return nil }
func (s *openSite) VaultUIReady(context.Context, *platformlife.Installation) bool      { return false }

// childOf serves the data plane without a namespace of its own.
type childOf struct {
	vaultBindingFixture
	data vaultData
}

func (c *childOf) verify(context.Context, vault.Binding) error { return nil }
func (c *childOf) withChild(_ context.Context, use func(vaultData, string, string) error) error {
	return use(c.data, "child", "service")
}

func TestVaultReadsOfOneProjectOverlap(t *testing.T) {
	e := newFnEnv(t)
	upsert := vaultProject(e)
	const uid = "11111111-2222-3333-4444-55555555555"
	target := vaultTarget{vaultProjectID, "store", "pve", "az1", "pi-1234abcd"}
	owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
	intent, err := vault.NewIntent(vaultProjectID, "store")
	if err != nil {
		t.Fatal(err)
	}
	id := vaultProjectID + ":store"
	row := vaultBindingRecord{ID: id, Owner: owner, Namespace: vault.Binding{Intent: intent, ID: "child"}, Phase: vaultReady}
	upsert("vault_bindings", id, row)
	slot := vaultSlot{ID: vaultRandomID(), CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	inventory := func(binding vaultBindingRecord, slots map[string]vaultSlot) {
		t.Helper()
		upsert("vault_inventory", binding.ID, struct {
			ID string `json:"id"`
			vaultLedger
		}{binding.ID, vaultLedger{Binding: binding.Namespace, Secrets: slots, Keys: map[string]vaultSlot{}}})
	}
	inventory(row, map[string]vaultSlot{"orders/db": slot})
	login := vaultLogin{ID: vaultRandomID(), Name: "orders", Path: "orders/db", Item: slot.ID, Scope: row, State: loginActive, Credential: vaultRandomID(), Role: uid + "6", Accessor: uid + "7",
		Expires: time.Now().Add(time.Hour).UTC(), Days: 1, Epoch: ":initial"}
	upsert(vaultLoginTable, login.ID, login)
	session := vaultSessionRow{ID: appDigest("app-token"), PublicID: vaultRandomID(), Kind: vaultAppSession, Scope: row, LoginID: login.ID, Credential: login.Credential,
		Item: slot.ID, Accessor: "accessor", Expires: time.Now().Add(5 * time.Minute).UTC()}
	upsert(vaultSessionTable, session.ID, session)

	const otherID = "fedcba9876543210fedcba98"
	var otherProject Project
	if found, err := e.db.C("project").Get(e.ctx, vaultProjectID, &otherProject); err != nil || !found {
		t.Fatal("read project fixture:", found, err)
	}
	otherProject.ID = otherID
	upsert("project", otherID, otherProject)
	otherIntent, err := vault.NewIntent(otherID, target.service)
	if err != nil {
		t.Fatal(err)
	}
	other := vaultBindingRecord{ID: otherID + ":store", Owner: owner, Namespace: vault.Binding{Intent: otherIntent, ID: "other-child"}, Phase: vaultReady}
	upsert("vault_bindings", other.ID, other)
	inventory(other, map[string]vaultSlot{"orders/db": slot})
	otherLogin := login
	otherLogin.ID, otherLogin.Scope = vaultRandomID(), other
	upsert(vaultLoginTable, otherLogin.ID, otherLogin)
	otherSession := session
	otherSession.ID, otherSession.PublicID, otherSession.Scope, otherSession.LoginID = appDigest("other-token"), vaultRandomID(), other, otherLogin.ID
	upsert(vaultSessionTable, otherSession.ID, otherSession)

	rows := map[string]any{
		"sys/namespaces/" + intent.Path:      map[string]any{"id": "child", "path": intent.Path + "/", "custom_metadata": map[string]string{"pc_project": vaultProjectID, "pc_service": "store"}},
		"sys/namespaces/" + otherIntent.Path: map[string]any{"id": "other-child", "path": otherIntent.Path + "/", "custom_metadata": map[string]string{"pc_project": otherID, "pc_service": "store"}},
		"sys/mounts/secret":                  map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                 map[string]string{"type": "transit"},
		"secret/config":                      map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                map[string]bool{"disable_upsert": true},
		"secret/data/orders/db":              map[string]any{"data": map[string]string{"user": "orders"}, "metadata": map[string]any{"version": 1}},
	}
	entered, release := make(chan struct{}, 8), make(chan struct{})
	site := &openSite{client: revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		if path == "secret/data/orders/db" {
			entered <- struct{}{}
			<-release
		}
		if r.Method != http.MethodGet || rows[path] == nil {
			t.Error("unexpected operation", r.Method, path)
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rows[path]})
	}))}
	site.in.ID, site.in.ServiceID = target.installation, target.location
	site.in.Status.Providers = &platformlife.ProviderIDs{Vault: "store"}
	site.in.Status.Vault = &platformlife.VaultStatus{SealID: owner.Seal, Workload: platformlife.VaultWorkload{ClusterID: owner.Cluster}}
	v := &vaultProvider{db: e.db, access: site, login: site, bindings: vaultBindingStore{e.db}, quota: func(ctx context.Context, id string, s vaultSite) (*vaultQuota, error) {
		return loadVaultQuota(ctx, e.db, id, s)
	}}
	e.h.vaultProvider = v

	t.Run("six overlapping reads while a change waits", func(t *testing.T) {
		var group sync.WaitGroup
		read := func() {
			group.Go(func() {
				got, err := e.h.VaultAppRead(e.ctx, target.installation, intent.Path, "app-token", "orders/db", 0)
				if err != nil || got.Reveal()["user"] != "orders" {
					t.Error("read", err)
				}
			})
		}
		free := sync.OnceFunc(func() { close(release) })
		defer group.Wait()
		defer free()
		for range 4 {
			read()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("reads of the project did not run side by side")
			}
		}
		read()
		read()
		bounded, cancel := context.WithTimeout(e.ctx, 3*time.Second)
		defer cancel()
		if _, err := e.h.VaultNativeSession(bounded, target.installation, otherIntent.Path, "other-token"); err != nil {
			t.Fatal("another binding could not enter:", err)
		}
		changed := make(chan error, 1)
		group.Go(func() {
			changed <- e.db.WithAdvisoryLockWait(e.ctx, "vault:"+id, false, vaultProjectWait, func(context.Context) error { return nil })
		})
		select {
		case err := <-changed:
			t.Fatal("a change ran beside a read", err)
		case <-entered:
			t.Fatal("more than four reads entered before a slot opened")
		case <-time.After(200 * time.Millisecond):
		}
		free()
		if err := <-changed; err != nil {
			t.Fatal("the change never got its turn", err)
		}
		group.Wait()
		if site.reads.Load() != 7 || site.writes.Load() != 0 {
			t.Fatal("wrong admission", site.reads.Load(), site.writes.Load())
		}
	})

	t.Run("two reads repair two items", func(t *testing.T) {
		pending := func() vaultSlot { return vaultSlot{ID: vaultRandomID(), Pending: true, ReservedAt: slot.CreatedAt} }
		slots := map[string]vaultSlot{"a": pending(), "b": pending()}
		inventory(row, slots)
		var inside atomic.Int32
		child := &childOf{data: fixtureVaultData{
			history: func(_, path string) (vault.History, error) {
				inside.Add(1)
				for end := time.Now().Add(300 * time.Millisecond); inside.Load() < 2 && time.Now().Before(end); { // give a second repair the time to join
					time.Sleep(5 * time.Millisecond)
				}
				return vault.History{Current: 1, Versions: []vault.Version{{Number: 1}}, ItemID: slots[path].ID, CreatedAt: slot.CreatedAt}, nil
			},
			read: func(string, string, uint64) (vault.Secret, error) { return vault.Secret{Version: 1}, nil },
		}}
		_, _, _, f := runtimeFixture()
		var group sync.WaitGroup
		for path := range slots {
			group.Go(func() {
				if err := e.db.WithAdvisoryLockWait(e.ctx, "vault:"+id, true, vaultProjectWait, func(ctx context.Context) error {
					_, err := v.serve(ctx, child, target, owner, true, vaultRequest{action: vaultReveal, path: path, version: 1}, f, new(vaultAudit))
					return err
				}); err != nil {
					t.Error("read of a pending item", err)
				}
			})
		}
		group.Wait()
		var after vaultLedger
		if ok, err := e.db.C("vault_inventory").Get(e.ctx, id, &after); err != nil || !ok || after.Secrets["a"].Pending || after.Secrets["b"].Pending {
			t.Fatal("one repair undid the other", after.Secrets, err)
		}
	})

	t.Run("sign-ins keep the session limit", func(t *testing.T) {
		a := vaultAudit{log: func(context.Context, audit.AuditEvent) error { return nil }}
		signIn := func() error {
			s := session
			s.ID, s.PublicID = appDigest(vaultRandomID()), vaultRandomID()
			return v.commitSession(e.ctx, s, &a)
		}
		for range vaultSessionLimit - 3 { // one is there already
			if err := signIn(); err != nil {
				t.Fatal(err)
			}
		}
		var made, refused atomic.Int32
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				switch err := signIn(); err {
				case nil:
					made.Add(1)
				case vault.ErrRateLimited:
					refused.Add(1)
				default:
					t.Error(err)
				}
			})
		}
		group.Wait()
		if n, err := e.db.C(vaultSessionTable).Count(e.ctx, pgdoc.M{"scope.id": id}); err != nil || n != vaultSessionLimit || made.Load() != 2 || refused.Load() != 6 {
			t.Fatal("wrong count", n, made.Load(), refused.Load(), err)
		}
	})
}
