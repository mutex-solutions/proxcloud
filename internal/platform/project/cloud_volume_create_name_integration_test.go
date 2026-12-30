//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestPVECreateVolumeNamePinsSelectedRow(t *testing.T) {
	socket := os.Getenv("P6_NAME_RESCUE_PG_SOCKET")
	if socket == "" {
		t.Skip("set P6_NAME_RESCUE_PG_SOCKET to the socket directory of an owned disposable PostgreSQL fixture")
	}
	if !filepath.IsAbs(socket) {
		t.Fatal("an absolute Unix socket directory is required")
	}
	if info, err := os.Stat(filepath.Join(socket, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("no PostgreSQL Unix socket in the fixture directory: %v", err)
	}
	ctx := t.Context()
	dsn := url.URL{Scheme: "postgres", User: url.User("p6fixture"), Path: "/p6_name_rescue",
		RawQuery: url.Values{"host": {socket}, "port": {"5432"}, "sslmode": {"disable"}}.Encode()}
	db, err := pgdoc.Connect(ctx, dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	repo := cloud.NewRepo(db)
	receipts := db.C("cloudIdempotency")
	es := &externalservice.ExternalService{ID: "p6-local"}
	caller := &httpx.RequestContext{Issuer: "p6-fixture", Sub: "tenant"}
	const name = "requested-name"
	const body = `{"type":"VOLUME","data":{"name":"requested-name","sizeGiB":5}}`
	started := time.Now().UTC()

	for _, mode := range []string{"detached", "attached"} {
		for _, scenario := range []string{"healthy", "same-ID-refresh", "replacement"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				h := &Handler{cloud: repo, pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
					t.Fatal("the controlled naming test must not enter provider sync")
					return nil, nil
				}}
				h.SetIdempotency(receipts, "synthetic-p6-fixture-only")
				proj := &Project{ID: pgdoc.NewID()}
				locator := "test-storage:" + proj.ID + "/vm-101-disk-2"
				newRow := func(name, label, profile string, size int, created time.Time) *cloud.CloudResource {
					vol := map[string]any{"name": name, "volume_type": profile, "size": size, "vmid": 101, "slot": "scsi2"}
					if label != "" {
						vol[pve.VolumeLabel] = label
					}
					return &cloud.CloudResource{ServiceID: es.ID, ProjectID: proj.ID, Region: "r1", Type: cloud.TypeVolume,
						ExternalID: locator, CreatedAt: &created, UpdatedAt: &created, Data: map[string]any{"volume": vol}}
				}
				var original, current *cloud.CloudResource
				created, selected := 0, 0
				request := func() *httptest.ResponseRecorder {
					r := httptest.NewRequest(http.MethodPost, "/project/"+proj.ID+"/cloud", strings.NewReader(body))
					r = r.WithContext(httpx.WithRC(r.Context(), caller))
					r.Header.Set(IdempotencyKeyHeader, "p6-volume-create")
					w := httptest.NewRecorder()
					finish, handled := h.idempotentCreate(w, r, proj, []byte(body))
					if handled {
						return w
					}
					// Count the synthetic backend create once; no provider or storage is configured.
					created++
					var err error
					original, err = repo.Insert(ctx, newRow("original-derived", "", "original-profile", 5, started))
					if err != nil {
						t.Fatal(err)
					}
					current = original
					answer := h.pveCreatedVolume(ctx, es, proj, name, func(cr *cloud.CloudResource, vol map[string]any) bool {
						matches := cr.ExternalID == locator
						if mode == "attached" {
							matches = intAny(vol["vmid"]) == 101 && strAny(vol["slot"]) == "scsi2"
						}
						if !matches {
							return false
						}
						selected++
						if selected != 1 || cr.ID != original.ID {
							t.Fatalf("selection drift: selected=%d original=%s selectedID=%s", selected, original.ID, cr.ID)
						}
						// This callback runs after reading the original, before its name write.
						// The fixture commits the change here, with no sleeps or scheduler race.
						switch scenario {
						case "same-ID-refresh":
							current, err = repo.UpsertOwn(ctx, newRow("refreshed-derived", "", "refreshed-profile", 20, started.Add(time.Second)), nil)
							if err != nil || current == nil || current.ID != original.ID {
								t.Fatalf("same-ID refresh: %+v, %v", current, err)
							}
						case "replacement":
							if err := repo.DeleteAndArchive(ctx, original, started.Add(time.Second)); err != nil {
								t.Fatal(err)
							}
							current, err = repo.Insert(ctx, newRow("replacement-name", "replacement-name", "replacement-profile", 40, started.Add(2*time.Second)))
							if err != nil || current == nil || current.ID == original.ID {
								t.Fatalf("same-locator replacement: %+v, %v", current, err)
							}
						}
						return true
					})
					if answer == nil {
						t.Fatal("successful create lost the selected-row receipt")
					}
					httpx.OK(w, *answer)
					finish(w.Code, w.Body.Bytes())
					return w
				}
				first, replay := request(), request()
				firstID, _ := createdResourceID(first.Body.Bytes())
				replayID, _ := createdResourceID(replay.Body.Bytes())
				var firstResponse struct{ Data cloud.CloudResource }
				if err := json.Unmarshal(first.Body.Bytes(), &firstResponse); err != nil {
					t.Fatal(err)
				}
				var receipt idempotencyDoc
				kept, err := receipts.Get(ctx, idempotencyID(proj.ID, caller, "p6-volume-create"), &receipt)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := repo.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeVolume)
				if err != nil || len(rows) != 1 || rows[0].ID != current.ID || !rows[0].CreatedAt.Equal(*current.CreatedAt) {
					t.Fatalf("the one live row did not retain its identity / creation date: %+v, %v", rows, err)
				}
				archives, err := repo.FindArchivedSince(ctx, proj.ID, es.ID, started)
				if err != nil {
					t.Fatal(err)
				}
				liveVol := rows[0].Data["volume"].(map[string]any)
				firstVol := firstResponse.Data.Data["volume"].(map[string]any)
				t.Logf("first=%d id=%s replay=%d id=%s replayed=%q original=%s live=%s label=%q profile=%q size=%v receipt=%s archives=%d creates=%d",
					first.Code, firstID, replay.Code, replayID, replay.Header().Get(IdempotencyReplayedHeader), original.ID, rows[0].ID,
					liveVol[pve.VolumeLabel], liveVol["volume_type"], liveVol["size"], receipt.ResourceID, len(archives), created)
				if created != 1 || selected != 1 || first.Code != http.StatusOK || firstID != original.ID ||
					!kept || receipt.State != idempotencyStateDone || receipt.ResourceID != original.ID || receipt.Status != http.StatusOK {
					t.Error("first success or the durable receipt did not keep the original row ID, or create ran more than once")
				}
				if scenario == "replacement" {
					if liveVol["name"] != "replacement-name" || liveVol[pve.VolumeLabel] != "replacement-name" ||
						liveVol["volume_type"] != "replacement-profile" || intAny(liveVol["size"]) != 40 {
						t.Errorf("replacement was overwritten by the stale name write: %+v", liveVol)
					}
					if firstVol["name"] != "original-derived" || firstVol[pve.VolumeLabel] != nil ||
						replay.Code != http.StatusConflict || replayID != "" || !strings.Contains(replay.Body.String(), "the resource it created no longer exists") {
						t.Error("the first response should remain the original unnamed snapshot and the replay should be completed/gone")
					}
					if len(archives) != 1 || archives[0].CloudResourceID != original.ID || !archives[0].CreatedAt.Equal(*original.CreatedAt) {
						t.Errorf("original archive lost or replaced: %+v", archives)
					}
					return
				}
				profile, size := "original-profile", 5
				if scenario == "same-ID-refresh" {
					profile, size = "refreshed-profile", 20
				}
				if len(archives) != 0 || replay.Code != http.StatusOK || replayID != original.ID || replay.Header().Get(IdempotencyReplayedHeader) != "true" {
					t.Error("healthy create did not replay the original row as a single create")
				}
				for _, vol := range []map[string]any{firstVol, liveVol} {
					if vol["name"] != name || vol[pve.VolumeLabel] != name || vol["volume_type"] != profile || intAny(vol["size"]) != size {
						t.Errorf("naming did not preserve the selected row's latest inventory: %+v", vol)
					}
				}
			})
		}
	}
}
