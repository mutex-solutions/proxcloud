//go:build integration

package integration

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// restoreSite is server 101 with the disks of vm, each written with its own volid's label (labels, by volid). The rows
// are two hours old and carry the labels as names, and a backup was taken an hour ago.
type restoreSite struct {
	t    *testing.T
	f    *rowsPVE
	repo *cloud.Repo
	ps   *pve.Service
	ids  map[string]string // label to row id, and "101" to the server's
	post func(path, body string) (int, string)
}

func newRestoreSite(t *testing.T, vm, labels map[string]string) *restoreSite {
	t.Helper()
	f := &rowsPVE{backup: map[string]string{}, holds: maps.Clone(labels)}
	s := &restoreSite{t: t, f: f}
	repo, byDisk, post := rowsSite(t, f, map[int]map[string]string{101: vm})
	s.repo, s.post, s.ids, s.ps = repo, post, map[string]string{"101": byDisk["101"]}, f.service(t)
	for volid, label := range labels {
		if _, err := repo.DB().C("cloudResource").SetByID(t.Context(), byDisk[volid], pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * time.Hour),
			"data.volume." + pve.VolumeLabel: label, "data.volume.name": label}, nil); err != nil {
			t.Fatal(err)
		}
		s.ids[label] = byDisk[volid]
	}
	f.takeBackup(time.Now().Add(-time.Hour))
	return s
}

