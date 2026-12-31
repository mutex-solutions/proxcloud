package templateupdates

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

type runnerSmokeFake struct {
	*smokePVE
	clones              []pve.CloneOpts
	shared, brokenGuest bool
	halfRead            bool // the launcher read an empty file
	handoffs            int
	written             string
	canaryRead          bool
	looks               int
}

func (p *runnerSmokeFake) DetectStorage(context.Context) (map[string]pve.StorageCapability, error) {
	return map[string]pve.StorageCapability{"local-zfs": {Type: "zfspool", Shared: p.shared, LinkedClone: true, Content: []string{"images"}, Nodes: map[string]pve.StorageNodeState{"pve1": {Active: true}}}}, nil
}
func (p *runnerSmokeFake) CloneVM(ctx context.Context, n string, id int, o pve.CloneOpts) (pve.UPID, error) {
	p.clones = append(p.clones, o)
	return p.smokePVE.CloneVM(ctx, n, id, o)
}
func (p *runnerSmokeFake) GuestRun(ctx context.Context, n string, id int, d time.Duration, args ...string) (int, string, string, error) {
	v := p.vms[id]
	switch {
	case args[0] == "/usr/bin/mv":
		if p.handoffs != 0 || p.written == "" || !slices.Equal(args[1:], []string{"-T", "/run/pc-runner/jit.new", "/run/pc-runner/jit"}) {
			return 0, "", "", fmt.Errorf("unexpected handoff %q", args)
		}
		p.handoffs++
		p.canaryRead = !p.halfRead
		v.running = p.canaryRead // a launcher that failed powers off at once
		return 0, "", "", nil
	case args[0] == "/usr/bin/test" && p.handoffs == 1 && v.running:
		p.looks++
		if p.looks == 1 {
			return 0, "", "", errors.New("agent busy")
		}
		v.running = false // it was the last look: the launcher ends and the VM powers off
		if args[2] != "/run/pc-runner/canary-read" || !p.canaryRead {
			return 1, "", "", nil
		}
		return 0, "", "", nil
	case p.handoffs != 0:
		return 0, "", "", errors.New("guest called after handoff")
	}
	if args[0] == "/usr/local/libexec/pc-runner-check" {
		if p.brokenGuest {
			return 1, "", "", nil
		}
		return 0, "", "", nil
	}
	return p.smokePVE.GuestRun(ctx, n, id, d, args...)
}
func (p *runnerSmokeFake) GuestWriteFile(_ context.Context, n string, id int, path, content string) error {
	v := p.vms[id]
	// Under its own name the launcher would start on a file that Proxmox has not filled yet.
	if p.handoffs != 0 || len(p.clones) != 2 || p.clones[1].Full || v == nil || v.node != n || !v.running || path != "/run/pc-runner/jit.new" || content != "pc-smoke-only-v1" {
		return errors.New("unexpected handoff")
	}
	p.written = content
	return nil
}

func TestRunnerImageRequiresBothClonesAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		shared, bad, foreign bool
		clones               int
		pass                 bool
		code                 string
	}{{"approval removed after enqueue", false, false, false, 0, false, SmokeRunnerUnapproved}, {"qualified fixture", false, false, false, 2, true, ""}, {"shared storage", true, false, false, 0, false, "runner_store_unsupported"}, {"missing timer or launcher", false, true, false, 2, false, "runner_guest_check"}, {"canary not read", false, false, false, 2, false, "runner_canary_unread"}, {"inherited NIC", false, false, true, 0, false, "runner_template_shape"}} {
		t.Run(tc.name, func(t *testing.T) {
			x, base, rec, p := smokeSetup(t, "os")
			p.OS = pve.RunnerImageSlug
			p.Package = "proxcloud-vm-" + p.OS
			p.Tag = p.OS + "-os-" + p.BuildVersion + "-aaaaaaaaaaaa"
			r := rec.m[smokeJob]
			r.Payload = p
			rec.m[smokeJob] = r
			cfg := base.vms[9300].cfg
			cfg["name"], cfg["scsihw"], cfg["ide2"], cfg["boot"] = TemplateName(p.importPayload()), "virtio-scsi-single", "local-zfs:vm-9300-cloudinit,media=cdrom", "order=scsi0"
			if tc.foreign {
				cfg["net0"] = "virtio,bridge=tenant"
			}
			base.osID, base.osVersion = "ubuntu", "24.04"
			base.cloneHook = func(id int) { base.vms[id].cfg["smbios1"] = "uuid=dc335c82-8b97-4993-8ea2-d004f7eb9acf" }
			pv := &runnerSmokeFake{smokePVE: base, shared: tc.shared, brokenGuest: tc.bad, halfRead: tc.code == "runner_canary_unread"}
			x.PVE = pv
			x.RunnerImageDigest = p.Digest
			if tc.code == SmokeRunnerUnapproved {
				// The job had started before the restart: its VM still goes, and no other one is made.
				x.RunnerImageDigest = ""
				base.vms[9301] = &smokeVM{node: "pve1", running: true, cfg: pve.VMConfig{"name": SmokeVMName(smokeJob), "pool": pve.TemplatePool, "tags": "proxcloud;pc-tu-smoke;" + SmokeOwnerTag(smokeJob)}}
				r.Step, r.VMID = SmokeBooting, 9301
				rec.m[smokeJob] = r
			}
			if err := x.Run(t.Context(), smokeJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
				t.Fatal(err)
			}
			got, _ := rec.LoadSmoke(t.Context(), smokeJob)
			if runnerSmokePassed(got) != tc.pass || got.Code != tc.code || !got.Cleaned || len(pv.clones) != tc.clones || len(testVMsLeft(base)) != 0 || (pv.handoffs == 1) != (tc.pass || pv.halfRead) {
				t.Fatalf("receipt=%+v clones=%v handoffs=%d", got, pv.clones, pv.handoffs)
			}
			if len(pv.clones) == 2 && (!pv.clones[0].Full || pv.clones[0].Storage != p.DiskStorage || pv.clones[1].Full || pv.clones[1].Storage != "" || base.lastConfig["sshkeys"] != "" || !strings.Contains(base.lastConfig["smbios1"], "uuid=dc335c82")) {
				t.Fatal("wrong clone or boot configuration", pv.clones, base.lastConfig)
			}
			if tc.pass {
				got.Cleaned = false
				if runnerSmokePassed(got) {
					t.Fatal("uncleaned receipt accepted")
				}
				got.Cleaned = true
				got.Checks.RunnerLinked = false
				if runnerSmokePassed(got) {
					t.Fatal("ordinary smoke accepted")
				}
			}
		})
	}
}

func TestRunnerImagePrivateLifecycle(t *testing.T) {
	p := smokePayloadFor("os").importPayload()
	p.OS = pve.RunnerImageSlug
	p.Tag = p.OS + "-os-" + p.BuildVersion + "-aaaaaaaaaaaa"
	if _, ok := ParseTag(p.Tag); !ok {
		t.Fatal("runner contract refused")
	}
	if _, ok := ParseTag(strings.Replace(p.Tag, "-os-", "-k8s-1.35.1-", 1)); ok {
		t.Fatal("accepted Kubernetes runner")
	}
	row := pve.ClusterResource{Type: "qemu", Node: p.Node, Pool: pve.TemplatePool, VMID: 9300, MaxDisk: 20 << 30, Template: 1, Tags: TemplateTags(p)}
	for i, tags := range []string{row.Tags, publishedTags(row.Tags+";pc-public;pc-img-unrelated", p), withdrawnTags(publishedTags(row.Tags, p))} {
		row.Tags = tags
		rows := []pve.ClusterResource{row}
		_, usable := pve.RunnerTemplate(rows, p.Node)
		if usable != (i == 1) || len(pve.DiscoverTemplates(rows)) != 0 || importPublished(row, p) != usable || hasTagValue(tags, pve.TagTemplatePub) {
			t.Fatal(i, tags)
		}
	}
	if runnerReleaseAllowed("", "") || runnerReleaseAllowed("", dg('f')) {
		t.Fatal("unreviewed digest enabled")
	}
	s := Service{VMEnabled: true}
	if _, err := s.EnqueueVM(t.Context(), VMRequest{Package: "proxcloud-vm-" + p.OS, Digest: dg('f'), ConfirmDigest: dg('f')}, "operator"); err == nil {
		t.Fatal("unreviewed image enqueued")
	}
}

