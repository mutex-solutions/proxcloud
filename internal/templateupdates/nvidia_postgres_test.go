package templateupdates

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

// The jobs in PostgreSQL: none without the yes to the licence, one per line and node however often it is asked, the runner that
// makes the image, a follow-up for a newer plain image, and the delete.
func TestPGNvidiaJobs(t *testing.T) {
	freshLists(t)
	db, jobs := pgFixture(t)
	ctx := context.Background()
	s := &Service{Jobs: jobs, DB: db, Receipts: PGReceipts{DB: db}, Smokes: PGSmokes{DB: db}, Nvidia: PGNvidia{DB: db}, VMEnabled: true}
	if err := s.Nvidia.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	x, pv, _, _ := nvidiaSetup(t, "os")
	x.Receipts = s.Nvidia
	code := func(err error) string {
		var le *LifecycleError
		if errors.As(err, &le) {
			return le.Code
		}
		return ""
	}
	count := func() (n int) {
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM durable_job`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, false, "admin"); err != ErrNvidiaLicence {
		t.Fatalf("without the yes: %v", err)
	}
	if _, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2404"}, true, "admin"); code(err) != "line_missing" {
		t.Fatalf("no such plain image: %v", err)
	}
	if _, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), nil, true, "admin"); code(err) != "no_lines" {
		t.Fatalf("no line: %v", err)
	}
	s.VMEnabled = false
	if _, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin"); err != errVMDisabled {
		t.Fatalf("switched off: %v", err)
	}
	s.VMEnabled = true
	if count() != 0 {
		t.Fatal("a refusal queued a job")
	}
	first, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	if err != nil || len(first) != 1 {
		t.Fatal(first, err)
	}
	again, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	if err != nil || again[0].ID != first[0].ID || count() != 1 {
		t.Fatalf("a second job beside the first: %v %v", again, err)
	}
	var told []NvidiaReceipt
	r := &NvidiaRunner{Store: jobs, Receipts: s.Nvidia, Lease: time.Minute, Dead: s.Nvidia.DeadUncleaned, ClaimDead: jobs.ClaimDead, Lock: db.TryAdvisoryLock,
		Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil }, OnFinish: func(r NvidiaReceipt) { told = append(told, r) },
		FollowEvery: time.Nanosecond, Follow: func(ctx context.Context) error {
			_, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil })
			return err
		}}
	none := func(context.Context, string, string, int) ([]string, error) { return []string{}, nil }
	images := func(users TemplateUsers) []NvidiaImage {
		t.Helper()
		rows, err := ReadProviderRows(ctx, pv)
		if err != nil {
			t.Fatal(err)
		}
		out, err := s.NvidiaImages(ctx, "svc-pve", rows, users, users)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if v := images(none); len(v) != 1 || v[0].State != "running" || v[0].Step != "queued" {
		t.Fatalf("before the run: %+v", v)
	}
	if _, err := s.DeleteNvidia(ctx, pv, none, first[0].ID); code(err) != "not_made" {
		t.Fatalf("delete of a job without an image: %v", err)
	}
	// The job finishes after Proxmox lists the VMs but before the response arrives.
	pv.rowsHook = func() {
		if did, err := r.RunOnce(ctx); !did || err != nil {
			t.Fatal(did, err)
		}
	}
	if v := images(none); len(v) != 1 || v[0].State != "running" || v[0].Step != "succeeded" {
		t.Fatalf("with the old VM list: %+v", v)
	}
	v := images(func(_ context.Context, _, node string, vmid int) ([]string, error) { return []string{"cluster c"}, nil })
	if len(v) != 1 || v[0].State != "offered" || v[0].Driver != "620.70.06" || v[0].VMID == 0 || !strings.HasPrefix(v[0].Name, "ubuntu-2604-nvidia-") || !slices.Equal(v[0].Users, []string{"cluster c"}) {
		t.Fatalf("after the run: %+v", v)
	}
	if len(told) != 1 || told[0].Step != NvidiaSucceeded {
		t.Fatalf("told %+v", told)
	}
	// Nothing newer: the next look queues nothing.
	if did, err := r.RunOnce(ctx); did || err != nil || count() != 1 {
		t.Fatal(did, err, count())
	}
	pv.vms[9310] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": "pc-ubuntu-2604-202612250000", "pool": pve.TemplatePool, "scsi0": "local-zfs:base-9310-disk-0,size=6G",
		"tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612250000", "ide2": "local-zfs:base-9310-cloudinit,media=cdrom"}}
	if did, err := r.RunOnce(ctx); !did || err != nil || count() != 2 {
		t.Fatalf("a newer plain image: ran %v %v, %d jobs", did, err, count())
	}
	v = images(none)
	if len(v) != 2 || v[0].State != "offered" || v[0].BaseVMID != 9310 || v[0].RequestedBy != "system:plain-image" || v[1].State != "offered" {
		t.Fatalf("after the follow-up: %+v", v)
	}

	// The delete: not while something names it, and one time only.
	if _, err := s.DeleteNvidia(ctx, pv, func(context.Context, string, string, int) ([]string, error) { return []string{"cluster c"}, nil }, v[0].ID); code(err) != "template_in_use" || pv.vms[v[0].VMID] == nil {
		t.Fatalf("in use: %v", err)
	}
	res, err := s.DeleteNvidia(ctx, pv, none, v[0].ID)
	if err != nil || !slices.Equal(res.Changed, []int{v[0].VMID}) || pv.vms[v[0].VMID] != nil || res.Slug != "ubuntu-2604-nvidia" {
		t.Fatalf("delete: %+v %v", res, err)
	}
	if res, err = s.DeleteNvidia(ctx, pv, none, v[0].ID); err != nil || !res.NoOp {
		t.Fatalf("again: %+v %v", res, err)
	}
	// A VM of somebody else that has the number now is not touched.
	pv.vms[v[1].VMID].cfg["name"] = "someone"
	if got := images(none); len(got) != 2 || got[1].State != "gone" {
		t.Fatalf("a new VM list shows another guest: %+v", got)
	}
	if res, err = s.DeleteNvidia(ctx, pv, none, v[1].ID); err != nil || !res.Unchanged || pv.vms[v[1].VMID] == nil {
		t.Fatalf("another VM under the number: %+v %v", res, err)
	}
	if v = images(none); v[0].State != "gone" || v[1].State != "gone" {
		t.Fatalf("after the deletes: %+v", v)
	}
	// All images are gone: a newer plain image asks for nothing.
	pv.vms[9311] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": "pc-ubuntu-2604-202612260000", "pool": pve.TemplatePool, "tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612260000"}}
	if did, err := r.RunOnce(ctx); did || err != nil || count() != 2 {
		t.Fatalf("after the operator deleted them: %v %v, %d jobs", did, err, count())
	}
}

// The process dies in the middle of the scripts and its lease runs out, on every attempt: each new acquisition starts over with one VM,
// and after the last one the dead-job pass leaves none.
func TestPGNvidiaPortalDies(t *testing.T) {
	db, jobs := pgFixture(t)
	ctx := context.Background()
	s := &Service{Jobs: jobs, DB: db, Nvidia: PGNvidia{DB: db}, VMEnabled: true}
	if err := s.Nvidia.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	x, pv, _, _ := nvidiaSetup(t, "os")
	x.Receipts = s.Nvidia
	recs, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	if err != nil {
		t.Fatal(err)
	}
	expire := func() {
		if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`); err != nil {
			t.Fatal(err)
		}
	}
	for attempt := 1; attempt <= 3; attempt++ {
		j, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.TemplateUpdateNvidia})
		if err != nil || j == nil || j.Attempts != attempt {
			t.Fatal(attempt, j, err)
		}
		p, err := DecodeNvidiaPayload(j.Payload)
		if err != nil {
			t.Fatal(err)
		}
		start := len(pv.ran)
		if err := x.Run(ctx, j.ID, p, &testDies{jobFence: &jobFence{store: jobs, job: j, lost: func() bool { return false }}, dead: func() bool { return len(pv.ran) == start+2 }}); !errors.Is(err, ErrStopped) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if got, _ := s.Nvidia.LoadNvidia(ctx, j.ID); len(pv.made()) != 1 || got.Step != NvidiaInstalling {
			t.Fatalf("attempt %d ended at %s and left %v", attempt, got.Step, pv.made())
		}
		expire()
	}
	r := &NvidiaRunner{Store: jobs, Receipts: s.Nvidia, Lease: time.Minute, Dead: s.Nvidia.DeadUncleaned, ClaimDead: jobs.ClaimDead,
		Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil }}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	got, _ := s.Nvidia.LoadNvidia(ctx, recs[0].ID)
	if got.Step != NvidiaFailed || got.Code != SmokeJobDead || !got.Cleaned || len(pv.made()) != 0 {
		t.Fatalf("%+v, left %v", got, pv.made())
	}
	if did, err := r.RunOnce(ctx); did || err != nil {
		t.Fatalf("the clean-up is not over: %v %v", did, err)
	}
	// The button makes a new job.
	if recs, err = s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin"); err != nil || recs[0].ID == got.ID {
		t.Fatalf("%v %v", recs, err)
	}
	if did, err := r.RunOnce(ctx); !did || err != nil || len(pv.made()) != 1 {
		t.Fatal(did, err, pv.made())
	}
}

