//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const volumeRouterBuildName = cloud.BuildNamePrefix + "1764554400-0123456789ab"

// #694: the cluster list and cached rows still say srv102. ATTACH with the
// bare VMID has to use the node's current name and leave the detached disk alone.
func TestVolumeRouterAttachByVMIDRefusesBuildingTarget(t *testing.T) {
	const disk = "local-zfs:vm-101-disk-1"
	f := &rowsPVE{}
	repo, ids, post := rowsRouter(t, f, map[int]map[string]string{
		101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": disk + ",size=5G"},
		102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
	})
	before := volumeRouterRow(t, repo, ids[disk])
	volumeRouterShowBuildOnNode(f, 102)
	w := post("/cloud/"+before.ID+"/action", `{"action":"ATTACH","data":{"serverId":"102"}}`)
	assertVolumeRouterBuilding(t, w, f, repo, before)
}

// #694: RETYPE resolves the source VM from the volume row instead of a target
// serverId in the request. It must refuse before leaving a move mark or writing PVE.
func TestVolumeRouterRetypeRefusesBuildingSource(t *testing.T) {
	const disk = "local-zfs:vm-101-disk-1"
	f := &rowsPVE{}
	repo, ids, post := rowsRouter(t, f, map[int]map[string]string{
		101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "scsi1": disk + ",size=5G"},
	})
	before := volumeRouterRow(t, repo, ids[disk])
	volumeRouterShowBuildOnNode(f, 101)
	w := post("/cloud/"+before.ID+"/action", `{"action":"RETYPE","data":{"newType":"bulk"}}`)
	assertVolumeRouterBuilding(t, w, f, repo, before)
}

func volumeRouterShowBuildOnNode(f *rowsPVE, vmid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[vmid]["name"] = volumeRouterBuildName
	f.liveName = map[int]string{vmid: volumeRouterBuildName}
}

func volumeRouterRow(t *testing.T, repo *cloud.Repo, id string) *cloud.CloudResource {
	t.Helper()
	if id == "" {
		t.Fatal("fixture did not create the expected volume row")
	}
	row, err := repo.FindByID(t.Context(), id)
	if err != nil || row == nil {
		t.Fatalf("volume row %s: %+v, %v", id, row, err)
	}
	return row
}

func assertVolumeRouterBuilding(t *testing.T, w *httptest.ResponseRecorder, f *rowsPVE, repo *cloud.Repo, before *cloud.CloudResource) {
	t.Helper()
	const want = `{"errors":{"code":409,"message":"The server is still being created. Try again in a moment"}}`
	if w.Code != http.StatusConflict || w.Header().Get("Retry-After") != "10" || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("answer = %d %s (Retry-After %q); want 409 building with Retry-After 10", w.Code, w.Body, w.Header().Get("Retry-After"))
	}
	if after := volumeRouterRow(t, repo, before.ID); !reflect.DeepEqual(after, before) || after.MovingSince != nil {
		t.Fatalf("refusal changed the volume row: before %+v, after %+v", before, after)
	}
	if n, err := repo.DB().C("cloudResourceHistory").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("history after refusal: %d, %v; want no archive", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writes) != 0 {
		t.Fatalf("refusal wrote to Proxmox: %v", f.writes)
	}
}

// #697: a new disk's provider ID can reuse an old ID held by another project.
// The physical create succeeds, but its inline refresh must never adopt, label,
// expose or archive that other project's row.
func TestVolumeRouterCreatePreservesForeignRowHoldingDiskID(t *testing.T) {
	const disk = "local-zfs:vm-101-disk-1"
	f := &rowsPVE{}
	repo, ids, post := rowsRouter(t, f, map[int]map[string]string{
		101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G"},
	})
	ctx := t.Context()
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	foreign, err := repo.Insert(ctx, &cloud.CloudResource{
		ServiceID: "svc", ProjectID: "p2", Region: "r", ExternalID: disk, Type: cloud.TypeVolume, CreatedAt: &past, UpdatedAt: &past,
		Data: map[string]any{"volume": map[string]any{"vmid": 101, "slot": "scsi1", "size": 40,
			"name": "foreign-volume", pve.VolumeLabel: "foreign-volume", "pveUUID": "22222222-2222-4222-8222-000000000101"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := volumeRouterRow(t, repo, foreign.ID)
	if ids["101"] == "" {
		t.Fatal("fixture did not create the target server row")
	}
	w := post("/cloud", `{"type":"VOLUME","data":{"serverId":"`+ids["101"]+`","sizeGiB":5,"name":"my-volume"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s; want a successful disk creation receipt", w.Code, w.Body)
	}
	var answer struct {
		Data cloud.CloudResource `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	row := answer.Data
	vol, _ := row.Data["volume"].(map[string]any)
	if row.ID != "" || row.UID != "" || row.VolumeBillingID != "" || row.ProjectID != "p1" || row.ServiceID != "svc" || row.Type != cloud.TypeVolume ||
		(row.ExternalID != "" && row.ExternalID != disk) || vol["name"] != "my-volume" || asFloat(vol["size"]) != 5 || vol["status"] != "in-use" ||
		asFloat(vol["vmid"]) != 101 || vol["slot"] != "scsi1" || strings.Contains(w.Body.String(), "foreign-volume") || strings.Contains(w.Body.String(), foreign.ID) {
		t.Fatalf("unexpected fallback receipt or foreign row data leaked: %s", w.Body)
	}
	if after := volumeRouterRow(t, repo, foreign.ID); !reflect.DeepEqual(after, before) {
		t.Fatalf("create changed the foreign volume row: before %+v, after %+v", before, after)
	}
	if rows, err := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume); err != nil || len(rows) != 1 || rows[0].ExternalID != "local-zfs:vm-101-disk-0" {
		t.Fatalf("want only the existing boot row for p1, got %+v (%v)", rows, err)
	}
	if n, err := repo.DB().C("cloudResource").Count(ctx, pgdoc.M{"serviceId": "svc", "externalId": disk}); err != nil || n != 1 {
		t.Fatalf("rows holding disk ID: %d, %v; want only the foreign row", n, err)
	}
	if n, err := repo.DB().C("cloudResourceHistory").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("history after create: %d, %v; want no archive", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.vms[101]["scsi1"]; got != disk+",size=5G" || !slices.Equal(f.writes, []string{"POST /nodes/pve1/qemu/101/config"}) {
		t.Fatalf("disk=%q writes=%v; want one config write allocating the expected disk", got, f.writes)
	}
}
