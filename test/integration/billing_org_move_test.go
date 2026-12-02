//go:build integration

package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// H2 for an organization. A project with no profile of its own pays with its organization's, so an operator who re-points
// the organization's billingProfileId at 10:20 moves it. That write went around the charge job: the profile left was never
// charged the hour in progress, and the one joined opened each item at the resource's creation and billed hours 8 and 9 again.
// Both operator surfaces write the field.
func TestOrganizationProfileChangeSettlesItsProjects(t *testing.T) {
	for _, via := range []string{"admin", "admin-api"} {
		t.Run(via, func(t *testing.T) {
			ctx := context.Background()
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project("", project.StatusEnabled, oct(10, 8, 0))
			p, err := project.NewRepo(f.db).FindByID(ctx, id)
			if err != nil || p == nil {
				t.Fatalf("project: %v %v", p, err)
			}
			f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
			// A project on its own profile stays where it is.
			own := f.project(a, project.StatusEnabled, oct(10, 8, 0))
			f.set("project", own, pgdoc.M{"organizationId": p.OrganizationID})
			f.hourly(oct(10, 9, 0), oct(10, 10, 0))
			f.wantBilled("the organization's profile, two hours of two projects", a, oct(10, 0, 0), "4")

			f.now = oct(10, 10, 20)
			if code, body := f.repointOrganization(via, p.OrganizationID, b); code != http.StatusOK {
				t.Fatalf("re-point the organization: %d %s", code, body)
			}
			f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "5")
			f.wantBilled("the profile joined, at the move", b, oct(10, 0, 0), "0")

			f.hourly(oct(10, 11, 0))
			f.wantBilled("the profile joined, the hour of the move", b, oct(10, 0, 0), "0") // was 3: hours 8, 9 and 10 again
			f.wantBilled("the profile left, the hour of the move and the project on its own profile", a, oct(10, 0, 0), "6")
			f.hourly(oct(10, 12, 0))
			f.wantBilled("the profile joined, its first whole hour", b, oct(10, 0, 0), "1")
			f.wantBilled("the profile left, its own project only", a, oct(10, 0, 0), "7")
		})
	}
}

// repointOrganization sets the organization's billingProfileId through one operator surface, as the API wires it.
func (f *unratedFixture) repointOrganization(via, orgID, profileID string) (int, string) {
	f.t.Helper()
	orgRepo, billingRepo, users := org.NewRepo(f.db), billing.NewRepo(f.db), user.NewRepo(f.db)
	auditSvc := audit.NewService(audit.NewRepo(f.db), slog.Default())
	ph := project.NewHandler(project.NewService(project.NewRepo(f.db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, auditSvc, billingRepo, f.cloud,
		externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("dev-key")), nil, nil, "r1")
	ph.SetOrganizationMover(f.driver.MoveOrganization)
	r := chi.NewRouter()
	path, body := "/organizations/"+orgID, `{"billing_profile_id":"`+profileID+`"}`
	rc := &httpx.RequestContext{SigV4KeyID: "pk-test"}
	if via == "admin" {
		h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, billingRepo, nil, nil, nil, nil, "", "test-iss", "test-cid")
		h.SetProjectCloudOps(&admin.ProjectCloudOps{MoveOrganization: ph.MoveOrganizationBilling})
		h.Routes(r)
		path, body = "/admin"+path, `{"billingProfileId":"`+profileID+`"}`
		rc = &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: "test-cid"}
	} else {
		h := adminapi.NewHandler(f.db, orgRepo, users, nil, auditSvc, "", "")
		h.SetOrganizationMove(ph.MoveOrganizationBilling)
		h.Routes(r)
	}
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), rc))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}