// testDies is a fence whose process is gone once dead says so.
type testDies struct {
	*jobFence
	dead func() bool
}

func (f *testDies) Checkpoint(ctx context.Context, fn func(context.Context) error) error {
	if f.dead() {
		return errors.New("the process is gone")
	}
	return f.jobFence.Checkpoint(ctx, fn)
}

// nvidiaPG is the service and the runner on PostgreSQL, with one offered image that was made from the plain image 9300.
func nvidiaPG(t *testing.T) (*Service, *NvidiaRunner, *NvidiaExecutor, *nvidiaPVE, string) {
	t.Helper()
	db, jobs := pgFixture(t)
	ctx := context.Background()
	s := &Service{Jobs: jobs, DB: db, Receipts: PGReceipts{DB: db}, Smokes: PGSmokes{DB: db}, Nvidia: PGNvidia{DB: db}, VMEnabled: true}
	if err := errors.Join(s.Receipts.Ensure(ctx), s.Smokes.Ensure(ctx), s.Nvidia.Ensure(ctx)); err != nil {
		t.Fatal(err)
	}
	x, pv, _, _ := nvidiaSetup(t, "os")
	x.Receipts, x.Bounds.Others, x.Import = s.Nvidia, s.SmokeVMs, s.HoldImport
	r := &NvidiaRunner{Store: jobs, Receipts: s.Nvidia, Lease: time.Minute, Dead: s.Nvidia.DeadUncleaned, ClaimDead: jobs.ClaimDead, Lock: db.TryAdvisoryLock,
		Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil }}
	recs, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	if got, _ := s.Nvidia.LoadNvidia(ctx, recs[0].ID); !got.offered(pv.rows()) {
		t.Fatalf("%+v", got)
	}
	return s, r, x, pv, recs[0].ID
}