func (s *restoreSite) restore(status int, message string) {
	s.t.Helper()
	code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"RESTORE_BACKUP","data":{"id":"nas:backup/a"}}`)
	if code != status || !strings.Contains(body, message) {
		s.t.Fatalf("restore: %d %s, want %d with %q", code, body, status, message)
	}
}

func (s *restoreSite) sync() {
	s.t.Helper()
	services := externalservice.NewService(externalservice.NewRepo(s.repo.DB()), textcrypt.New("k"))
	job := syncjob.New(project.NewRepo(s.repo.DB()), services, s.repo, slog.Default()).
		WithProxmoxFactory(func(*externalservice.ExternalService) (*pve.Service, error) { return s.ps, nil }).
		WithStoppedServers(s.f.h.StartStoppedServers)
	if _, _, err := job.RunWithResult(context.Background(), "svc"); err != nil {
		s.t.Fatal(err)
	}
}

// matched fails unless every volume's row is the one it had, is called what it was called and is on the disk that has
// its data, and no other row is there.
func (s *restoreSite) matched(when string) {
	s.t.Helper()
	rows, err := s.repo.FindByServiceProjectAndType(context.Background(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		s.t.Fatal(err)
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	rows = slices.DeleteFunc(rows, func(r cloud.CloudResource) bool {
		vol, _ := r.Data["volume"].(map[string]any)
		return fmt.Sprint(vol["vmid"]) != "101"
	})
	for _, r := range rows {
		vol, _ := r.Data["volume"].(map[string]any)
		has := s.f.holds[r.ExternalID]
		if vol["name"] != has || s.ids[has] != r.ID || r.RestoringSince != nil || !strings.HasPrefix(s.f.vms[101][fmt.Sprint(vol["slot"])], r.ExternalID) {
			s.t.Errorf("%s: row %s, named %v in slot %v, is on %s, which holds the data of %q (row %s)", when, r.ID, vol["name"], vol["slot"], r.ExternalID, has, s.ids[has])
		}
	}
	if len(rows) != len(s.ids)-1 {
		s.t.Errorf("%s: %d volume rows, want %d", when, len(rows), len(s.ids)-1)
	}
}

const rootDisk, oneDisk, twoDisk = "local-zfs:vm-101-disk-0", "local-zfs:vm-101-disk-1", "local-zfs:vm-101-disk-2"

func disksOf(v ...string) (vm, labels map[string]string) {
	vm, labels = map[string]string{"vmgenid": "11111111-2222-4222-8222-000000000000"}, map[string]string{}
	for i := 0; i < len(v); i += 3 {
		vm[v[i]], labels[v[i+1]] = v[i+1]+",size=10G", v[i+2]
	}
	return vm, labels
}

// Two volumes attached in the other order than they were made swap their disk names in a restore. The name a customer
// gave a volume stayed on the disk name, so it pointed to the other volume's data, and its delete destroyed that.
func TestRestoreKeepsEachVolumeOnItsData(t *testing.T) {
	for name, disks := range map[string][]string{
		"attached in the other order": {"scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha"},
		"a slot above nine":           {"scsi0", rootDisk, "root", "scsi2", oneDisk, "alpha", "scsi10", twoDisk, "beta"},
		"three in a circle":           {"scsi0", twoDisk, "root", "scsi1", rootDisk, "alpha", "scsi2", oneDisk, "beta"},
		"a gap in the numbers":        {"scsi0", rootDisk, "root", "scsi2", twoDisk, "beta"},
	} {
		t.Run(name, func(t *testing.T) {
			vm, labels := disksOf(disks...)
			s := newRestoreSite(t, vm, labels)
			s.matched("before")
			s.restore(http.StatusOK, "")
			s.matched("after the restore")
			// The backup names the disks as they were called then. It is still a backup of these volumes.
			s.restore(http.StatusOK, "")
			s.matched("after the second restore of the same backup")
			s.f.takeBackup(time.Now().Add(2 * time.Second)) // later than the restore, which clocks compare by the second
			s.restore(http.StatusOK, "")
			s.matched("after the restore of a newer backup")
		})
	}
}

// A restore by an earlier version left the rows on their disk names and recorded nothing. The upgrade notes say to have the
// swapped names corrected and take a new backup, and to check the names again after a restore of a backup from before that.
// Without a correction, a restore of that older backup puts each name back on its own data.
func TestRenamedVolumesAfterARestoreByAnEarlierVersion(t *testing.T) {
	swapped := func(t *testing.T) *restoreSite {
		vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
		s := newRestoreSite(t, vm, labels)
		s.f.mu.Lock()
		s.f.restore()
		s.f.mu.Unlock()
		s.sync()
		return s
	}
	renamed := func(t *testing.T) *restoreSite {
		s := swapped(t)
		s.swapNames()
		s.matched("after the rename")
		return s
	}
	t.Run("the backup from before, names not corrected", func(t *testing.T) {
		s := swapped(t)
		s.restore(http.StatusOK, "")
		s.matched("after the restore of that backup")
	})
	t.Run("a new backup", func(t *testing.T) {
		s := renamed(t)
		s.f.takeBackup(time.Now())
		s.restore(http.StatusOK, "")
		s.matched("after the restore of the new backup")
	})
	t.Run("the backup from before", func(t *testing.T) {
		s := renamed(t)
		s.restore(http.StatusOK, "")
		s.swapNames()
		s.matched("after the second rename")
		s.restore(http.StatusOK, "")
		s.matched("after another restore of that backup")
	})
}

// swapNames renames alpha to beta and beta to alpha, as an operator does in the database: the portal has no such route.
func (s *restoreSite) swapNames() {
	s.t.Helper()
	s.ids["alpha"], s.ids["beta"] = s.ids["beta"], s.ids["alpha"]
	rows, err := s.repo.FindByServiceProjectAndType(s.t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		s.t.Fatal(err)
	}
	for i := range rows {
		for _, name := range []string{"alpha", "beta"} {
			if rows[i].ID != s.ids[name] {
				continue
			}
			if _, err := s.repo.SetVolumeName(s.t.Context(), &rows[i], pve.VolumeLabel, name); err != nil {
				s.t.Fatal(err)
			}
		}
	}
}

// A volume that only the backup has comes back as a new row. The next restore of that backup must know it. A backup from
// between that one and the restore does not hold it: what has its name there was another volume, deleted since.
func TestRestoreTwiceBringsBackADeletedVolume(t *testing.T) {
	for name, disks := range map[string][]string{
		"under another name":  {"scsi0", twoDisk, "root", "scsi1", rootDisk, "alpha"},
		"under the same name": {"scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha"},
	} {
		t.Run(name, func(t *testing.T) {
			vm, labels := disksOf(disks...)
			s := newRestoreSite(t, vm, labels)
			s.f.mu.Lock()
			delete(s.f.vms[101], "scsi1")
			s.f.mu.Unlock()
			if err := s.repo.DeleteAndArchive(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], Type: cloud.TypeVolume, ServiceID: "svc", ProjectID: "p1", ExternalID: disks[4]}, time.Now().UTC().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			s.restore(http.StatusOK, "")
			s.restore(http.StatusOK, "")
			s.f.mu.Lock()
			s.f.backupAt, s.f.backupHolds["scsi1"] = s.f.backupAt.Add(30*time.Minute), "beta"
			s.f.mu.Unlock()
			s.restore(http.StatusConflict, "is not in this backup and would be lost")
			s.f.mu.Lock()
			defer s.f.mu.Unlock()
			if id, _, _ := strings.Cut(s.f.vms[101]["scsi1"], ","); s.f.holds[id] != "alpha" {
				t.Fatalf("the volume's disk holds %q", s.f.holds[id])
			}
		})
	}
}

// For some seconds after a restore the cluster list shows the server's former name, and no disk can be listed. The row of a
// volume that only the backup has came with the next sync, without its date.
func TestRestoredVolumeIsThereWhileTheListLags(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.mu.Lock()
	delete(s.f.vms[101], "scsi1")
	s.f.restoreLag = 3
	s.f.mu.Unlock()
	if err := s.repo.DeleteAndArchive(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], Type: cloud.TypeVolume, ServiceID: "svc", ProjectID: "p1", ExternalID: oneDisk}, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.restore(http.StatusOK, "")
	rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(r cloud.CloudResource) bool { return r.ExternalID == oneDisk })
	if len(rows) != 2 || i < 0 || rows[i].DataSince == nil {
		t.Fatalf("volume rows after the restore: %+v", rows)
	}
}

// After a restore that lost the disks the server has no vmgenid, and the portal says to restore again. When nobody saw
// how that one ended, the disks the server has now say it.
func TestLostRetryAfterAFailedRestoreIsSettled(t *testing.T) {
	for _, genID := range []bool{true, false} {
		t.Run(fmt.Sprintf("vmgenid in the backup %v", genID), func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
			if !genID {
				delete(vm, "vmgenid")
			}
			s := newRestoreSite(t, vm, labels)
			s.f.mu.Lock()
			s.f.vms[101], s.f.holds, s.f.restoreLost = map[string]string{"memory": "128"}, map[string]string{}, true
			s.f.mu.Unlock()
			s.restore(http.StatusConflict, "does not know how the restore")
			s.sync()
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 1 {
				t.Fatalf("settled without an answer from Proxmox: %+v, %v", held, err)
			}
			s.f.mu.Lock()
			s.f.restoreLost = false
			s.f.mu.Unlock()
			s.sync()
			if held, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(held) != 0 {
				t.Fatalf("the record stays: %+v, %v", held, err)
			}
			s.sync() // a sync does not make a row under a name whose row went during its own run
			rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
			if err != nil || len(rows) != 2 || rows[0].RestoringSince != nil || rows[1].RestoringSince != nil {
				t.Fatalf("rows %+v, %v", rows, err)
			}
			s.f.takeBackup(time.Now().Add(2 * time.Second))
			s.restore(http.StatusOK, "")
		})
	}
}

// A restore that fails before Proxmox touches a disk leaves the server and its volumes as they were.
func TestFailedRestoreLeavesTheVolumes(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.restoreFails = true
	s.restore(http.StatusConflict, "failed before it changed anything")
	s.matched("after the failed restore")
}

// When nobody saw how a restore ended, the volumes are held: no detach, no other type, no delete, and no sync writes
// them. Once Proxmox answers again the server itself says that it was restored, and each row goes to its own disk.
func TestVolumesAreHeldWhileARestoreIsUnknown(t *testing.T) {
	vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", twoDisk, "beta", "scsi2", oneDisk, "alpha")
	s := newRestoreSite(t, vm, labels)
	s.f.restoreLost = true
	s.restore(http.StatusConflict, "does not know how the restore")
	held := func() {
		t.Helper()
		rows, err := s.repo.FindByServiceProjectAndType(t.Context(), "svc", "p1", cloud.TypeVolume)
		if err != nil || len(rows) != 3 {
			t.Fatalf("rows %+v, %v", rows, err)
		}
		for _, r := range rows {
			vol, _ := r.Data["volume"].(map[string]any)
			if r.RestoringSince == nil || s.ids[fmt.Sprint(vol["name"])] != r.ID || labels[r.ExternalID] != vol["name"] {
				t.Fatalf("a held row was written: %+v", r)
			}
		}
	}
	held()
	for _, body := range []string{`{"action":"DETACH","data":{}}`, `{"action":"EXTEND","data":{"size":20}}`, `{"action":"RETYPE","data":{"newType":"bulk"}}`} {
		if code, got := s.post("/cloud/"+s.ids["alpha"]+"/action", body); code != http.StatusConflict || !strings.Contains(got, "does not know yet which disk") {
			t.Fatalf("%s on a held volume: %d %s", body, code, got)
		}
	}
	if _, err := s.repo.SetVolumeName(t.Context(), &cloud.CloudResource{ID: s.ids["alpha"], ServiceID: "svc", ProjectID: "p1", ExternalID: oneDisk}, pve.VolumeLabel, "other"); err == nil {
		t.Fatal("a held volume got a new name")
	}
	s.sync()
	held()

	s.f.mu.Lock()
	s.f.restoreLost = false
	s.f.mu.Unlock()
	s.sync()
	s.matched("once the end is known")
	if again, err := s.repo.ServersWithVolumeRestore(t.Context(), "svc", "p1"); err != nil || len(again) != 0 {
		t.Fatalf("the record stays: %+v, %v", again, err)
	}
}

// A running server whose restore no request saw end is started by the sync, once the restore is settled and no action holds
// the server. One that the customer stopped or started meanwhile is theirs.
func TestServerRunsAgainAfterALostRestore(t *testing.T) {
	for _, power := range []string{"", "STOP"} {
		t.Run("then "+power, func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root", "scsi1", oneDisk, "alpha")
			s := newRestoreSite(t, vm, labels)
			db, locks := s.repo.DB(), lock.New(s.repo.DB())
			jobs := durablejobs.New(db)
			if err := jobs.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.f.h.SetServerJobs(t.Context(), jobs, db); err != nil {
				t.Fatal(err)
			}
			s.f.h.SetSDNLock(locks)
			on := func() bool {
				s.f.mu.Lock()
				defer s.f.mu.Unlock()
				return s.f.on[101]
			}
			s.f.on, s.f.restoreLost = map[int]bool{101: true}, true
			s.restore(http.StatusConflict, "does not know how the restore")
			s.sync()
			if on() {
				t.Fatal("started while the end of the restore is unknown")
			}
			if power != "" {
				if code, body := s.post("/cloud/"+s.ids["101"]+"/action", `{"action":"`+power+`"}`); code != http.StatusOK {
					t.Fatalf("%s: %d %s", power, code, body)
				}
			}
			s.f.mu.Lock()
			s.f.restoreLost = false
			s.f.mu.Unlock()
			release, held, err := locks.Hold(t.Context(), "pve-rebuild-admission/svc/101", time.Minute, 0)
			if err != nil || !held {
				t.Fatalf("admission: %v, %v", held, err)
			}
			s.sync()
			release()
			if on() {
				t.Fatal("started while another action holds the server")
			}
			s.sync()
			if on() != (power == "") {
				t.Fatalf("after the sync the server runs: %v", on())
			}
			if left, err := s.repo.ServersToStartAgain(t.Context(), "svc", "p1"); err != nil || len(left) != 0 {
				t.Fatalf("the record stays: %+v, %v", left, err)
			}
		})
	}
}
