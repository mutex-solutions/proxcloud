//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

func TestProjectCostOutstandingAmount(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	orgID := f.org("Example", map[string]string{"owner": rbac.RoleOwner})
	if _, err := f.orgs.InsertRole(ctx, &org.Role{
		OrganizationID: orgID, Name: "READER", Permissions: []string{rbac.ProjectCloudResourceRead},
	}); err != nil {
		t.Fatal(err)
	}
	f.person("reader")
	if _, err := f.orgs.AddMember(ctx, orgID, "reader", "READER"); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"clear", "owes", "unreadable"} {
		mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": profile, "currency": "USD"})
	}
	mustInsert(t, f.db, "bill", pgdoc.M{"billingProfileId": "owes", "status": "SENT", "items": []pgdoc.M{{"netAmount": 50}}})
	mustInsert(t, f.db, "bill", pgdoc.M{"billingProfileId": "unreadable", "status": "SENT", "items": "not a list"})

	for _, tc := range []struct {
		name, sub, profile, want string
	}{
		{name: "no billing profile", sub: "owner", want: "0"},
		{name: "zero due", sub: "owner", profile: "clear", want: "0"},
		{name: "amount due", sub: "owner", profile: "owes", want: "50"},
		{name: "without billing profile read", sub: "reader", profile: "owes"},
		{name: "bill read error", sub: "owner", profile: "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := f.projects.Insert(ctx, &project.Project{
				Name: tc.name, Status: project.StatusEnabled, OrganizationID: orgID, BillingProfileID: tc.profile,
				Memberships: []project.Membership{{Sub: tc.sub, Role: project.RoleMember}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			if tc.profile == "unreadable" {
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
			}

			status, body := f.do(tc.sub, http.MethodGet, "/project/"+p.ID+"/cost-info", "")
			if status != http.StatusOK {
				t.Fatalf("GET cost-info: %d %s", status, body)
			}
			var reply struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(body), &reply); err != nil || reply.Data == nil {
				t.Fatalf("missing cost-info data: %s (%v)", body, err)
			}
			if got := string(reply.Data["dueAmount"]); got != tc.want {
				t.Errorf("dueAmount = %q, want %q (empty means omitted)", got, tc.want)
			}
			if tc.profile == "unreadable" {
				for _, part := range []string{"level=WARN", "read outstanding amount", "project=" + p.ID, "cannot unmarshal"} {
					if !strings.Contains(logs.String(), part) {
						t.Errorf("log missing %q: %s", part, &logs)
					}
				}
			}
		})
	}
}
