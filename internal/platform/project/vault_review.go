package project

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// vaultReviewView is what a Vault administrator checks before a restored project
// opens: names and versions, never a value. Digest covers all of it, the exact
// binding of this recovery case and every membership, so that a confirmation is
// only for what was shown.
type vaultReviewView struct {
	// Usable: the restored namespace is this project's and complete. Otherwise
	// the project stays closed, and only a removal ends that.
	Usable bool `json:"usable"`
	vaultDifference
	Members []vaultReviewMember `json:"members"`
	Logins  []string            `json:"endedLogins"`
	Digest  string              `json:"digest"`
}

type vaultReviewMember struct {
	ID    string `json:"id"` // of the membership, which is new when a person is added again
	Name  string `json:"name"`
	Read  bool   `json:"canRead"`
	Write bool   `json:"canWrite"`
	Admin bool   `json:"canAdmin"`
}

type vaultVersionChange struct {
	Name     string `json:"name"`
	Recorded uint64 `json:"recorded"`
	Restored uint64 `json:"restored"`
}

// A name can be lost and unknown at once: the item under it is another one.
type vaultDifference struct {
	LostSecrets    []string             `json:"lostSecrets"`
	ChangedSecrets []vaultVersionChange `json:"changedSecrets"`
	UnknownSecrets []string             `json:"unknownSecrets"`
	LostKeys       []string             `json:"lostKeys"`
	ChangedKeys    []vaultVersionChange `json:"changedKeys"`
	UnknownKeys    []string             `json:"unknownKeys"`
}

func (d vaultDifference) empty() bool {
	return len(d.LostSecrets)+len(d.ChangedSecrets)+len(d.UnknownSecrets)+len(d.LostKeys)+len(d.ChangedKeys)+len(d.UnknownKeys) == 0
}

// restoredItems reads what the namespace holds, metadata only. An item without a
// valid identity is there, but matches nothing.
func restoredItems(ctx context.Context, ns vaultRestored, service string) (map[string]vault.History, map[string]uint64, error) {
	paths, names, err := ns.Inventory(ctx, service)
	if err != nil {
		return nil, nil, err
	}
	items, keys := map[string]vault.History{}, map[string]uint64{}
	for _, path := range paths {
		if items[path], err = ns.History(ctx, service, path); err != nil && err != vault.ErrIdentity {
			return nil, nil, err
		}
	}
	for _, name := range names {
		k, err := ns.Key(ctx, service, name)
		if err != nil && err != vault.ErrConfiguration {
			return nil, nil, err
		}
		keys[name] = k.Latest
	}
	return items, keys, nil
}

// reconcile compares the ledger with a restored namespace, and returns the
// ledger that describes the namespace. An item that the portal does not know is
// only listed there: every operation needs a slot, and it has none.
func (l vaultLedger) reconcile(items map[string]vault.History, keys map[string]uint64) (vaultLedger, vaultDifference) {
	next := l
	next.Secrets, next.Keys, next.QuarantinedSecrets, next.QuarantinedKeys = map[string]vaultSlot{}, map[string]vaultSlot{}, nil, nil
	d := vaultDifference{[]string{}, []vaultVersionChange{}, []string{}, []string{}, []vaultVersionChange{}, []string{}}
	for _, path := range slices.Sorted(maps.Keys(l.Secrets)) {
		slot, h := l.Secrets[path], items[path]
		if h.ItemID != slot.ID || !slot.CreatedAt.IsZero() && !h.CreatedAt.Equal(slot.CreatedAt) {
			d.LostSecrets = append(d.LostSecrets, path)
			continue
		}
		if h.Current != slot.Version {
			d.ChangedSecrets = append(d.ChangedSecrets, vaultVersionChange{path, slot.Version, h.Current})
		}
		next.Secrets[path] = vaultSlot{ID: slot.ID, CreatedAt: h.CreatedAt.UTC(), Version: h.Current}
	}
	for _, name := range slices.Sorted(maps.Keys(l.Keys)) {
		slot, version := l.Keys[name], keys[name]
		if version == 0 {
			d.LostKeys = append(d.LostKeys, name)
			continue
		}
		if version != slot.Version {
			d.ChangedKeys = append(d.ChangedKeys, vaultVersionChange{name, slot.Version, version})
		}
		next.Keys[name] = vaultSlot{ID: slot.ID, CreatedAt: slot.CreatedAt, RotatedAt: slot.RotatedAt, Version: version}
	}
	next.QuarantinedSecrets = quarantine(items, next.Secrets, l.QuarantinedSecrets, &d.UnknownSecrets, &d.LostSecrets)
	next.QuarantinedKeys = quarantine(keys, next.Keys, l.QuarantinedKeys, &d.UnknownKeys, &d.LostKeys)
	return next, d
}

// quarantine returns the found names without a slot, and reports what is new or
// gone since the last list of them.
func quarantine[T any](found map[string]T, slots map[string]vaultSlot, before []string, unknown, lost *[]string) (names []string) {
	for _, name := range slices.Sorted(maps.Keys(found)) {
		if _, known := slots[name]; known {
			continue
		}
		names = append(names, name)
		if !slices.Contains(before, name) {
			*unknown = append(*unknown, name)
		}
	}
	for _, name := range before {
		if _, ok := found[name]; !ok {
			*lost = append(*lost, name)
		}
	}
	return names
}

// passing errors say nothing about the namespace that was asked for.
func vaultPassing(err error) bool {
	return errors.Is(err, vault.ErrUnavailable) || err == vault.ErrDenied || err == vault.ErrRateLimited
}