// The digest the operator approved, and only that one, passes the import gate and the import job. No site record is needed for it.
func TestRunnerImageImportNeedsTheApprovedDigest(t *testing.T) {
	approved := dg('9')
	s := Service{VMEnabled: true, RunnerImageDigest: approved}
	if _, err := s.catalogGate(t.Context(), runnerPackage, dg('9')); err != nil {
		t.Fatalf("approved runner image refused: %v", err)
	}
	for pkg, d := range map[string]string{runnerPackage: dg('8'), "proxcloud-vm-unknown": dg('9')} {
		if _, err := s.catalogGate(t.Context(), pkg, d); err == nil {
			t.Fatalf("%s %s passed", pkg, d)
		}
	}
	for _, ok := range []bool{true, false} {
		x, _, _, rec, p := setup(t)
		p.OS, p.Package, p.Tag = pve.RunnerImageSlug, runnerPackage, pve.RunnerImageSlug+"-os-20261111000000-aaaaaaaaaaaa"
		r := rec.m[testJob]
		r.Payload = p
		rec.m[testJob] = r
		if ok {
			x.RunnerImageDigest = approved
		}
		err := x.Run(t.Context(), testJob, p, &testFence{epoch: 1, budget: -1})
		if (err == nil) != ok || isPermanent(err) == ok {
			t.Fatalf("approved=%t: %v", ok, err)
		}
	}
}

