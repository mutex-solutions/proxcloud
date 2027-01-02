package metal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func hostInstallBench(t *testing.T) (*bench, metal.HostApproval, *bytes.Buffer) {
	t.Helper()
	b, in, log := hostBench(t)
	media, site := metal.HostMediaForTest(t, true)
	b.runner.HostMedia, b.runner.Hosts = media, &site
	b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdb", Serial: "data", Size: 2 << 40},
		ironic.Disk{Name: "/dev/sdc", Serial: "disk*", Size: 1 << 40})
	submitHost(t, b, in)
	b.drain()
	h := readHost(t, b)
	if h.State != metal.HostChecked {
		t.Fatalf("not checked: %+v", h)
	}
	b.engine.calls = nil
	return b, metal.HostApproval{Serial: in.Serial, RootDisk: "new-disk", Check: h.Found.Check}, log
}

func (b *bench) approve(in metal.HostApproval) metal.Host {
	b.t.Helper()
	h, changed, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "approver")
	if err != nil || !changed || h.State != metal.HostInstalling || h.ApprovedBy != "approver" || h.ApprovedAt == nil || h.RootDisk != in.RootDisk || h.Step != "host_install_enroll" {
		b.t.Fatalf("approval: %+v, %t, %v", h, changed, err)
	}
	return h
}

func (b *bench) noInstall() {
	b.t.Helper()
	for _, c := range b.engine.calls {
		if c == "insert" || strings.HasPrefix(c, "boot ") || c == "power on" {
			b.t.Fatalf("unsafe request: %v", b.engine.calls)
		}
	}
}

// Take the next step from durable state only, even after losing a lease inside an engine request.
func (b *bench) hostStep() {
	b.t.Helper()
	restartHostRunner(b)
	if did, err := b.runner.RunOnce(b.ctx); !did || err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
		b.t.Fatalf("host step: %t, %v", did, err)
	}
}

func (b *bench) hostPower(power string) {
	b.engine.power = power
	b.engine.sync()
}

func (b *bench) ageWork(key, age string) {
	b.t.Helper()
	b.exec(`UPDATE metal_maintenance SET work=jsonb_set(work,ARRAY[$1::text],to_jsonb(now()-$2::text::interval),false) WHERE ended_at IS NULL`, key, age)
}

func (b *bench) ageStep(age string) {
	b.t.Helper()
	b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{since}',to_jsonb(now()-$1::text::interval)) WHERE ended_at IS NULL`, age)
}

func (b *bench) hostStopped(reason string) {
	b.t.Helper()
	_, m := b.drain()
	h := readHost(b.t, b)
	if h.State != metal.HostStopped || h.InstalledAt != nil || !strings.Contains(h.Reason, reason) || m.EndedAt == nil || m.Step != "quarantined" || b.engine.boots > 1 {
		b.t.Fatalf("not stopped for %q: %+v, %+v, calls %v", reason, h, m, b.engine.calls)
	}
	if b.engine.image != "" {
		b.answers(404, "GET", b.engine.image, "")
	}
}

type unreadableFleet struct{}

func (unreadableFleet) Read(context.Context) ([]metal.Member, error) {
	return nil, fmt.Errorf("%w: cannot read members", metal.ErrUnread)
}

func TestHostApprovalRefusals(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	refused := func(in metal.HostApproval, reason string) {
		t.Helper()
		if _, changed, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "operator"); changed || err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("approval: %t %v, want %q", changed, err, reason)
		}
		if h := readHost(t, b); h.State != metal.HostChecked || h.ApprovedAt != nil || h.RootDisk != "" || h.Step != "" {
			t.Fatalf("refusal changed host: %+v", h)
		}
		b.drain()
		b.noInstall()
	}
	bad := in
	bad.Serial += " "
	refused(bad, "typed chassis serial")
	bad = in
	bad.Check--
	refused(bad, "latest check")
	for _, disk := range []string{"missing", "disk*", "NEW-DISK"} {
		bad = in
		bad.RootDisk = disk
		refused(bad, "literal serial")
	}
	fleet := b.runner.Fleet.(testFleet)
	b.runner.Fleet = unreadableFleet{}
	refused(in, "cannot read members")
	b.runner.Fleet = fleet
	fleet[0].Disks = []pve.NodeDisk{{Serial: "DATA"}}
	refused(in, "belongs to Proxmox member")
	fleet[0].Disks = nil
	good := b.runner.HostMedia
	b.runner.HostMedia, _ = metal.HostMediaForTest(t, false)
	refused(in, "answer marker")
	b.runner.HostMedia = good
	b.exec(`UPDATE metal_fence SET closed_at=now()`)
	refused(in, "database was restored")
	if err := os.Remove(b.runner.Hosts.ISO); err != nil {
		t.Fatal(err)
	}
	refused(in, "install image is missing")
}

