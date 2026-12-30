package templateupdates

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

type runnerSmokeFake struct {
	*smokePVE
	clones              []pve.CloneOpts
	shared, brokenGuest bool
	handoffs            int
}

func (p *runnerSmokeFake) DetectStorage(context.Context) (map[string]pve.StorageCapability, error) {
	return map[string]pve.StorageCapability{"local-zfs": {Type: "zfspool", Shared: p.shared, LinkedClone: true, Content: []string{"images"}, Nodes: map[string]pve.StorageNodeState{"pve1": {Active: true}}}}, nil
}
func (p *runnerSmokeFake) CloneVM(ctx context.Context, n string, id int, o pve.CloneOpts) (pve.UPID, error) {
	p.clones = append(p.clones, o)
	return p.smokePVE.CloneVM(ctx, n, id, o)
}
func (p *runnerSmokeFake) GuestRun(ctx context.Context, n string, id int, d time.Duration, args ...string) (int, string, string, error) {
	if p.handoffs != 0 {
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
	if p.handoffs != 0 || len(p.clones) != 2 || p.clones[1].Full || v == nil || v.node != n || !v.running || path != "/run/pc-runner/jit" || content != "pc-smoke-only-v1" {
		return errors.New("unexpected handoff")
	}
	p.handoffs++
	v.running = false
	return nil
}

func TestRunnerImageRequiresBothClonesAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		shared, bad, foreign bool
		clones               int
		pass                 bool
	}{{"qualified fixture", false, false, false, 2, true}, {"shared storage", true, false, false, 0, false}, {"missing timer or launcher", false, true, false, 2, false}, {"inherited NIC", false, false, true, 0, false}} {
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
			pv := &runnerSmokeFake{smokePVE: base, shared: tc.shared, brokenGuest: tc.bad}
			x.PVE = pv
			if err := x.Run(t.Context(), smokeJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
				t.Fatal(err)
			}
			got, _ := rec.LoadSmoke(t.Context(), smokeJob)
			if runnerSmokePassed(got) != tc.pass || len(pv.clones) != tc.clones || len(testVMsLeft(base)) != 0 || (pv.handoffs == 1) != tc.pass {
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
	if runnerReleaseAllowed("") || runnerReleaseAllowed(dg('f')) {
		t.Fatal("unreviewed digest enabled")
	}
	s := Service{VMEnabled: true}
	if _, err := s.EnqueueVM(t.Context(), VMRequest{Package: "proxcloud-vm-" + p.OS, Digest: dg('f'), ConfirmDigest: dg('f')}, "operator"); err == nil {
		t.Fatal("unreviewed image enqueued")
	}
}