// With a verified public catalog that does not list the runner image, a site without a GitHub token is offered exactly the
// digest that the operator approved, by digest from the public package: never the newest tag, and no longer once the
// publisher withdraws it. The OS lines stay what they are.
func TestPGRunnerImageIsOfferedByItsApprovedDigestAlone(t *testing.T) {
	db, jobs := pgFixture(t)
	ctx := t.Context()
	svc, _ := pgService(t, db, jobs)
	reg := &catalogLineRegistry{}
	publish := func(build string) string {
		raw, sums, disk := goldenAs(t, pve.RunnerImageSlug, build, "https://cloud-images.ubuntu.com/releases/noble/release-20261213/ubuntu-24.04-server-cloudimg-amd64.img")
		outer := artifactManifest(raw, sums, disk, false)
		oci, err := json.Marshal(outer)
		if err != nil {
			t.Fatal(err)
		}
		reg.add(runnerPackage, catalogDigest(oci), "2026-12-31T00:00:00Z", ImageTagFor(pve.RunnerImageSlug, "os", "", build, strings.Repeat("a", 40)), outer, raw, sums)
		return catalogDigest(oci)
	}
	reviewed, newer := publish("20261230120000"), publish("20261231120000")
	store, _ := withdrawStore(t, db)
	initial, _ := catalogExample(t, "20261212110000")
	if _, err := store.accept(ctx, initial); err != nil {
		t.Fatal(err)
	}
	svc.Catalog = noCatalogFetch(store)
	svc.Token = func(context.Context) (string, string, error) { return "", "", nil }
	svc.SetRegistryFactory(func(string) (Registry, error) { return reg, nil })
	offered := func(approved string) (runner []VMLine, others int) {
		t.Helper()
		svc.RunnerImageDigest = approved
		d, err := svc.Discover(ctx, nil, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range d.VM {
			if line.Package == runnerPackage {
				runner = append(runner, line)
			} else {
				others++
			}
		}
		if reg.listed != 0 {
			t.Fatal("the versions of a package were listed")
		}
		return runner, others
	}
	none, before := offered("")
	lines, others := offered(reviewed)
	if len(none) != 0 || len(lines) != 1 || lines[0].Latest == nil || lines[0].Latest.Digest != reviewed || lines[0].Latest.Info.BuildVersion != "20261230120000" || others != before {
		t.Fatalf("offered %+v (%d other lines, %d without the approval)", lines, others, before)
	}
	if lines, _ := offered(dg('e')); len(lines) != 1 || lines[0].Latest != nil || len(lines[0].Skipped) != 1 {
		t.Fatalf("an approved digest that the package does not have: %+v", lines)
	}
	svc.RunnerImageDigest = reviewed
	req := VMRequest{Package: runnerPackage, Digest: newer, ConfirmDigest: newer, ServiceID: strings.Repeat("svc", 40), Node: "pve1", ImportStorage: "nas-import", DiskStorage: "local-zfs"}
	if _, err := svc.EnqueueVM(ctx, req, "operator"); !errors.Is(err, ErrRefused) {
		t.Fatalf("newer digest that nobody approved: %v", err)
	}
	req.Digest, req.ConfirmDigest = reviewed, reviewed
	rec, err := svc.EnqueueVM(ctx, req, "operator")
	if err != nil || rec.Payload.OS != pve.RunnerImageSlug || rec.Payload.Digest != reviewed || rec.Payload.BuildVersion != "20261230120000" {
		t.Fatalf("import of the approved digest: %+v, %v", rec, err)
	}
	withdrawn, _ := withdrawFixture(t, "20261212130000")
	withdrawn.Document = mutate(t, withdrawn.Document, func(m map[string]any) {
		list := m["withdrawn"].([]any)
		w := list[len(list)-1].(map[string]any)
		w["package"], w["digest"] = runnerPackage, reviewed
	})
	withdrawn.Manifest = []byte(fmt.Sprintf("fixture:%x", sha256.Sum256(withdrawn.Document)))
	if _, err := store.accept(ctx, withdrawn); err != nil {
		t.Fatal(err)
	}
	if lines, _ := offered(reviewed); len(lines) != 0 {
		t.Fatalf("withdrawn digest still offered: %+v", lines)
	}
	_, err = svc.EnqueueVM(ctx, req, "operator")
	requireWithdrawnRefusal(t, err)
}

// The smoke button follows the approval: a staged runner image that is not approved (any more) offers none.
func TestRunnerImageSmokeActionNeedsTheApproval(t *testing.T) {
	p := smokePayloadFor("os").importPayload()
	p.OS, p.Package, p.Tag = pve.RunnerImageSlug, runnerPackage, pve.RunnerImageSlug+"-os-"+p.BuildVersion+"-aaaaaaaaaaaa"
	rec := Receipt{ID: testJob, Payload: p, Step: StepSucceeded, VMID: 9300}
	rows := map[string]ProviderRows{p.ServiceID: {readAt: time.Now(), Rows: []pve.ClusterResource{{Type: "qemu", Node: p.Node, Pool: pve.TemplatePool, VMID: 9300, Template: 1, Name: TemplateName(p), Tags: TemplateTags(p)}}}}
	for _, ok := range []bool{true, false} {
		s := &Service{VMEnabled: true}
		if ok {
			s.RunnerImageDigest = p.Digest
		}
		if st := s.stateOf(t.Context(), rec, rows, nil); st.State != StateStaged || st.Actions.Smoke != ok || !st.Actions.Withdraw {
			t.Errorf("approved=%t: %+v", ok, st)
		}
	}
}

// The operator removes the approval between the click and the job: a new test is refused, and the queued one ends without a clone.
func TestPGRunnerImageApprovalRemovedAfterSmokeEnqueue(t *testing.T) {
	db, jobs := pgFixture(t)
	x, base, _, sp := smokeSetup(t, "os")
	p := sp.importPayload()
	p.OS, p.Package, p.Tag = pve.RunnerImageSlug, runnerPackage, pve.RunnerImageSlug+"-os-"+p.BuildVersion+"-aaaaaaaaaaaa"
	s := &Service{DB: db, Jobs: jobs, Receipts: PGReceipts{DB: db}, Smokes: PGSmokes{DB: db}, VMEnabled: true, RunnerImageDigest: p.Digest}
	if err := s.Smokes.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Receipts.Save(t.Context(), &Receipt{ID: testJob, Kind: "vm", Payload: p, Step: StepSucceeded, VMID: 9300, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	queued, err := s.EnqueueSmoke(t.Context(), testJob, sp.Network, "operator", false)
	if err != nil {
		t.Fatal(err)
	}
	s.RunnerImageDigest = ""
	var le *LifecycleError
	if _, err := s.EnqueueSmoke(t.Context(), testJob, sp.Network, "operator", false); !errors.As(err, &le) || le.Status != 409 || le.Code != SmokeRunnerUnapproved {
		t.Fatalf("enqueue without the approval: %v", err)
	}
	pv := &runnerSmokeFake{smokePVE: base}
	x.PVE, x.Receipts, x.RunnerImageDigest = pv, s.Smokes, s.RunnerImageDigest
	r := &Runner{Store: jobs, Receipts: s.Receipts, Smokes: s.Smokes, Lease: 30 * time.Second, Log: slog.New(slog.DiscardHandler),
		BuildSmoke: func(context.Context, SmokePayload) (*SmokeExecutor, error) { return x, nil }}
	if did, err := r.RunOnce(t.Context()); !did || err != nil {
		t.Fatalf("did %v err %v", did, err)
	}
	got, err := s.Smokes.LoadSmoke(t.Context(), queued.ID)
	if err != nil || got == nil || got.Code != SmokeRunnerUnapproved || got.Result != SmokeFail || !got.Cleaned || len(pv.clones) != 0 || base.mutations != 0 {
		t.Fatalf("receipt %+v clones %v calls %v err %v", got, pv.clones, base.calls, err)
	}
}