func TestHostApprovalChecksAgainUnderLock(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	members := b.runner.Fleet.(testFleet)
	b.runner.Fleet = fleetFunc(func() []metal.Member {
		b.runner.Fleet = members
		if _, err := b.runner.RecheckHost(b.ctx, b.m.ID, "operator"); err != nil {
			t.Fatal(err)
		}
		return members
	})
	if _, changed, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "operator"); changed || !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("raced recheck: %t, %v", changed, err)
	}
	b.drain()
	b.noInstall()
	in.Check = readHost(t, b).Found.Check
	out := make(chan bool, 2)
	for range 2 {
		go func() {
			h, changed, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "operator")
			if err != nil || h.Step != "host_install_enroll" {
				t.Errorf("concurrent approval: %+v, %v", h, err)
			}
			out <- changed
		}()
	}
	if <-out == <-out {
		t.Fatal("exactly one approval must start the installation")
	}
}

func TestHostInstallBeforeInsert(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*bench)
	}{
		{"disk added", "disks or their sizes", func(b *bench) { b.engine.disks = append(b.engine.disks, ironic.Disk{Serial: "extra"}) }},
		{"disk missing", "disks or their sizes", func(b *bench) { b.engine.disks = b.engine.disks[:2] }},
		{"disk swapped", "disks or their sizes", func(b *bench) { b.engine.disks[0].Serial = "substitute" }},
		{"size", "disks or their sizes", func(b *bench) { b.engine.disks[1].Size++ }},
		{"different chassis", "chassis serial", func(b *bench) { b.engine.serial = "other" }},
		{"different MAC", "MAC is missing", func(b *bench) { b.engine.mac = "02:00:00:00:00:02" }},
		{"member", "belongs to Proxmox member", func(b *bench) { b.runner.Fleet.(testFleet)[0].Disks = []pve.NodeDisk{{Serial: "data"}} }},
		{"unreadable", "cannot read members", func(b *bench) { b.runner.Fleet = unreadableFleet{} }},
		{"member after inspection", "belongs to Proxmox member", func(b *bench) {
			b.until("host_install_insert")
			b.runner.Fleet.(testFleet)[0].Disks = []pve.NodeDisk{{Serial: "new-disk"}}
		}},
		{"on", "server is on", func(b *bench) { b.engine.power = "power on" }},
		{"changed BMC", "enrolled BMC", func(b *bench) {
			b.until("host_install_insert")
			b.engine.node["driver_info"].(map[string]any)["redfish_address"] = "https://other.example"
		}},
		{"changed image", "install image", func(b *bench) {
			b.until("host_install_insert")
			if err := os.WriteFile(b.runner.Hosts.ISO, []byte("changed"), 0o600); err != nil {
				b.t.Fatal(err)
			}
		}},
		{"wrong assignment", "record of this machine was changed", func(b *bench) {
			b.until("host_install_clear")
			b.engine.node["instance_uuid"] = "55555555-5555-4555-8555-555555555555"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, in, _ := hostInstallBench(t)
			b.approve(in)
			b.until("host_install_inspect")
			tc.change(b)
			b.hostStopped(tc.reason)
			b.noInstall()
			if (tc.name == "on" || tc.name == "changed BMC" || tc.name == "different chassis") && slices.Contains(b.engine.calls, "power off") {
				t.Fatalf("sent power request to unverified server: %v", b.engine.calls)
			}
		})
	}
	b, in, _ := hostInstallBench(t)
	b.approve(in)
	b.until("host_install_insert")
	b.exec(`UPDATE metal_fence SET closed_at=now()`)
	b.hostStep()
	if h := readHost(t, b); !strings.Contains(h.WaitingFor, "database was restored") {
		t.Fatalf("not held by fence: %+v", h)
	}
	b.noInstall()
}

