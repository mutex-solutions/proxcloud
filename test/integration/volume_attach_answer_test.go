//go:build integration

package integration

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A volume's attach and a volume created on a server name the server in the request: the row's id, or the VM number.
// A server the project cannot use gets one answer, whether another project has it or nobody does
// (docs/cloud-integration.md, "Volumes"). A server of the project that cannot take the volume keeps its own answer,
// and one that can takes it.
func TestAttachAnswersTheSameForAServerOutsideTheProject(t *testing.T) {
	ctx := context.Background()
	const sub = "owner-sub"
	const vol = "local-zfs:vm-101-disk-1"

	db := freshPG(t)
	orgRepo, billingRepo, users, repo := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), cloud.NewRepo(db)
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(db), slog.Default()), billingRepo, repo, esSvc, nil, nil, "r")
	// Server 103 has a disk in every slot a volume can take.
	full := map[string]string{"scsi0": "local-zfs:vm-103-disk-0,size=10G"}
	for i := 1; i < 30; i++ {
		full["scsi"+strconv.Itoa(i)] = fmt.Sprintf("local-zfs:vm-103-disk-%d,size=1G", i)
	}
	f := &rowsPVE{foreign: 900}
	ps := f.service(t)
	f.set(map[int]map[string]string{
		101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": vol + ",size=5G"},
		102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
		103: full,
	})
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil })
	router := chi.NewRouter()
	h.Routes(router)
	for coll, doc := range map[string]pgdoc.M{
		"users":                {"sub": sub, "email": "o@example.org"},
		"organization":         {"_id": "o1", "name": "o"},
		"organization_members": {"organizationId": "o1", "sub": sub, "roles": []string{"OWNER"}},
		"externalService": {"_id": "svc", "name": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "proxmox", "storageProfiles": pgdoc.M{"standard": pgdoc.M{"storages": pgdoc.M{"pve1": "local-zfs"}}}}},
		"project": {"_id": "p1", "name": "p", "status": project.StatusEnabled, "organizationId": "o1",
			"memberships": []pgdoc.M{{"sub": sub, "role": project.RoleOwner}},
			"services":    []any{pgdoc.M{"serviceId": "svc", "provider": "proxmox", "region": "r", "pool": "pc-p1"}}},
	} {
		mustInsert(t, db, coll, doc)
	}
	h.ReconcileVolumeRows(ctx, ps, &externalservice.ExternalService{ID: "svc"}, &project.Project{ID: "p1"})
	volRow, err := repo.FindByServiceIDAndExternalID(ctx, "svc", vol)
	if err != nil || volRow == nil {
		t.Fatalf("the volume's row: %+v, %v", volRow, err)
	}
	server := func(projectID, vmid string) string {
		t.Helper()
		row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: projectID, Region: "r", Type: cloud.TypeServer,
			ExternalID: vmid, Data: map[string]any{"server": map[string]any{"name": "srv" + vmid}}})
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	own, foreign := server("p1", "102"), server("p2", "900")
	// post answers the status and the body of a request of the project's owner; serverID fills the body's %s.
	post := func(path, body, serverID string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(body, serverID)))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	const action, attach = "/project/p1/cloud/%s/action", `{"action":"ATTACH","data":{"serverId":"%s"}}`

	const notFound = `{"errors":{"code":404,"message":"Server not found"}}`
	for _, rq := range []struct{ name, path, body string }{
		{"attach", fmt.Sprintf(action, volRow.ID), attach},
		{"create on a server", "/project/p1/cloud", `{"type":"VOLUME","data":{"sizeGiB":1,"serverId":"%s"}}`},
	} {
		for _, tt := range []struct{ name, serverID string }{
			{"another project's server, by its VM number", "900"},
			{"another project's server, by its row", foreign},
			{"a VM number that is not there", "999"},
			{"a row that is not there", "no-such-server"},
		} {
			t.Run(rq.name+": "+tt.name, func(t *testing.T) {
				if code, body := post(rq.path, rq.body, tt.serverID); code != http.StatusNotFound || body != notFound {
					t.Fatalf("answer = %d %s, want 404 %s", code, body, notFound)
				}
			})
		}
	}
	t.Run("attach: a server of the project with no free slot keeps its answer", func(t *testing.T) {
		if code, body := post(fmt.Sprintf(action, volRow.ID), attach, "103"); code != http.StatusConflict || !strings.Contains(body, "has no free disk slot") {
			t.Fatalf("answer = %d %s, want 409 and that the server has no free disk slot", code, body)
		}
	})
	// Last: the refusals above left the volume where it was, and free to move.
	t.Run("attach: a server of the project takes the volume", func(t *testing.T) {
		if code, body := post(fmt.Sprintf(action, volRow.ID), attach, own); code != http.StatusOK {
			t.Fatalf("answer = %d %s, want 200", code, body)
		}
		const moved = "local-zfs:vm-102-disk-1"
		if row, err := repo.FindByID(ctx, volRow.ID); err != nil || row == nil || row.ExternalID != moved {
			t.Fatalf("the volume's row: %+v, %v, want it on %s", row, err, moved)
		}
	})
}