func nobody(context.Context, string, string, int) ([]string, error) { return []string{}, nil }

func newerPlain(pv *nvidiaPVE) {
	pv.vms[9310] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": "pc-ubuntu-2604-202612250000", "pool": pve.TemplatePool, "scsi0": "local-zfs:base-9310-disk-0,size=6G",
		"tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612250000", "ide2": "local-zfs:base-9310-cloudinit,media=cdrom"}}
}

// Two deletes of one image: the second is refused while the first one looks who uses it, so the number is not free for the next image
// before the first has ended. And what stands under the number when the look is over is read again.
func TestPGNvidiaTwoDeletes(t *testing.T) {
	s, _, _, pv, id := nvidiaPG(t)
	ctx := context.Background()
	made, _ := s.Nvidia.LoadNvidia(ctx, id)
	res, err := s.DeleteNvidia(ctx, pv, func(ctx context.Context, _, _ string, vmid int) ([]string, error) {
		if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != errNvidiaBusy || pv.vms[vmid] == nil {
			t.Errorf("the second delete: %v", err)
		}
		// Somebody else frees the number, and another image takes it.
		pv.vms[vmid] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": "ubuntu-2404-nvidia-202612270000", "pool": pve.TemplatePool, "tags": "proxcloud;pc-public;pc-img-ubuntu-2404-nvidia"}}
		return nil, nil
	}, id)
	if err != nil || !res.Unchanged || len(res.Changed) != 0 || pv.vms[made.VMID] == nil {
		t.Fatalf("%+v %v; the image that took the number is there: %v", res, err, pv.vms[made.VMID] != nil)
	}
	if res, err = s.DeleteNvidia(ctx, pv, nobody, id); err != nil || !res.NoOp || pv.vms[made.VMID] == nil {
		t.Fatalf("again: %+v %v", res, err)
	}
}