func TestHostMemberBeforeInstallerBoot(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	b.approve(in)
	b.until("host_install_boot")
	b.runner.Fleet.(testFleet)[0].Disks = []pve.NodeDisk{{Serial: in.RootDisk}}
	b.hostStopped("belongs to Proxmox member")
	for _, call := range b.engine.calls {
		if strings.HasPrefix(call, "power ") || strings.HasPrefix(call, "boot ") {
			t.Fatalf("changed power or boot device after a member claimed the disk: %v", b.engine.calls)
		}
	}
}

func TestHostInstallRetriesUnreadMembers(t *testing.T) {
	b, in, log := hostInstallBench(t)
	approved := b.approve(in)
	fleet := b.runner.Fleet
	for _, step := range []string{"host_install_insert", "host_install_boot"} {
		b.until(step)
		b.engine.calls = nil
		log.Reset()
		b.runner.Fleet = unreadableFleet{}
		b.hostStep()
		h := readHost(t, b)
		if h.State != metal.HostInstalling || h.Step != step || h.WaitingFor == "" || h.ApprovedAt == nil || !h.ApprovedAt.Equal(*approved.ApprovedAt) || h.Found == nil || h.Found.Check != in.Check {
			t.Fatalf("approval or step was lost during an unread member check: %+v", h)
		}
		if !strings.Contains(log.String(), "cannot read members") {
			t.Fatal("the retry did not log why the inventory was unreadable")
		}
		b.noInstall()
		b.runner.Fleet = fleet
	}
	b.until("host_install_run")
	if b.engine.boots != 1 {
		t.Fatalf("installer boots after recovery: %d", b.engine.boots)
	}
}

