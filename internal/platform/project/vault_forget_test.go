package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

type forgetFixture struct {
	present bool
	deletes int
}

func (f *forgetFixture) ForgetItem(context.Context, string, string, string, time.Time) error {
	if f.present {
		f.present = false
		f.deletes++
	}
	return nil
}

func TestVaultForgetQuotaAndGrantIdentity(t *testing.T) {
	const path = "shop/db"
	ctx := t.Context()
	intent, err := vault.NewIntent(vaultProjectID, "store")
	if err != nil {
		t.Fatal(err)
	}
	binding := vault.Binding{Intent: intent, ID: "child"}
	quota := &vaultQuota{vaultLedger: vaultLedger{Binding: binding, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{}}, secretLimit: 100, growth: true}
	for i := range 99 {
		quota.Secrets[fmt.Sprintf("shop/key-%d", i)] = vaultSlot{ID: fmt.Sprintf("%024x", i+1)}
	}
	original := vaultSlot{ID: "1234567890abcdef12345678", CreatedAt: time.Now().UTC()}
	quota.Secrets[path] = original
	n := &forgetFixture{present: true}
	entry, err := platformlife.ForgetReceipt(vaultProjectID, path, original.ID, original.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	row := vaultBindingRecord{Namespace: binding, Phase: vaultReady}
	login := vaultLogin{ID: "111111111111111111111111", Credential: "222222222222222222222222", Name: "demo", Epoch: "initial", Days: 1, Item: original.ID, Path: path, Scope: row}
	saves := 0
	quota.save = func(context.Context, vaultLedger) error {
		saves++
		if saves == 1 {
			return vault.ErrUnavailable
		}
		return nil
	}
	if _, err := quota.admit(ctx, vaultRequest{action: vaultWrite, path: "other"}, time.Now()); err != vault.ErrConflict || !login.matches(row, quota) {
		t.Fatal("fixture is not full or the original login is not bound")
	}
	wrong, err := platformlife.ForgetReceipt(vaultProjectID, "shop/another", original.ID, entry.CreatedTime)
	if err != nil {
		t.Fatal(err)
	}
	if err := quota.applyForget(ctx, n.ForgetItem, "service", wrong); err != vault.ErrIdentity || n.deletes != 0 {
		t.Fatal("receipt with a mismatched path digest reached OpenBao")
	}
	if err := quota.applyForget(ctx, n.ForgetItem, "service", entry); err != vault.ErrUnavailable || len(quota.Secrets) != 100 || n.deletes != 1 {
		t.Fatal("failed save did not retain the slot for retry")
	}
	for range 2 {
		if err := quota.applyForget(ctx, n.ForgetItem, "service", entry); err != nil || len(quota.Secrets) != 99 || login.matches(row, quota) || n.deletes != 1 || saves != 2 {
			t.Fatal("forget did not free exactly one slot and fence the login")
		}
	}
	newSlot, err := quota.admit(ctx, vaultRequest{action: vaultWrite, path: path}, time.Now())
	if err != nil || newSlot.ID == original.ID {
		t.Fatal("the slot was not reusable with a new identity")
	}
	newSlot.Pending, newSlot.CreatedAt = false, time.Now().UTC()
	quota.Secrets[path] = newSlot
	n.present = true
	if err := quota.applyForget(ctx, n.ForgetItem, "service", entry); err != nil || len(quota.Secrets) != 100 || login.matches(row, quota) || !n.present || n.deletes != 1 {
		t.Fatal("replaying a receipt reached the replacement")
	}
}

// The regional pass resumes with the journal entry alone, after a cut either
// before or after the upstream delete.
func TestVaultPendingForgetPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	_, g, owner, _ := runtimeFixture()
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	const path = "shop/db"
	scope := g.row.Namespace
	original := vaultSlot{ID: "1234567890abcdef12345678", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	other := vaultSlot{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", CreatedAt: original.CreatedAt}
	var upstream atomic.Pointer[vaultSlot]
	var deletes atomic.Int32
	rows := map[string]any{
		"sys/namespaces/" + scope.Path: map[string]any{"id": scope.ID, "path": scope.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.ProjectID, "pc_service": scope.ServiceID}},
		"sys/mounts/secret":            map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":           map[string]string{"type": "transit"},
		"secret/config":                map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":          map[string]bool{"disable_upsert": true},
	}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/v1/")
		data := rows[name]
		if name == "secret/metadata/"+path {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
				upstream.Store(nil)
				w.WriteHeader(204)
				return
			}
			if s := upstream.Load(); s != nil {
				data = map[string]any{"current_version": 1, "created_time": s.CreatedAt, "custom_metadata": map[string]string{"pc_item": s.ID}, "versions": map[string]any{"1": map[string]any{"destroyed": false, "deletion_time": ""}}}
			}
		}
		if r.Method != http.MethodGet {
			t.Error("unexpected operation", r.Method, name)
		}
		if data == nil {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"errors":[]}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	h := &Handler{cloud: cloud.NewRepo(db)}
	jobs := &platformlife.VaultJobs{Store: &platformlife.Store{DB: db}}
	h.SetVaultRuntime(jobs) // go through the hook of the regional pass
	h.vaultProvider.login, h.vaultProvider.bindings = revocationGate{g, client}, g
	entry, err := platformlife.ForgetReceipt(scope.ProjectID, path, original.ID, original.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	inventory := db.C("vault_inventory")
	for _, tc := range []struct {
		name             string
		upstream, stored *vaultSlot
		deletes          int32
		slots            int
	}{
		{"cut after the journal record", &original, &original, 1, 1},
		{"cut after the upstream delete", nil, &original, 0, 1},
		{"cut after the slot was freed", nil, nil, 0, 1},
		{"path written anew", &other, &other, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream.Store(tc.upstream)
			deletes.Store(0)
			l := vaultLedger{Binding: scope, Secrets: map[string]vaultSlot{"keep": {ID: "bbbbbbbbbbbbbbbbbbbbbbbb", CreatedAt: original.CreatedAt}}, Keys: map[string]vaultSlot{}}
			if tc.stored != nil {
				l.Secrets[path] = *tc.stored
			}
			if _, err := inventory.DeleteMany(ctx, pgdoc.M{"_id": g.row.ID}); err != nil {
				t.Fatal(err)
			}
			if _, err := inventory.InsertOne(ctx, struct {
				ID string `json:"id"`
				vaultLedger
			}{g.row.ID, l}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := jobs.ForgetItem(ctx, &g.in, g.target.region, entry); err != nil {
					t.Fatal("the region would stay closed", err)
				}
				var after vaultLedger
				if ok, err := inventory.Get(ctx, g.row.ID, &after); err != nil || !ok || len(after.Secrets) != tc.slots || after.Secrets["keep"].ID == "" || deletes.Load() != tc.deletes {
					t.Fatal("slot not freed exactly once", len(after.Secrets), deletes.Load(), err)
				}
			}
			if tc.upstream == &other && upstream.Load() != &other {
				t.Fatal("replacement item was deleted")
			}
		})
	}
	// A busy project must fail the pass, never count as applied.
	if err := db.WithTryAdvisoryLock(ctx, "vault:"+g.row.ID, func(context.Context) error {
		if jobs.ForgetItem(ctx, &g.in, g.target.region, entry) == nil {
			t.Error("a busy project was reported as finished")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wrong := entry
	wrong.ProjectID = vaultRandomID()
	if jobs.ForgetItem(ctx, &g.in, g.target.region, wrong) == nil {
		t.Error("wrong project accepted")
	}
}
