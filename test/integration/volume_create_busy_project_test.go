//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Other people make and rename servers in a project while a volume is made in it. The disk is there, so the answer has
// its id and its name, the same Idempotency-Key finds the same volume, and the volume can be worked with at once. Before,
// one server that the cluster list still showed under another name, or that was locked, kept the new disk without a row:
// 200 without an id, and the name was lost.
func TestVolumeCreateWhileAnotherServerChanges(t *testing.T) {
	ctx := context.Background()
	const lagging = "pc-build-1764554400-0123456789ab"
	for state, change := range map[string]func(f *rowsPVE, on bool){
		"renamed": func(f *rowsPVE, on bool) {
			if f.listName = nil; on {
				f.listName = map[int]string{102: lagging}
			}
		},
		"locked": func(f *rowsPVE, on bool) {
			if delete(f.vms[102], "lock"); on {
				f.vms[102]["lock"] = "clone"
			}
		},
	} {
		for _, server := range []string{"101", ""} {
			t.Run(state+"/server="+server, func(t *testing.T) {
				f := &rowsPVE{}
				repo, ids, act := rowsSite(t, f, map[int]map[string]string{
					101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G"},
					102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
					200: {"tags": "pc-holder;proxcloud"},
				})
				f.h.SetIdempotency(repo.DB().C("cloudIdempotency"), "a-fixture-key")
				router := chi.NewRouter()
				f.h.Routes(router)
				set := func(on bool) {
					f.mu.Lock()
					defer f.mu.Unlock()
					change(f, on)
				}
				set(true)
				create := func() (string, *httptest.ResponseRecorder) {
					t.Helper()
					body := `{"type":"VOLUME","data":{"name":"my data","sizeGiB":5,"serverId":"` + ids[server] + `"}}`
					req := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(body))
					req.Header.Set(project.IdempotencyKeyHeader, "one")
					req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
					w := httptest.NewRecorder()
					router.ServeHTTP(w, req)
					var answer struct{ Data cloud.CloudResource }
					_ = json.Unmarshal(w.Body.Bytes(), &answer)
					vol, _ := answer.Data.Data["volume"].(map[string]any)
					if w.Code != http.StatusOK || answer.Data.ID == "" || vol["name"] != "my data" {
						t.Fatalf("create: %d %s", w.Code, w.Body)
					}
					return answer.Data.ID, w
				}
				id, _ := create()
				if again, w := create(); again != id || w.Header().Get(project.IdempotencyReplayedHeader) != "true" {
					t.Fatalf("the same key answered %s, want %s: %s", again, id, w.Body)
				}
				volume := func() map[string]any {
					t.Helper()
					row, err := repo.FindByID(ctx, id)
					if err != nil || row == nil {
						t.Fatal(row, err)
					}
					vol, _ := row.Data["volume"].(map[string]any)
					return vol
				}
				// What follows is in the row at once too.
				f.mu.Lock()
				f.lagReads = 8 // the reconcile after an attach to another server waits for the name: the list has it after these reads
				f.mu.Unlock()
				if server != "" {
					if code, body := act("/cloud/"+id+"/action", `{"action":"DETACH","data":{}}`); code != http.StatusOK || volume()["status"] != "available" {
						t.Fatalf("detach: %d %s, %v", code, body, volume())
					}
				} else if code, body := act("/cloud/"+id+"/action", `{"action":"ATTACH","data":{"serverId":"`+ids["101"]+`"}}`); code != http.StatusOK || volume()["status"] != "in-use" || asFloat(volume()["vmid"]) != 101 {
					t.Fatalf("attach: %d %s, %v", code, body, volume())
				}
				// The full sync, once it can run, finds the volume as it is.
				set(false)
				ps := f.service(t)
				if !f.h.ReconcileVolumeRows(ctx, ps, &externalservice.ExternalService{ID: "svc"}, &project.Project{ID: "p1"}) {
					t.Fatal("the reconcile did not run")
				}
				rows, err := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
				if err != nil || len(rows) != 3 || volume()["name"] != "my data" {
					t.Fatalf("%d rows, %v, %v: want the two boot disks and the volume with its name", len(rows), volume(), err)
				}
			})
		}
	}
}