// Proxmox destroys the template and keeps its disk: the image is gone, and the page says what is left and how to remove it.
func TestPGNvidiaSaysWhatIsLeft(t *testing.T) {
	freshLists(t)
	s, r, _, pv, id := nvidiaPG(t)
	ctx := context.Background()
	own := func(id int) { // a full clone has disks of its own number
		pv.mu.Lock()
		defer pv.mu.Unlock()
		_, size, _ := strings.Cut(pv.vms[id].cfg.Str("scsi0"), ",")
		pv.vms[id].cfg["scsi0"] = fmt.Sprintf("local-zfs:vm-%d-disk-0,%s", id, size)
	}
	first, _ := s.Nvidia.LoadNvidia(ctx, id)
	own(first.VMID)
	pv.cloneHook, pv.destroyWarns, pv.freeDenied = own, true, true
	res, err := s.DeleteNvidia(ctx, pv, nobody, id)
	if err != nil || !slices.Equal(res.Changed, []int{first.VMID}) || len(res.Warnings) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin"); err != nil {
		t.Fatal(err)
	}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	rows, err := ReadProviderRows(ctx, pv)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.NvidiaImages(ctx, "svc-pve", rows, nobody, nobody)
	if err != nil || len(v) != 2 || v[0].State != "offered" || v[1].State != "gone" {
		t.Fatalf("%+v %v", v, err)
	}
	test, _ := s.Nvidia.LoadNvidia(ctx, v[0].ID)
	for i, vmid := range []int{test.Smoke.VMID, first.VMID} {
		if w := strings.Join(v[i].Warnings, " "); !strings.Contains(w, fmt.Sprintf("local-zfs:vm-%d-disk-0", vmid)) || !strings.Contains(w, "pvesm free <volume>") {
			t.Errorf("the page does not say what is left of VM %d: %q", vmid, w)
		}
	}
	// And what is left of the VM that the image was made in.
	test.Build.Warnings = []string{"of the build VM"}
	if err := s.Nvidia.SaveNvidia(ctx, test); err != nil {
		t.Fatal(err)
	}
	if v, err = s.NvidiaImages(ctx, "svc-pve", rows, nobody, nobody); err != nil || !slices.Contains(v[0].Warnings, "of the build VM") || len(v[0].Warnings) != 1+len(test.Smoke.Warnings)+len(test.Warnings) {
		t.Errorf("%q %v", v[0].Warnings, err)
	}
}

// The delete of the last image ends the follow-up, also a run that is queued: it makes nothing. While the follow-up is being decided no
// image is deleted, and the other way round. After that the operator's own request makes one.
func TestPGNvidiaLastImageDeleted(t *testing.T) {
	s, r, _, pv, id := nvidiaPG(t)
	ctx := context.Background()
	newerPlain(pv)
	if _, err := s.DeleteNvidia(ctx, pv, func(ctx context.Context, _, _ string, _ int) ([]string, error) {
		if got, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil }); err != nil || len(got) != 0 {
			t.Errorf("a follow-up during the delete: %v %v", got, err)
		}
		return []string{"cluster c"}, nil // it stays, this time
	}, id); err == nil {
		t.Fatal("deleted while in use")
	}
	auto, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(ctx context.Context, _ string) error {
		if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != errNvidiaBusy {
			t.Errorf("a delete between the decision and the job: %v", err)
		}
		return nil
	})
	if err != nil || len(auto) != 1 {
		t.Fatal(auto, err)
	}
	if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != nil {
		t.Fatal(err)
	}
	clones := strings.Count(strings.Join(pv.calls, "\n"), "clone 9310->")
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	if got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID); got.Step != NvidiaFailed || got.Code != NvidiaNotWanted || len(pv.made()) != 0 || strings.Count(strings.Join(pv.calls, "\n"), "clone 9310->") != clones {
		t.Fatalf("%s %s, made %v", got.Step, got.Code, pv.made())
	}
	own, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	if err != nil || own[0].ID == auto[0].ID {
		t.Fatalf("the operator's request got the run that has ended: %v %v", own, err)
	}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	if got, _ := s.Nvidia.LoadNvidia(ctx, own[0].ID); !got.offered(pv.rows()) {
		t.Fatalf("the operator's own: %+v", got)
	}
}

