//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

func TestBackupRestoreProofStaysOnItsServerRow(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{
		ProjectID: "p", ServiceID: "svc", ExternalID: "101", Type: cloud.TypeServer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.cloud.SetBackupRestoreProof(ctx, row, "", "verified"); err != nil {
		t.Fatal(err)
	}
	row.Data = map[string]any{"server": map[string]any{"name": "web"}}
	refreshed, err := h.saveServerRow(ctx, row, nil)
	if err != nil {
		t.Fatal(err)
	}
	if proof, err := h.cloud.BackupRestoreProof(ctx, refreshed); err != nil || proof != "verified" {
		t.Fatalf("refresh lost the proof: %q, %v", proof, err)
	}
	if body, err := json.Marshal(refreshed); err != nil || strings.Contains(string(body), "backupRestoreProof") {
		t.Fatalf("resource response contains internal restore state: %s, %v", body, err)
	}
	if err := h.cloud.SetBackupRestoreProof(ctx, row, "", "stale"); !errors.Is(err, cloud.ErrRowGone) {
		t.Fatalf("stale request could overwrite the proof: %v", err)
	}
	if err := h.cloud.DeleteAndArchive(ctx, refreshed, time.Now()); err != nil {
		t.Fatal(err)
	}
	row.ID = ""
	reused, err := h.cloud.Insert(ctx, row)
	if err != nil || reused.ID == refreshed.ID {
		t.Fatalf("reused VM ID did not get a new row: %+v, %v", reused, err)
	}
	if proof, err := h.cloud.BackupRestoreProof(ctx, reused); err != nil || proof != "" {
		t.Fatalf("reused VM ID inherited the old proof: %q, %v", proof, err)
	}
	if err := h.cloud.SetBackupRestoreProof(ctx, refreshed, "verified", ""); !errors.Is(err, cloud.ErrRowGone) {
		t.Fatalf("old server could write to the replacement row: %v", err)
	}
}

func TestPVEBeforeRestoreRecordsLegacyBackupForRetry(t *testing.T) {
	ctx := context.Background()
	fake := &gpuFake{vms: map[int]string{101: ""}, archiveUUID: "11111111-1111-4111-8111-000000000101", fails: true}
	g := newGPUPortal(ctx, t, fake)
	if err := g.db.C("externalService").Upsert(ctx, "other", pgdoc.M{"config": pgdoc.M{"provider": "proxmox"}}); err != nil {
		t.Fatal(err)
	}
	row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: g.es.ID, ProjectID: g.proj.ID, Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"name": "g", "status": "ACTIVE", "flavor": map[string]any{"vcpus": 1, "ram": 512, "disk": 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	const archive = "nas:backup/a"
	act := func(action string, status int, message string) {
		t.Helper()
		cr, err := g.h.cloud.FindByID(ctx, row.ID)
		if err != nil || cr == nil {
			t.Fatal(cr, err)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
		if !g.h.pveBackupAction(w, r, &user.User{ID: "u"}, g.proj, g.es, cr, action, map[string]any{"id": archive}) || w.Code != status || !strings.Contains(w.Body.String(), message) {
			t.Fatalf("%s: want %d and %q, got %d %s", action, status, message, w.Code, w.Body)
		}
	}
	fake.mu.Lock()
	fake.posted = func() {
		if proof, err := g.h.cloud.BackupRestoreProof(ctx, row); err != nil || proof == "" {
			t.Errorf("restore dispatched without a saved proof: %q, %v", proof, err)
		}
	}
	fake.mu.Unlock()
	act("RESTORE_BACKUP", http.StatusConflict, "failed and its disks are gone")
	act("LIST_BACKUPS", http.StatusOK, archive)
	fake.mu.Lock()
	fake.fails = false
	fake.mu.Unlock()
	act("RESTORE_BACKUP", http.StatusOK, archive)
	if proof, err := g.h.cloud.BackupRestoreProof(ctx, row); err != nil || proof != "" {
		t.Fatalf("successful retry left a saved proof: %q, %v", proof, err)
	}
}

// A disk that a restore brought back is as old as the archive, also when a step after the restore fails: a later restore
// of the same archive must find it there.
func TestPVERestoreDatesTheVolumesWhenALaterStepFails(t *testing.T) {
	for _, refuse := range []string{"/cluster/firewall/groups", "/nodes/pve1/qemu/101/status/start"} {
		t.Run(refuse, func(t *testing.T) {
			ctx := context.Background()
			fake := &gpuFake{vms: map[int]string{101: ""}}
			g := newGPUPortal(ctx, t, fake)
			row, err := g.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: g.es.ID, ProjectID: g.proj.ID, Type: cloud.TypeServer, ExternalID: "101",
				Data: map[string]any{"server": map[string]any{"name": "g", "status": "ACTIVE", "flavor": map[string]any{"vcpus": 1, "ram": 512, "disk": 10}}}})
			if err != nil {
				t.Fatal(err)
			}
			// The row of a disk that had none when the restore began.
			now := time.Now().UTC()
			var volume *cloud.CloudResource
			fake.mu.Lock()
			fake.posted = func() {
				var err error
				if volume, err = g.h.cloud.Insert(ctx, &cloud.CloudResource{CreatedAt: &now, ServiceID: g.es.ID, ProjectID: g.proj.ID, Type: cloud.TypeVolume, ExternalID: "local:vm-disk-1",
					Data: map[string]any{"volume": map[string]any{"vmid": 101, "slot": "scsi0"}}}); err != nil {
					t.Error(err)
				}
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.refuse = refuse
			}
			fake.mu.Unlock()
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
			if !g.h.pveBackupAction(w, r, &user.User{ID: "u"}, g.proj, g.es, row, "RESTORE_BACKUP", map[string]any{"id": "nas:backup/a"}) || w.Code < 400 {
				t.Fatalf("restore: %d %s", w.Code, w.Body)
			}
			if volume, err = g.h.cloud.FindByID(ctx, volume.ID); err != nil || volume == nil || volume.DataSince == nil || volume.DataSince.Unix() != 10 ||
				len(volume.FormerIDs) != 1 || volume.FormerIDs[0].ExternalID != "local:vm-disk-0" {
				t.Fatalf("the restored volume is %+v (%v), want it dated from the archive, with the name it has there", volume, err)
			}
		})
	}
}
