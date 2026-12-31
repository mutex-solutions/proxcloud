package pve

import (
	"maps"
	"testing"
	"time"
)

func testRunnerAttachment() RunnerAttachment {
	return RunnerAttachment{Slot: "slot", Cluster: "cluster", UUID: "generation", Lease: "lease", CIDR: "10.30.0.0/24", IP: "10.30.0.5", Gateway: "10.30.0.1", Resolver: "8.8.8.8", Deny: "198.51.100.1/32", MAC: "02:11:22:33:44:55"}
}
func TestRunnerAttachmentPolicy(t *testing.T) {
	a := testRunnerAttachment()
	if !a.Valid("slot", "cluster", "generation") {
		t.Fatal(a)
	}
	for _, fn := range []func(*RunnerAttachment){func(x *RunnerAttachment) { x.Slot = "other" }, func(x *RunnerAttachment) { x.Lease = "" }, func(x *RunnerAttachment) { x.UUID = "reused" }, func(x *RunnerAttachment) { x.Cluster = "foreign" }, func(x *RunnerAttachment) { x.CIDR = "8.0.0.0/8" }, func(x *RunnerAttachment) { x.IP = x.Gateway }, func(x *RunnerAttachment) { x.IP = "10.30.0.255" }, func(x *RunnerAttachment) { x.Resolver = "169.254.1.1" }, func(x *RunnerAttachment) { x.Deny = x.Resolver + "/32" }, func(x *RunnerAttachment) { x.Deny = "" }, func(x *RunnerAttachment) { x.MAC = "00:00:00:00:00:00" }} {
		x := a
		fn(&x)
		if x.Valid("slot", "cluster", "generation") {
			t.Fatal("accepted", x)
		}
	}
	rules := a.rules()
	if rules[0].Dest != "::/0" || rules[len(rules)-1].Dest != "0.0.0.0/0" || rules[len(rules)-1].DPort != "80,443" {
		t.Fatal("incorrect egress")
	}
	for i, r := range rules {
		x := r
		x.Pos = i
		if !runnerRuleMatches(x, r, i) {
			t.Fatal("wrong order")
		}
		x.Iface = "net1"
		if runnerRuleMatches(x, r, i) {
			t.Fatal("other interface accepted")
		}
		x = r
		x.Pos = i
		x.Enable = 0
		if runnerRuleMatches(x, r, i) {
			t.Fatal("disabled rule accepted")
		}
	}
	o := map[string]any{"enable": 1, "policy_in": "DROP", "policy_out": "DROP", "ipfilter": 1, "macfilter": 1, "dhcp": 0, "ndp": 0, "radv": 0}
	if !runnerFenceOptions(o) {
		t.Fatal("options")
	}
	for k := range o {
		x := maps.Clone(o)
		delete(x, k)
		if runnerFenceOptions(x) {
			t.Fatal(k)
		}
	}
}
func TestRunnerBootProfileExact(t *testing.T) {
	a := testRunnerAttachment()
	p := RunnerBootProfile{Identity: RunnerVMIdentity{Cluster: a.Cluster, UUID: a.UUID, VMID: 110, TemplateID: 9001, Store: "local-zfs"}, Slot: a.Slot, Tag: "pc-runner-pool", CPU: 2, Memory: 4096, Disk: 20, Version: "202612300000", Attachment: a}
	cfg := VMConfig{"digest": "generation", "tags": p.Tag, "cores": 2.0, "sockets": 1.0, "memory": 4096.0, "balloon": 0.0, "boot": "order=scsi0", "scsi0": "local-zfs:base-9001-disk-0/vm-110-disk-1,size=20G", "scsihw": "virtio-scsi-single", "ide2": "local-zfs:vm-110-cloudinit,media=cdrom", "onboot": "0", "ciupgrade": "0", "smbios1": "uuid=generation"}
	if !p.config(cfg, false) || p.config(cfg, true) {
		t.Fatal("detached validation")
	}
	cfg["net0"], cfg["ipconfig0"], cfg["nameserver"] = runnerNIC(a), runnerIP(a), a.Resolver
	if !p.config(cfg, true) || p.config(cfg, false) {
		t.Fatal("attached validation")
	}
	for k, v := range map[string]string{"net0": "virtio=02:11:22:33:44:55,bridge=tenant,firewall=1", "net1": "virtio,bridge=other", "ipconfig1": "ip=dhcp", "ciuser": "site", "cicustom": "vendor=site", "hookscript": "local:snippets/custom", "scsi1": "local-zfs:vm-110-disk-2", "nameserver": "10.30.0.1", "sshkeys": "unexpected", "memory": "8192", "ide2": "local-zfs:vm-111-cloudinit,media=cdrom"} {
		x := maps.Clone(cfg)
		x[k] = v
		if p.config(x, true) {
			t.Fatal(k)
		}
	}
	for _, vol := range []string{"base-9002-disk-0/vm-110-disk-1", "base-9001-disk-/vm-110-disk-1", "base-9001-disk-0/vm-111-disk-1", "base-9001-disk-0/x/vm-110-disk-1"} {
		x := maps.Clone(cfg)
		x["scsi0"] = "local-zfs:" + vol + ",size=20G"
		if p.config(x, true) {
			t.Fatalf("accepted foreign or malformed clone %s", vol)
		}
	}
	now := time.Now()
	s, e := RunnerLifeSMBIOS(cfg, 4)
	if e != nil {
		t.Fatal(e)
	}
	cfg["smbios1"] = s
	if !runnerTimerValid(cfg, now.Add(5*time.Minute), now, true) || runnerTimerValid(cfg, now.Add(3*time.Minute), now, true) || runnerTimerValid(cfg, now, now, false) {
		t.Fatal("deadline reset or missing")
	}
	cfg["smbios1"] = "uuid=generation"
	if runnerTimerValid(cfg, now.Add(time.Hour), now, false) {
		t.Fatal("missing timer accepted")
	}
}