// The last image is deleted while the machine of the follow-up run is tested: nothing is published.
func TestPGNvidiaLastImageDeletedAtTheEnd(t *testing.T) {
	s, r, _, pv, id := nvidiaPG(t)
	ctx := context.Background()
	newerPlain(pv)
	auto, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil })
	if err != nil || len(auto) != 1 {
		t.Fatal(auto, err)
	}
	deleted := false
	pv.stopHook = func() {
		if got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID); got.Step == NvidiaTesting && !deleted {
			deleted = true
			if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != nil {
				t.Error(err)
			}
		}
	}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	if got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID); !deleted || got.Code != NvidiaNotWanted || !got.Cleaned || len(pv.made()) != 0 {
		t.Fatalf("deleted %v, %s %s, made %v", deleted, got.Step, got.Code, pv.made())
	}
}

// The operator presses the button for a line whose follow-up run is there already: that run is his from then on. He may delete the last
// image afterwards, and the new one is made all the same, whether the press came while the run was queued, while it tested the image, or
// while it was finding out that no image of the kind is left.
func TestPGNvidiaPressTakesTheFollowUpOver(t *testing.T) {
	for _, when := range []string{"queued", "testing", "deciding"} {
		t.Run(when, func(t *testing.T) {
			s, r, _, pv, id := nvidiaPG(t)
			ctx := context.Background()
			newerPlain(pv)
			auto, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil })
			if err != nil || len(auto) != 1 {
				t.Fatal(auto, err)
			}
			pressed := false
			press := func() {
				pressed = true
				if got, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin"); err != nil || len(got) != 1 || got[0].ID != auto[0].ID || got[0].RequestedBy != "admin" {
					t.Errorf("the button: %+v %v", got, err)
				}
			}
			drop := func() {
				if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != nil {
					t.Error(err)
				}
			}
			switch when {
			case "queued":
				press()
				drop()
			case "testing":
				pv.stopHook = func() {
					if got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID); got.Step == NvidiaTesting && !pressed {
						press()
						drop()
					}
				}
			case "deciding":
				drop()
				pv.rowsHook = press
			}
			if did, err := r.RunOnce(ctx); !did || err != nil {
				t.Fatal(did, err)
			}
			got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID)
			if all, _ := s.Nvidia.NvidiaOf(ctx, "svc-pve"); !pressed || !got.offered(pv.rows()) || got.RequestedBy != "admin" || len(all) != 2 {
				t.Fatalf("pressed %v: %s %s, asked for by %s, %d runs", pressed, got.Step, got.Code, got.RequestedBy, len(all))
			}
		})
	}
}

// The follow-up run has decided that nobody wants its image, and the runner has not recorded the end of the job yet: a press gets a run
// of its own from that moment on.
func TestPGNvidiaPressAfterTheDecision(t *testing.T) {
	s, _, x, pv, id := nvidiaPG(t)
	ctx := context.Background()
	newerPlain(pv)
	auto, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil })
	if err != nil || len(auto) != 1 {
		t.Fatal(auto, err)
	}
	if _, err := s.DeleteNvidia(ctx, pv, nobody, id); err != nil {
		t.Fatal(err)
	}
	j, err := s.Jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.TemplateUpdateNvidia})
	if err != nil || j == nil || j.ID != auto[0].ID {
		t.Fatal(j, err)
	}
	var perm *Permanent
	if err := x.Run(ctx, j.ID, auto[0].Payload, &jobFence{store: s.Jobs, job: j, lost: func() bool { return false }}); !errors.As(err, &perm) || perm.Code != NvidiaNotWanted {
		t.Fatal(err)
	}
	if own, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin"); err != nil || own[0].ID == auto[0].ID {
		t.Fatalf("the button answered the run that makes nothing: %+v %v", own, err)
	}
}