func TestHostInstall(t *testing.T) {
	b, in, log := hostInstallBench(t)
	h := b.approve(in)
	if repeat, changed, err := b.runner.ApproveHost(b.ctx, h.ID, in, "other"); err != nil || changed || repeat.ApprovedBy != h.ApprovedBy || !repeat.ApprovedAt.Equal(*h.ApprovedAt) {
		t.Fatalf("repeat: %+v %t %v", repeat, changed, err)
	}
	other := in
	other.RootDisk = "data"
	if _, _, err := b.runner.ApproveHost(b.ctx, h.ID, other, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("changed approval: %v", err)
	}
	var hash string
	var approved bool
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT root_hash,approval->'disks'=found->'disks' AND approval->'check'=found->'check' AND approval->>'serial'=$2 AND approval->>'root_disk'=$3 FROM metal_hosts WHERE machine_id=$1`, h.ID, in.Serial, in.RootDisk).Scan(&hash, &approved); err != nil || !approved || hash == "" {
		t.Fatalf("approval not saved: %v", err)
	}
	_, job := b.read()
	url := b.runner.HostMedia.URL(h.ID, job.Generation)
	b.answers(404, "GET", url, "")
	slices.Reverse(b.engine.disks)
	b.engine.disks[2].Name = "/dev/sdd"
	b.engine.media = true // clear an earlier disc
	var lostPower, lostDelete bool
	b.engine.step = func() {
		if !lostPower && slices.Contains(b.engine.calls, "power on") || !lostDelete && count(b.engine.calls, "delete") == 2 {
			lostPower = true
			lostDelete = b.engine.node == nil
			b.exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
		}
	}
	b.engine.finished = func() {
		w := b.http("GET", b.engine.image, "")
		if w.Code != 200 || w.Body.Len() != 32<<10 {
			t.Errorf("installer got %d, %d bytes", w.Code, w.Body.Len())
			return
		}
		answer := w.Body.String()[1024 : 1024+16<<10]
		for _, value := range []string{`fqdn = "new-node.pve.example"`, `cidr = "198.51.100.8/24"`, `filter.ID_NET_NAME_MAC = "*020000000102"`, `filter.ID_SERIAL_SHORT = "new-disk"`, `root-password-hashed = "` + hash + `"`} {
			if !strings.Contains(answer, value) {
				t.Error("installer got the wrong answer")
			}
		}
	}
	for range 40 {
		if h := readHost(t, b); h.Step == "host_install_run" {
			break
		}
		b.hostStep()
	}
	if b.engine.boots != 1 || !lostPower || url != b.engine.image {
		t.Fatalf("installer start: %v", b.engine.calls)
	}
	first := b.answers(206, "GET", url, "bytes=1000-2000")
	restartHostRunner(b)
	var err error
	b.runner.HostMedia, err = metal.NewHostMedia(*b.runner.Hosts, "platform-key")
	if err != nil {
		t.Fatal(err)
	}
	if first != b.answers(206, "GET", url, "bytes=1000-2000") || !strings.Contains(first, hash) {
		t.Fatal("replicas did not serve the same answer")
	}
	b.answers(404, "GET", b.runner.HostMedia.URL("other", job.Generation), "")
	b.answers(404, "GET", b.runner.HostMedia.URL(h.ID, in.Check), "")
	rental := isoBench(t)
	l := rental.orderISO("rental")
	rental.until("install_iso_run")
	b.answers(404, "GET", rental.engine.image, "")
	router := chi.NewRouter()
	p := &project.Handler{}
	router.Route("/api/v1", p.Routes)
	request := func(method, url string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, url, nil))
		if w.Code != status || status == 200 && (w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Accept-Ranges") != "bytes") {
			t.Fatalf("%s: %d, want %d", method, w.Code, status)
		}
	}
	request("GET", url, 404)
	p.SetMetalHosts(b.runner)
	request("GET", url, 200)
	request("HEAD", url, 200)
	request("POST", rental.runner.ISO.FinishURL(l.ID), 404)
	b.engine.away = true
	b.ageStep("20 minutes")
	b.ageWork("installerStarted", "20 minutes")
	b.hostStep()
	b.engine.away = false
	b.hostPower("power off")
	b.hostStep()
	b.ageWork("offSince", "61 seconds")
	b.hostPower("power on")
	b.hostStep()
	b.hostPower("power off")
	b.hostStep()
	b.hostStep()
	if got := readHost(t, b); got.Step != "host_install_run" || !b.engine.media {
		t.Fatalf("accepted a single off reading: %+v", got)
	}
	b.ageWork("offSince", "61 seconds")
	b.hostStep()
	b.answers(404, "GET", url, "")
	for range 20 {
		if readHost(t, b).State == metal.HostInstalled {
			break
		}
		b.hostStep()
	}
	done := readHost(t, b)
	_, job = b.read()
	if done.State != metal.HostInstalled || done.InstalledAt == nil || done.BMCAddress != "" || job.EndedAt == nil || job.Step != "host_installed" || !lostDelete {
		t.Fatalf("not installed: %+v, %+v", done, job)
	}
	want := []string{"delete", "manage", "inspect", "eject", "insert", "boot cdrom", "power on", "eject", "boot disk", "power on", "delete"}
	if b.engine.power != "power on" || b.engine.node != nil || b.engine.media || b.engine.boots != 1 || !slices.Equal(b.engine.calls, want) {
		t.Fatalf("wrong final state: %v", b.engine.calls)
	}
	b.answers(404, "GET", url, "")
	if _, _, err := b.runner.ApproveHost(b.ctx, h.ID, in, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("installed twice: %v", err)
	}
	var cleared bool
	var saved string
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT bmc_address='' AND bmc_username='' AND bmc_secret='' AND root_hash='',to_jsonb(h)::text||to_jsonb(m)::text||
(SELECT string_agg(j::text,' ') FROM metal_maintenance j)||(SELECT string_agg(d::text,' ') FROM durable_job d)
FROM metal_hosts h JOIN metal_machines m ON h.machine_id=m.id WHERE m.id=$1`, h.ID).Scan(&cleared, &saved); err != nil || !cleared {
		t.Fatalf("credentials were not forgotten: %v", err)
	}
	out, err := json.Marshal([]metal.Host{h, done})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{hash, hostLogin, bmcPassword, "/metal/iso/"} {
		if strings.Contains(saved+string(out)+log.String(), secret) {
			t.Fatal("credentials or ISO URL in job, host, log or database")
		}
	}
}

