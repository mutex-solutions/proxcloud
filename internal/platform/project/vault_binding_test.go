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
	live   vault.Binding
	posts  int
	rows   int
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
	if next.Phase == vaultReady {
		f.rows++
	}
	return nil
}
func (f *vaultBindingFixture) reconcile(_ context.Context, i vault.Intent) (vault.Binding, error) {
	if f.row.Namespace.Intent != i || f.row.Phase != vaultCreating {
		return vault.Binding{}, vault.ErrIdentity
	}
	if err := f.step("lookup"); err != nil {
		return vault.Binding{}, err
	}
	if f.live.ID != "" {
		return f.live, nil
	}
	if err := f.step("create"); err != nil {
		return vault.Binding{}, err
	}
	f.posts++
	f.live = vault.Binding{Intent: i, ID: "namespace"}
	if err := f.step("ack"); err != nil {
		return f.live, err
	}
	return f.live, nil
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
	if _, err := resolve(true); err != vault.ErrUnavailable || !slices.Equal(f.events, []string{"load", "intent", "lookup", "create", "ack", vaultConfiguring, "prepare"}) {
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

func TestVaultBindingResumesInterruptedEnable(t *testing.T) {
	target := vaultTarget{vaultProjectID, "vault", "pve", "az1", "pi-aabbccdd"}
	owner := vaultOwner{"org", target.installation, target.location, target.region, "cluster", "seal"}
	for _, fail := range []string{"load", "intent", "create", "lost response", "ack", vaultConfiguring, "prepare", "verify", vaultReady} {
		t.Run(fail, func(t *testing.T) {
			f := &vaultBindingFixture{fail: fail}
			if fail == "lost response" {
				f.fail = "create"
			}
			resolve := func(enable bool) (vault.Binding, error) {
				return resolveVaultBinding(t.Context(), f, f, target, owner, enable)
			}
			if _, err := resolve(true); err != vault.ErrUnavailable || f.rows != 0 {
				t.Fatalf("failed setup published inventory: %v", err)
			}
			prior := f.row
			if fail == "load" || fail == "intent" {
				if prior.ID != "" || f.posts != 0 || slices.Contains(f.events, "lookup") {
					t.Fatal("contacted backend without durable intent")
				}
				return
			}
			if fail == "ack" && (prior.Phase != vaultConfiguring || prior.Namespace != f.live || slices.Contains(f.events, "prepare")) {
				t.Fatal("failed readback did not pin the acknowledgement and stop setup")
			}
			if fail == "lost response" {
				f.posts++
				f.live = vault.Binding{Intent: prior.Namespace.Intent, ID: "namespace"}
			}
			if _, err := resolve(false); err != vault.ErrConflict || f.row != prior {
				t.Fatal("read changed pending setup")
			}
			f.fail = "lookup"
			if prior.Phase == vaultCreating {
				if _, err := resolve(true); err != vault.ErrUnavailable || f.row != prior || f.rows != 0 {
					t.Fatal("uncertain lookup advanced pending setup")
				}
			}
			f.fail = ""
			b, err := resolve(true)
			if err != nil || b != f.live || b.Intent != prior.Namespace.Intent || f.row.Phase != vaultReady || f.posts != 1 || f.rows != 1 {
				t.Fatalf("retry did not finish the original generation exactly once: %v %v", err, f.events)
			}
		})
	}
}