// review shows the difference that a restore left in one project, or ends the
// review that was shown. The project and site locks are held.
func (v *vaultProvider) review(ctx context.Context, in *platformlife.Installation, row vaultBindingRecord, q vaultRequest) (vaultAnswer, error) {
	l, err := v.quota(ctx, row.ID, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
	if err != nil || q.readMembers == nil {
		return nil, vault.ErrUnavailable
	}
	next, view := l.vaultLedger, vaultReviewView{Logins: []string{}}
	if view.Members, err = q.readMembers(ctx); err != nil {
		return nil, err
	}
	var logins []vaultLogin
	if err := v.db.C(vaultLoginTable).Find(ctx, pgdoc.M{"scope.id": row.ID, "state": pgdoc.M{"$ne": loginRevoked}}, &logins); err != nil {
		return nil, vault.ErrUnavailable
	}
	for _, login := range logins {
		view.Logins = append(view.Logins, login.Name)
	}
	slices.Sort(view.Logins)
	view.Logins = slices.Compact(view.Logins)
	if err := v.login.WithVaultProvisioner(ctx, in, func(c *vault.Client, service string) error {
		setup := &vaultSetup{client: c, token: service}
		err := setup.verify(ctx, row.Namespace)
		var items map[string]vault.History
		var keys map[string]uint64
		if err == nil {
			items, keys, err = restoredItems(ctx, setup.ns, service)
		}
		if vaultPassing(err) || ctx.Err() != nil {
			return vault.ErrUnavailable
		}
		next, view.vaultDifference = l.reconcile(items, keys)
		view.Usable = err == nil && next.valid(row.Namespace)
		return nil
	}); err != nil {
		return nil, vault.ErrUnavailable
	}
	shown, err := json.Marshal([]any{row, next, view})
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	sum := sha256.Sum256(shown)
	view.Digest = hex.EncodeToString(sum[:])
	if q.action == vaultReviewShow {
		return func() any { return view }, nil
	}
	if !view.Usable || q.digest != view.Digest {
		return nil, vault.ErrConflict
	}
	// The logins stay blocked. Their cleanup, which waited for this, frees the names.
	ready := row
	ready.Phase = vaultReady
	if err := v.db.WithTx(ctx, func(tx context.Context) error {
		if err := v.swapBinding(tx, row, ready); err != nil {
			return err
		}
		return l.save(tx, next)
	}); err != nil {
		return nil, err
	}
	return func() any { return map[string]string{"state": vaultReady} }, nil
}

// vaultMembers calls visit for each member of the project's organization, with
// the rights that hold now.
// ponytail: two reads for each member of the organization; read the custom
// roles once if this is slow for a large organization.
func (h *Handler) vaultMembers(ctx context.Context, p *Project, visit func(id, sub string, f rbac.Facts) error) error {
	members, err := h.svc.orgRepo.Members(ctx, p.OrganizationID)
	if err != nil {
		return vault.ErrUnavailable
	}
	for _, m := range members {
		if m.Sub == "" {
			continue
		}
		f, err := h.policy.facts(ctx, m.Sub, p)
		if err != nil {
			return vault.ErrUnavailable
		}
		if !f.OrgMember {
			continue
		}
		if err := visit(m.ID, m.Sub, f); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) vaultReviewMembers(ctx context.Context, p *Project) ([]vaultReviewMember, error) {
	out := []vaultReviewMember{}
	err := h.vaultMembers(ctx, p, func(id, sub string, f rbac.Facts) error {
		can := func(key string) bool { d := rbac.Decide(f, key); return d.Visible && d.Allowed }
		m := vaultReviewMember{ID: id, Name: sub, Read: can(rbac.VaultRead), Write: can(rbac.VaultWrite), Admin: can(rbac.VaultAdmin)}
		if !m.Read && !m.Write && !m.Admin {
			return nil
		}
		u, err := h.users.FindBySub(ctx, sub)
		if err != nil {
			return vault.ErrUnavailable
		}
		if u != nil {
			m.Name = cmp.Or(u.Email, sub)
		}
		out = append(out, m)
		return nil
	})
	slices.SortFunc(out, func(a, b vaultReviewMember) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out, err
}

// release takes one quarantined item into the project again, after an
// administrator has named it. From then on it is like any other item.
func (l *vaultQuota) release(ctx context.Context, ns vaultItemMetadata, service string, q vaultRequest, a *vaultAudit) (vaultAnswer, error) {
	next, slot := l.vaultLedger, vaultSlot{}
	slots, held, name := &next.Secrets, &next.QuarantinedSecrets, q.path
	if q.key != "" {
		slots, held, name = &next.Keys, &next.QuarantinedKeys, q.key
	}
	if !slices.Contains(*held, name) {
		return nil, vault.ErrNotFound
	}
	if q.key != "" {
		k, err := ns.Key(ctx, service, name)
		if err != nil {
			return nil, err
		}
		slot = vaultSlot{ID: pgdoc.NewID(), Version: k.Latest}
	} else {
		h, err := ns.History(ctx, service, name)
		if err != nil {
			return nil, err
		}
		if h.ItemID == "" && !h.HasOtherMetadata { // the write was cut off before its stamp
			h.ItemID = pgdoc.NewID()
			if err := ns.StampItem(ctx, service, name, h.ItemID); err != nil {
				return nil, err
			}
		}
		slot = vaultSlot{ID: h.ItemID, CreatedAt: h.CreatedAt.UTC(), Version: h.Current}
	}
	*slots = maps.Clone(*slots)
	(*slots)[name] = slot
	*held = slices.DeleteFunc(slices.Clone(*held), func(s string) bool { return s == name })
	if !next.valid(l.Binding) {
		return nil, vault.ErrIdentity
	}
	if err := l.save(ctx, next); err != nil {
		return nil, err
	}
	l.vaultLedger = next
	a.item, a.version = slot.ID, slot.Version
	return func() any { return map[string]uint64{"version": slot.Version} }, nil
}
