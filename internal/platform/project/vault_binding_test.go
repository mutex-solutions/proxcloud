package project

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type vaultBindingFixture struct {
	row    vaultBindingRecord
	events []string
	fail   string
}

func (f *vaultBindingFixture) step(name string) error {
	f.events = append(f.events, name)
	if f.fail == name {
		return errors.New("private upstream details")
	}
	return nil
}
func (f *vaultBindingFixture) load(context.Context, string) (vaultBindingRecord, bool, error) {
	return f.row, f.row.ID != "", f.step("load")
}
func (f *vaultBindingFixture) insertIntent(_ context.Context, row vaultBindingRecord) error {
	if err := f.step("intent"); err != nil {
		return err
	}
	if f.row.ID != "" || row.Phase != vaultCreating || row.Namespace.ID != "" {
		return vault.ErrConflict
	}
	f.row = row
	return nil
}
func (f *vaultBindingFixture) advance(_ context.Context, old, next vaultBindingRecord) error {
	if err := f.step(next.Phase); err != nil {
		return err
	}
	if old != f.row {
		return vault.ErrConflict
	}
	f.row = next
	return nil
}
func (f *vaultBindingFixture) create(_ context.Context, i vault.Intent) (vault.Binding, error) {
	if f.row.Namespace.Intent != i || f.row.Phase != vaultCreating {
		return vault.Binding{}, vault.ErrIdentity
	}
	return vault.Binding{Intent: i, ID: "namespace"}, f.step("create")
}
func (f *vaultBindingFixture) prepare(_ context.Context, b vault.Binding) error {
	if f.row.Namespace != b || f.row.Phase != vaultConfiguring {
		return vault.ErrIdentity
	}
	return f.step("prepare")
}
func (f *vaultBindingFixture) verify(_ context.Context, b vault.Binding) error {
	if f.row.Namespace != b {
		return vault.ErrIdentity
	}
	return f.step("verify")
}
func TestVaultBindingResumeAndReadOnlyRecheck(t *testing.T) {
	target := vaultTarget{vaultProjectID, "vault", "pve", "az1", "pi-aabbccdd"}
	owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
	f := new(vaultBindingFixture)
	resolve := func(enable bool) (vault.Binding, error) {
		return resolveVaultBinding(t.Context(), f, f, target, owner, enable)
	}
	if _, err := resolve(false); err != vault.ErrNotFound || !slices.Equal(f.events, []string{"load"}) {
		t.Fatal("read provisioned implicitly")
	}
	f.events = nil
	f.fail = "prepare"
	if _, err := resolve(true); err != vault.ErrUnavailable || !slices.Equal(f.events, []string{"load", "intent", "create", vaultConfiguring, "prepare"}) {
		t.Fatal("missing checkpoint before setup", f.events)
	}
	pending := f.row
	if _, err := resolve(false); err != vault.ErrConflict {
		t.Fatal("unready binding served")
	}
	f.events = nil
	f.fail = ""
	b, err := resolve(true)
	if err != nil || b != pending.Namespace || !slices.Equal(f.events, []string{"load", "prepare", "verify", vaultReady}) {
		t.Fatal("did not resume same identity", f.events)
	}
	encoded, id, err := pgdoc.Marshal(f.row)
	var row vaultBindingRecord
	if err != nil || id != vaultProjectID+":vault" || pgdoc.Unmarshal(encoded, id, &row) != nil || row != f.row {
		t.Fatal("binding cannot round-trip")
	}
	for _, enable := range []bool{true, false} {
		f.events = nil
		if got, err := resolve(enable); err != nil || got != b || !slices.Equal(f.events, []string{"load", "verify"}) {
			t.Fatal("reconfigured ready namespace")
		}
	}
	f.fail = "verify"
	if _, err := resolve(true); err != vault.ErrUnavailable {
		t.Fatal("engine drift ignored")
	}
	f.fail = ""
	for _, change := range []func(*vaultBindingRecord){
		func(r *vaultBindingRecord) { r.Owner.Organization = "other" }, func(r *vaultBindingRecord) { r.Owner.Cluster = "other" }, func(r *vaultBindingRecord) { r.Owner.Seal = "other" }, func(r *vaultBindingRecord) { r.Owner.Region = "other" }, func(r *vaultBindingRecord) { r.Owner.Location = "other" }, func(r *vaultBindingRecord) { r.Owner.Installation = "other" }, func(r *vaultBindingRecord) { r.Namespace.Path = "other" }, func(r *vaultBindingRecord) { r.Namespace.ID = "root" }, func(r *vaultBindingRecord) { r.Phase = "removed" },
	} {
		f.row = row
		change(&f.row)
		f.events = nil
		if _, err := resolve(true); err != vault.ErrIdentity || !slices.Equal(f.events, []string{"load"}) {
			t.Fatal("foreign identity adopted")
		}
	}
}
func TestVaultBindingRejectsIncompleteOwnershipBeforeLookup(t *testing.T) {
	for _, field := range []string{"org", "region", "location", "installation", "seal", "cluster"} {
		t.Run(field, func(t *testing.T) {
			target := vaultTarget{vaultProjectID, "vault", "pve", "az1", "pi-aabbccdd"}
			owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
			switch field {
			case "org":
				owner.Organization = ""
			case "region":
				owner.Region, target.region = "", ""
			case "location":
				owner.Location, target.location = "", ""
			case "installation":
				owner.Installation, target.installation = "", ""
			case "seal":
				owner.Seal = ""
			case "cluster":
				owner.Cluster = ""
			}
			for _, enable := range []bool{false, true} {
				f := new(vaultBindingFixture)
				if _, err := resolveVaultBinding(t.Context(), f, f, target, owner, enable); err != vault.ErrIdentity || len(f.events) != 0 {
					t.Fatalf("incomplete scope reached storage: enable=%v err=%v events=%v", enable, err, f.events)
				}
			}
		})
	}
}

func TestVaultBindingDoesNotRetryAmbiguousCreate(t *testing.T) {
	target := vaultTarget{vaultProjectID, "vault", "pve", "az1", "pi-aabbccdd"}
	owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
	for _, fail := range []string{"load", "intent", "create", vaultConfiguring, "verify", vaultReady} {
		f := &vaultBindingFixture{fail: fail}
		if _, err := resolveVaultBinding(t.Context(), f, f, target, owner, true); err != vault.ErrUnavailable || f.row.Phase == vaultReady {
			t.Errorf("%s: published or unsanitized", fail)
		}
		if fail == "load" || fail == "intent" {
			if slices.Contains(f.events, "create") {
				t.Fatal("dispatched without durable intent")
			}
			continue
		}
		if fail == "create" || fail == vaultConfiguring {
			prior := f.row
			f.fail = ""
			f.events = nil
			if _, err := resolveVaultBinding(t.Context(), f, f, target, owner, true); err != vault.ErrIdentity || prior != f.row || !slices.Equal(f.events, []string{"load"}) {
				t.Fatal("ambiguous create retried")
			}
		}
	}
}