func TestHostInstallStops(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*bench)
	}{
		{"no end", "took longer than 1h30m", func(b *bench) { b.ageStep("91 minutes") }},
		{"early off", "did not start or found no disk", func(b *bench) {
			b.ageWork("installerStarted", "1 minute")
			b.hostPower("power off")
		}},
		{"stuck drive", "BMC to eject", func(b *bench) {
			b.ageWork("installerStarted", "10 minutes")
			b.hostPower("power off")
			b.hostStep()
			b.ageWork("offSince", "61 seconds")
			b.until("host_install_eject")
			b.engine.step = func() { b.engine.media = true }
			b.hostStep()
			b.ageStep("16 minutes")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, in, _ := hostInstallBench(t)
			b.approve(in)
			b.until("host_install_run")
			tc.change(b)
			b.hostStopped(tc.reason)
			if b.engine.power != "power off" || count(b.engine.calls, "power on") != 1 || slices.Contains(b.engine.calls, "boot disk") {
				t.Fatalf("unsafe restart: %v", b.engine.calls)
			}
		})
	}
}

func TestHostInstallLostBootRequest(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	b.approve(in)
	b.until("host_install_inspect")
	b.ageWork("powerAsked", "10 minutes")
	b.hostStep()
	if h := readHost(t, b); h.Step != "host_install_enroll" {
		t.Fatalf("stale power reading did not restart the install inspection: %+v", h)
	}
	b.until("host_install_boot")
	b.hostStep()
	// Accepted but not acted upon: the engine keeps reporting off.
	b.engine.soon, b.engine.node["reservation"] = nil, nil
	for range 3 {
		b.hostStep()
	}
	if h := readHost(t, b); h.Step != "host_install_boot" || count(b.engine.calls, "power on") != 1 {
		t.Fatalf("did not wait for the one request: %+v, %v", h, b.engine.calls)
	}
	b.ageWork("sent", "3 minutes")
	b.hostStopped("it is not known whether the installer ran: check again")
	if b.engine.boots != 0 || count(b.engine.calls, "power on") != 1 {
		t.Fatalf("retried a lost start: %v", b.engine.calls)
	}
}

// The databases of the portal and the engine went back to the same moment, and the server has become a member since: the
// marks agree, so the fence is open and the saved step would run. docs/metal-hosts.md has the operator read the work first,
// in an API without the maintenance jobs, which asks neither the engine nor the BMC.
func TestRestoredHostWorkIsReadWithoutTheJobs(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	h := b.approve(in)
	b.until("host_install_boot")
	b.hostPower("power on")
	b.engine.calls, b.engine.away = nil, true

	off := metal.New(b.db) // no SetMaintainer, as in cmd/api with the jobs off
	r, err := off.Fence(b.ctx)
	if err != nil || r.Closed || len(r.Work) != 1 || r.Work[0].MachineID != h.ID || r.Work[0].Step != "host_install_boot" {
		t.Fatalf("report without the jobs: %+v, %v", r, err)
	}
	if got, err := off.Host(b.ctx, h.ID); err != nil || got.Step != "host_install_boot" || len(b.engine.calls) != 0 {
		t.Fatalf("host without the jobs: %+v, %v, sent %v", got, err, b.engine.calls)
	}

	b.engine.away = false
	restartHostRunner(b)
	b.fenced(false) // with the jobs the work goes on at once, here to a power-off
}

func TestHostInstallUnknownBootNeedsFreshApproval(t *testing.T) {
	b, in, _ := hostInstallBench(t)
	b.approve(in)
	b.until("host_install_boot")
	// The engine accepts the request. The portal never sees the running installer.
	b.engine.finished = func() { b.engine.power, b.engine.node["power_state"] = "power off", "power off" }
	b.hostStep()
	b.ageWork("sent", "1 hour")
	b.hostStep()
	b.hostStopped("it is not known whether the installer ran: check again")
	if b.engine.boots != 1 || count(b.engine.calls, "power on") != 1 || count(b.engine.calls, "boot cdrom") != 1 {
		t.Fatalf("started installer again: %v", b.engine.calls)
	}
	if _, _, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "approver"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("approved a stopped host: %v", err)
	}
	if _, err := b.runner.RecheckHost(b.ctx, b.m.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	b.drain()
	if _, _, err := b.runner.ApproveHost(b.ctx, b.m.ID, in, "approver"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("old check worked: %v", err)
	}
	in.Check = readHost(t, b).Found.Check
	b.approve(in)
	if b.engine.boots != 1 {
		t.Fatal("recheck started the ISO")
	}
}