// The press comes while the follow-up run writes that it ends: the button does not answer that run, and queues one of its own.
func TestPGNvidiaPressAtTheEndOfAFollowUp(t *testing.T) {
	s, _, _, pv, _ := nvidiaPG(t)
	ctx := context.Background()
	newerPlain(pv)
	auto, err := s.FollowNvidia(ctx, "svc-pve", pv.rows(), func(context.Context, string) error { return nil })
	if err != nil || len(auto) != 1 {
		t.Fatal(auto, err)
	}
	var own []NvidiaReceipt
	pressed := make(chan error, 1)
	if err := s.DB.WithTx(ctx, func(tc context.Context) error {
		end := auto[0]
		end.Step, end.Code = NvidiaFailed, NvidiaNotWanted
		if err := s.Nvidia.SaveNvidia(tc, &end); err != nil {
			return err
		}
		go func() {
			var err error
			own, err = s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
			pressed <- err
		}()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			waits := false
			if err := s.DB.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waits); err != nil || waits {
				return err
			}
			if time.Now().After(deadline) {
				return errors.New("the press does not wait for the run's last word")
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-pressed; err != nil || len(own) != 1 || own[0].ID == auto[0].ID || own[0].RequestedBy != "admin" {
		t.Fatalf("%+v %v", own, err)
	}
	if got, _ := s.Nvidia.LoadNvidia(ctx, auto[0].ID); got.Step != NvidiaFailed || got.RequestedBy != nvidiaFollowUp {
		t.Errorf("the run that ended: %s, asked for by %s", got.Step, got.RequestedBy)
	}
}

// Two jobs of a provider whose smoke-test network has one address. The process of the first dies in the middle: its lock is free at
// once, its lease and its VM are still there. The second waits, whoever takes it, until the first has been taken up again or cleaned up.
func TestPGNvidiaOneAddress(t *testing.T) {
	for _, attempts := range []int{1, 3} { // the first is taken up again; or it was its last attempt, and it is cleaned up
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			s, r, x, pv, _ := nvidiaPG(t)
			ctx, jobs := context.Background(), s.Jobs
			pv.vms[9320] = &smokeVM{node: "pve2", template: true, cfg: maps.Clone(pv.vms[9300].cfg)}
			recs, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
			if err != nil || len(recs) != 2 {
				t.Fatal(recs, err)
			}
			exec := func(q string) {
				t.Helper()
				if _, err := s.DB.Pool.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			var first *durablejobs.Job
			for range attempts {
				if first, err = jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.TemplateUpdateNvidia}); err != nil || first == nil {
					t.Fatal(first, err)
				}
				p, _ := DecodeNvidiaPayload(first.Payload)
				start := len(pv.ran)
				if err := x.Run(ctx, first.ID, p, &testDies{jobFence: &jobFence{store: jobs, job: first, lost: func() bool { return false }}, dead: func() bool { return len(pv.ran) == start+2 }}); !errors.Is(err, ErrStopped) {
					t.Fatal(err)
				}
				if first.Attempts < attempts {
					exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
				}
			}
			second := recs[0].ID
			if second == first.ID {
				second = recs[1].ID
			}
			state := func(id string) string {
				j, err := jobs.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("%s %d %s", j.State, j.Attempts, j.LastError)
			}
			if did, err := r.RunOnce(ctx); !did || err != nil || state(second) != "pending 0 smoke_address_taken" {
				t.Fatalf("%v %v: %s", did, err, state(second))
			}
			// Its lease ends, and the second is due again: with the first taken up it comes after it, and with the first dead the look that
			// sees the address taken cleans up.
			exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
			exec(`UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
			for range 4 {
				if _, err := r.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
			}
			a, _ := s.Nvidia.LoadNvidia(ctx, first.ID)
			b, _ := s.Nvidia.LoadNvidia(ctx, second)
			if len(pv.together) != 0 || !b.offered(pv.rows()) || a.offered(pv.rows()) != (attempts == 1) || !a.done() && !a.Cleaned {
				t.Fatalf("started %v; the first %s %s, the second %s %s", pv.together, a.Step, a.Code, b.Step, b.Code)
			}
			// Both are over and their VMs gone. No later job asks for them again, or it would wait whenever a node does not answer.
			if vms, err := s.SmokeVMs(ctx, "another", SmokePayload{ServiceID: "svc-pve", Network: x.Network}); err != nil || len(vms) != 0 {
				t.Errorf("still looked for: %+v %v", vms, err)
			}
		})
	}
}

// SmokeVMs sees the test VM of an import's smoke test too, and of another provider or address none.
func TestPGSmokeVMs(t *testing.T) {
	s, _, _, _, _ := nvidiaPG(t)
	ctx := context.Background()
	p := smokePayloadFor("os")
	for id, change := range map[string]func(*SmokeReceipt){
		"runs": func(*SmokeReceipt) {}, "ended": func(r *SmokeReceipt) { r.Step = SmokeFinished }, "elsewhere": func(r *SmokeReceipt) { r.Payload.ServiceID = "other" },
		"other address": func(r *SmokeReceipt) { r.Payload.Network.IP = "192.0.2.51/24" }, "mine": func(*SmokeReceipt) {}, "no VM yet": func(r *SmokeReceipt) { r.VMID = 0 },
	} {
		r := SmokeReceipt{ID: id, Payload: p, Step: SmokeBooting, VMID: 9250}
		change(&r)
		if err := s.Smokes.SaveSmoke(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SmokeVMs(ctx, "mine", p)
	if err != nil || !slices.Equal(got, []SmokeVM{{ID: "runs", Node: "pve1", VMID: 9250}}) {
		t.Fatalf("%+v %v", got, err)
	}
}

// A withdraw of the plain image's import and the publish of the image made from it do not run at the same time, and one that is
// blocklisted counts as withdrawn whatever its tags say.
func TestPGHoldImport(t *testing.T) {
	s, _, _, _, _ := nvidiaPG(t)
	ctx := context.Background()
	p := testPayload([]byte("q"))
	if err := s.Receipts.Save(ctx, &Receipt{ID: testJob, Payload: p, Step: StepSucceeded, VMID: 9300}); err != nil {
		t.Fatal(err)
	}
	release, withdrawn, err := s.HoldImport(ctx, digestPrefix(p.Digest))
	if err != nil || withdrawn {
		t.Fatal(withdrawn, err)
	}
	if unlock, err := s.lockDigest(ctx, p.Digest); err == nil {
		unlock()
		t.Error("a withdraw gets the lock")
	}
	release()
	unlock, err := s.lockDigest(ctx, p.Digest)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() {
		_, err := s.Receipts.Block(ctx, BlockedDigest{Digest: p.Digest, Reason: "it is bad", At: time.Now()})
		if unlock(); err != nil {
			t.Error(err)
		}
	})
	if release, withdrawn, err = s.HoldImport(ctx, digestPrefix(p.Digest)); err != nil || !withdrawn {
		t.Fatalf("after the withdraw that it waited for: %v %v", withdrawn, err)
	}
	release()
	if release, withdrawn, err = s.HoldImport(ctx, "0123456789ab"); err != nil || withdrawn {
		t.Fatal(withdrawn, err)
	}
	release()
}

// One plain image of several cannot be used: no job is queued for the others either.
func TestPGNvidiaAllOrNothing(t *testing.T) {
	s, _, _, pv, _ := nvidiaPG(t)
	ctx := context.Background()
	pv.vms[9320] = &smokeVM{node: "pve2", template: true, cfg: maps.Clone(pv.vms[9300].cfg)}
	delete(pv.vms[9320].cfg, "name")
	recs, err := s.EnqueueNvidia(ctx, "svc-pve", pv.rows(), []string{"ubuntu-2604"}, true, "admin")
	all, _ := s.Nvidia.NvidiaOf(ctx, "svc-pve")
	if err == nil || !strings.Contains(err.Error(), "VM 9320") || recs != nil || len(all) != 1 {
		t.Fatalf("%v %v, %d records", recs, err, len(all))
	}
}
