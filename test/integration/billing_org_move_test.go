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

	"github.com/mutex-solutions/proxcloud/internal/cloud"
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
	r := chi.NewRouter()
	method, path, body := http.MethodPut, "/organizations/"+orgID, `{"billing_profile_id":"`+profileID+`"}`
	rc := &httpx.RequestContext{SigV4KeyID: "pk-test"}
	switch via {
	case "admin":
		h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, billing.NewRepo(f.db), nil, nil, nil, nil, "", "test-iss", "test-cid")
		h.SetProjectCloudOps(&admin.ProjectCloudOps{MoveOrganization: f.organizationMove()})
		h.Routes(r)
		path, body = "/admin"+path, `{"billingProfileId":"`+profileID+`"}`
		rc = &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: "test-cid"}
	case "admin-api":
		f.adminAPI().Routes(r)
	case "admin-api create":
		// A new profile for an organization that exists: profileID is the member's sub, the profile is made by the call.
		f.adminAPI().Routes(r)
		method, path = http.MethodPost, "/billing_profiles"
		body = `{"organization_id":"` + orgID + `","members":[{"sub":"` + profileID + `"}],"first_name":"a","last_name":"b","email":"a@b"}`
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), rc))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// organizationMove is the hold and the settlement of an organization's profile change, as the API wires them.
func (f *unratedFixture) organizationMove() func(ctx context.Context, orgID, profileID string, write func(ctx context.Context) error) error {
	orgRepo, billingRepo, users := org.NewRepo(f.db), billing.NewRepo(f.db), user.NewRepo(f.db)
	ph := project.NewHandler(project.NewService(project.NewRepo(f.db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(f.db), slog.Default()), billingRepo, f.cloud,
		externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("dev-key")), nil, nil, "r1")
	ph.SetOrganizationMover(f.driver.MoveOrganization)
	return ph.MoveOrganizationBilling
}

func (f *unratedFixture) adminAPI() *adminapi.Handler {
	h := adminapi.NewHandler(f.db, org.NewRepo(f.db), user.NewRepo(f.db), nil, audit.NewService(audit.NewRepo(f.db), slog.Default()), "", "")
	h.SetOrganizationMove(f.organizationMove())
	return h
}

// The Admin API's POST /billing_profiles with an organization_id re-points that organization at the profile it makes, a NEW
// one. Its projects move with it as on an update: held, charged on the profile left up to the move, or the call refused
// and the new profile taken back out.
func TestNewProfileForAnOrganizationMovesItsProjects(t *testing.T) {
	ctx := context.Background()
	f := newUnratedFixture(t, nil)
	mustInsert(t, f.db, "users", user.User{Sub: "member-sub"})
	a := f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(10, 8, 0))
	p, err := project.NewRepo(f.db).FindByID(ctx, id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.hourly(oct(10, 9, 0), oct(10, 10, 0))
	orgProfile := func() string {
		o, err := org.NewRepo(f.db).FindByID(ctx, p.OrganizationID)
		if err != nil || o == nil {
			t.Fatalf("organization: %v %v", o, err)
		}
		return o.BillingProfileID
	}
	profiles := func() int64 {
		n, err := f.db.C("billingProfile").Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	f.now = oct(10, 10, 20)
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "bucket-1", "projectId": id, "serviceId": "svc-x", "externalId": "b1", "type": cloud.TypeBucket})
	if code, body := f.repointOrganization("admin-api create", p.OrganizationID, "member-sub"); code != http.StatusConflict || !strings.Contains(body, "Project p:") {
		t.Fatalf("a project holding a bucket: %d %s", code, body)
	}
	if orgProfile() != a || profiles() != 1 {
		t.Fatalf("refused, yet the organization is on %s with %d profiles", orgProfile(), profiles())
	}

	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "bucket-1"); err != nil {
		t.Fatal(err)
	}
	if code, body := f.repointOrganization("admin-api create", p.OrganizationID, "member-sub"); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if orgProfile() == a {
		t.Fatal("the organization stayed on the profile it had")
	}
	if p, _ := project.NewRepo(f.db).FindByID(ctx, id); p == nil || p.Status != project.StatusDisabled {
		t.Fatalf("held: %+v", p)
	}
	f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "3")
}

// The hold disables a project that holds nothing billable when its organization moves onto a profile that cannot pay. It
// ran on the profile left until the move, so that profile is charged up to it, as for a project moved on its own: the
// project was ENABLED before the write. What it ran in the hour (a row deleted at 10:10) is billed once, by the profile left.
func TestOrganizationMoveOntoANewProfileChargesTheHeldProject(t *testing.T) {
	for _, via := range []string{"admin", "admin-api"} {
		t.Run(via, func(t *testing.T) {
			ctx := context.Background()
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusNew)
			id := f.project("", project.StatusEnabled, oct(10, 8, 0))
			p, err := project.NewRepo(f.db).FindByID(ctx, id)
			if err != nil || p == nil {
				t.Fatalf("project: %v %v", p, err)
			}
			f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
			f.hourly(oct(10, 9, 0), oct(10, 10, 0))
			f.wantBilled("the organization's profile, two hours", a, oct(10, 0, 0), "2")

			rows, err := f.cloud.FindByProjectAndType(ctx, id, "FLAT_TEST")
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows: %v %v", rows, err)
			}
			if err := f.cloud.DeleteAndArchive(ctx, &rows[0], oct(10, 10, 10)); err != nil {
				t.Fatal(err)
			}
			f.now = oct(10, 10, 20)
			if code, body := f.repointOrganization(via, p.OrganizationID, b); code != http.StatusOK {
				t.Fatalf("re-point the organization: %d %s", code, body)
			}
			if p, _ := project.NewRepo(f.db).FindByID(ctx, id); p == nil || p.Status != project.StatusDisabled {
				t.Fatalf("held: %+v", p)
			}
			f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "3")
			f.hourly(oct(10, 11, 0))
			f.wantBilled("the profile left, nothing more", a, oct(10, 0, 0), "3")
		})
	}
}
