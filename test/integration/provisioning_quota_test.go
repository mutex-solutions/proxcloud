//go:build integration

package integration

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// Creates that arrive together count each other: the operator's limit holds for organizations and for projects.
func TestProvisioningQuotaHoldsForCreatesTogether(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	limit := pgdoc.M{"enabled": true, "limit": 1}
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"defaultConfiguration": true,
		"organizationProvisioningQuota": limit, "projectProvisioningQuota": limit})
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})

	ten := func(what, refusal string, create func() error) {
		t.Helper()
		var created atomic.Int32
		var fns []func()
		for range 10 {
			fns = append(fns, func() {
				if err := create(); err == nil {
					created.Add(1)
				} else if !strings.Contains(err.Error(), refusal) {
					t.Errorf("%s: %v", what, err)
				}
			})
		}
		together(fns...)
		if n := created.Load(); n != 1 {
			t.Errorf("%d %s created, the limit is 1", n, what)
		}
	}

	orgs := org.NewService(f.orgs, f.billing, platformconfig.NewRepo(f.db))
	for _, sub := range []string{"ada", "bob", "cyd"} {
		f.person(sub)
		ten("organizations of "+sub, "Your organizations limit has been reached", func() error {
			_, err := orgs.CreateOrganization(ctx, &user.User{Sub: sub}, "acme", "")
			return err
		})
		if ms, err := f.orgs.MembersForSub(ctx, sub); err != nil || len(ms) != 1 {
			t.Errorf("%s owns %d organizations (%v)", sub, len(ms), err)
		}
		if can, err := orgs.CanCreateOrganization(ctx, sub); can || err != nil {
			t.Errorf("%s may create another: %v (%v)", sub, can, err)
		}
	}
	if n, err := f.db.C("organization").Count(ctx, nil); err != nil || n != 3 {
		t.Errorf("%d organizations stored (%v), want 3", n, err)
	}

	for _, name := range []string{"o1", "o2", "o3"} {
		id := f.org(name, map[string]string{"owner": rbac.RoleOwner})
		ten("projects of "+name, "Your projects limit has been reached", func() error {
			_, err := f.projSvc.CreateProject(ctx, "owner", "p", id, nil)
			return err
		})
	}
}

// A fraction that an older version stored still holds: at most 2.5 are two.
func TestAStoredFractionOfAQuotaHolds(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	limit := pgdoc.M{"enabled": true, "limit": 2.5}
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"defaultConfiguration": true,
		"organizationProvisioningQuota": limit, "projectProvisioningQuota": limit})
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})
	orgs := org.NewService(f.orgs, f.billing, platformconfig.NewRepo(f.db))
	f.person("ada")
	id := f.org("o1", map[string]string{"owner": rbac.RoleOwner})
	for what, create := range map[string]func() error{
		"organizations": func() error {
			_, err := orgs.CreateOrganization(ctx, &user.User{Sub: "ada"}, "acme", "")
			return err
		},
		"projects": func() error {
			_, err := f.projSvc.CreateProject(ctx, "owner", "p", id, nil)
			return err
		},
	} {
		for n := range 3 {
			err := create()
			if n < 2 && err != nil || n == 2 && (err == nil || !strings.Contains(err.Error(), "limit has been reached")) {
				t.Errorf("%s, number %d: %v", what, n+1, err)
			}
		}
	}
}
