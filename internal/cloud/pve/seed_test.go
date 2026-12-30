package pve

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBuildSeedISOReadableByXorriso(t *testing.T) {
	xorriso, err := exec.LookPath("xorriso")
	if err != nil {
		t.Skip("xorriso not installed")
	}
	files := map[string]string{"meta-data": `{"instance-id":"iid-1"}`, "user-data": strings.Repeat("x", 5000), "network-config": "{}"}
	iso, err := BuildSeedISO(files)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Cleanup(func() { // xorriso restores the image's read-only modes
		_ = filepath.WalkDir(dir, func(p string, _ os.DirEntry, _ error) error { return os.Chmod(p, 0o700) })
	})
	p := filepath.Join(dir, "seed.iso")
	if err := os.WriteFile(p, iso, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(xorriso, "-indev", p, "-osirrox", "on", "-extract", "/", filepath.Join(dir, "x")).CombinedOutput()
	if err != nil {
		t.Fatalf("xorriso: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "cidata") {
		t.Fatalf("volume label not read:\n%s", out)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, "x", name))
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if string(got) != want {
			t.Fatalf("%s: %d bytes, want %d", name, len(got), len(want))
		}
	}
}

func TestRenderSeed(t *testing.T) {
	s, err := RenderSeed(SeedSpec{
		InstanceID: "iid-1", Hostname: "web", UserData: "#!/bin/sh\necho hi\n",
		PasswordHash: "$2a$10$x", SSHKeys: "ssh-ed25519 AAA a\n\nssh-ed25519 BBB b\n",
		Metadata: map[string]string{"instance-id": "evil", "env": "prod"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(s.MetaData), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["instance-id"] != "iid-1" || meta["meta"].(map[string]any)["instance-id"] != "evil" {
		t.Fatalf("a tenant key must stay under meta: %v", meta)
	}
	if s.UserData != "#!/bin/sh\necho hi\n" {
		t.Fatalf("user-data must pass through untouched: %q", s.UserData)
	}
	var cc map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(s.VendorData, "#cloud-config\n")), &cc); err != nil {
		t.Fatalf("vendor-data: %v: %q", err, s.VendorData)
	}
	if cc["password"] != "$2a$10$x" || len(cc["ssh_authorized_keys"].([]any)) != 2 {
		t.Fatalf("vendor-data: %v", cc)
	}

	s, err = RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", PasswordHash: "$2a$10$x", LoginUser: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.VendorData, `"hashed_passwd":"$2a$10$x"`) || !strings.Contains(s.VendorData, `"name":"dev"`) || strings.Contains(s.VendorData, `"password"`) {
		t.Fatalf("a login user gets the hash, the default user nothing: %q", s.VendorData)
	}

	s, err = RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", OperatorVendorData: "#!/bin/sh\ntrue\n"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.VendorData, "Content-Type: multipart/mixed") || !strings.Contains(s.VendorData, "text/x-shellscript") || !strings.Contains(s.VendorData, "text/cloud-config") {
		t.Fatalf("operator vendor-data must join in a multipart: %q", s.VendorData)
	}
	if !strings.HasPrefix(s.UserData, "#cloud-config") {
		t.Fatalf("missing user-data must render a no-op cloud-config: %q", s.UserData)
	}
}

// multipartReader parses the boundary out of vendor-data's top header and returns a reader over the parts.
func multipartReader(t *testing.T, vendor string) *multipart.Reader {
	t.Helper()
	first, _, _ := strings.Cut(vendor, "\n")
	ct, ok := strings.CutPrefix(first, "Content-Type: ")
	if !ok {
		t.Fatalf("vendor-data has no Content-Type header: %q", vendor)
	}
	_, params, err := mime.ParseMediaType(strings.TrimSpace(ct))
	if err != nil {
		t.Fatalf("vendor-data media type: %v: %q", err, vendor)
	}
	_, rest, _ := strings.Cut(vendor, "\n\n")
	return multipart.NewReader(strings.NewReader(rest), params["boundary"])
}

// vendorParts splits vendor-data into its MIME parts by Content-Type; a plain single-part file
// comes back under "single".
func vendorParts(t *testing.T, vendor string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	if !strings.HasPrefix(vendor, "Content-Type: multipart/mixed") {
		out["single"] = []string{vendor}
		return out
	}
	r := multipartReader(t, vendor)
	for {
		p, err := r.NextPart()
		if err != nil {
			break
		}
		out[p.Header.Get("Content-Type")] = append(out[p.Header.Get("Content-Type")], p.Header.Get("Content-Disposition"))
	}
	return out
}

// vendorCF unmarshals the platform's cloud-config part of vendor-data.
func vendorCF(t *testing.T, s Seed) map[string]any {
	t.Helper()
	var body string
	if strings.HasPrefix(s.VendorData, "#cloud-config\n") {
		body = strings.TrimPrefix(s.VendorData, "#cloud-config\n")
	} else {
		r := multipartReader(t, s.VendorData)
		found := false
		for {
			p, err := r.NextPart()
			if err != nil {
				break
			}
			if p.Header.Get("Content-Type") == "text/cloud-config" {
				b, _ := io.ReadAll(p)
				body = strings.TrimPrefix(string(b), "#cloud-config\n")
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no cloud-config part in vendor-data: %q", s.VendorData)
		}
	}
	var cc map[string]any
	if err := yaml.Unmarshal([]byte(body), &cc); err != nil {
		t.Fatalf("vendor-data YAML: %v: %q", err, body)
	}
	return cc
}

// vendorScript returns the platform's root-login script part, "" if absent.
func vendorScript(t *testing.T, vendor string) string {
	t.Helper()
	if !strings.HasPrefix(vendor, "Content-Type: multipart/mixed") {
		return ""
	}
	r := multipartReader(t, vendor)
	for {
		p, err := r.NextPart()
		if err != nil {
			break
		}
		if p.Header.Get("Content-Type") == "text/x-shellscript" && strings.HasPrefix(p.Header.Get("Content-Disposition"), `attachment; filename="platform-root-login.sh"`) {
			b, _ := io.ReadAll(p)
			return string(b)
		}
	}
	return ""
}

// TestRenderSeedRootLogin: #969. A server whose login user is root logs in the way the user chose it: a password
// needs sshd's PermitRootLogin yes drop-in (OpenSSH's default is prohibit-password on every published image), and a
// key needs cloud-init's disable_root off so its authorized_keys entry is not wrapped in a forced command.
func TestRenderSeedRootLogin(t *testing.T) {
	// root + password: the drop-in and sshd reload travel as a vendor-data script part, not write_files/runcmd.
	s, err := RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", PasswordHash: "$2a$10$x", LoginUser: "root"})
	if err != nil {
		t.Fatal(err)
	}
	cc := vendorCF(t, s)
	if cc["disable_root"] != false || cc["ssh_pwauth"] != true {
		t.Fatalf("root + password must disable_root: false and ssh_pwauth: true: %v", cc)
	}
	if cc["write_files"] != nil || cc["runcmd"] != nil {
		t.Fatalf("root + password must not rely on merged write_files/runcmd: %v", cc)
	}
	script := vendorScript(t, s.VendorData)
	if script == "" {
		t.Fatalf("root + password needs a vendor-data script part: %q", s.VendorData)
	}
	if !strings.Contains(script, "cat > '/etc/ssh/sshd_config.d/00-proxcloud-root-login.conf' <<'EOF'\nPermitRootLogin yes\nEOF\n") {
		t.Fatalf("script must write the drop-in: %q", script)
	}
	if RootLoginSSHDDropIn != "/etc/ssh/sshd_config.d/00-proxcloud-root-login.conf" || RootLoginSSHDConfig != "PermitRootLogin yes\n" {
		t.Fatalf("drop-in constants changed: %q %q", RootLoginSSHDDropIn, RootLoginSSHDConfig)
	}
	// The drop-in must sort before cloud-init's own 50-cloud-init.conf in sshd_config.d (first value wins).
	if !strings.HasPrefix(RootLoginSSHDDropIn, "/etc/ssh/sshd_config.d/00-") {
		t.Fatalf("drop-in name: %v", RootLoginSSHDDropIn)
	}
	if !strings.Contains(script, "systemctl try-reload-or-restart ssh") || !strings.HasSuffix(script, "|| true\n") {
		t.Fatalf("script must reload sshd without failing the boot: %q", script)
	}
	users, _ := cc["users"].([]any)
	if len(users) != 2 {
		t.Fatalf("root login user missing: %v", cc["users"])
	}
	u, _ := users[1].(map[string]any)
	if u["name"] != "root" || u["hashed_passwd"] != "$2a$10$x" || u["lock_passwd"] != false {
		t.Fatalf("root user entry: %v", u)
	}

	// root + key only: disable_root off is enough; OpenSSH's prohibit-password still accepts keys.
	s, err = RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", LoginUser: "root", SSHKeys: "ssh-ed25519 AAA a\n"})
	if err != nil {
		t.Fatal(err)
	}
	cc = vendorCF(t, s)
	if cc["disable_root"] != false || cc["write_files"] != nil || cc["runcmd"] != nil || cc["ssh_pwauth"] != nil {
		t.Fatalf("root + key must only set disable_root: false: %v", cc)
	}
	if vendorScript(t, s.VendorData) != "" {
		t.Fatalf("root + key needs no script part: %q", s.VendorData)
	}
	if keys, _ := cc["ssh_authorized_keys"].([]any); len(keys) != 1 || keys[0] != "ssh-ed25519 AAA a" {
		t.Fatalf("root key: %v", cc["ssh_authorized_keys"])
	}

	// Another user (even one whose name starts with root) is not the root case.
	for _, user := range []string{"dev", "rooty"} {
		s, err = RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", PasswordHash: "$2a$10$x", LoginUser: user})
		if err != nil {
			t.Fatal(err)
		}
		cc = vendorCF(t, s)
		if _, set := cc["disable_root"]; set || cc["write_files"] != nil || cc["runcmd"] != nil {
			t.Fatalf("login user %q must not change root login: %v", user, cc)
		}
		if vendorScript(t, s.VendorData) != "" {
			t.Fatalf("login user %q needs no script part: %q", user, s.VendorData)
		}
	}
}

// TestRenderSeedRootLoginSurvivesTenantUserData: a tenant's user-data with its own runcmd and write_files must not
// drop the platform's root-login setup. cloud-init merges user-data lists before vendor-data first-list-wins, so the
// drop-in lives in a vendor-data script part (scripts_vendor), which is not part of that merge.
func TestRenderSeedRootLoginSurvivesTenantUserData(t *testing.T) {
	tenant := "#cloud-config\nruncmd:\n  - echo tenant\nwrite_files:\n  - path: /tmp/tenant\n    content: x\n"
	s, err := RenderSeed(SeedSpec{InstanceID: "i", Hostname: "h", UserData: tenant, PasswordHash: "$2a$10$x", LoginUser: "root", OperatorVendorData: "#!/bin/sh\necho op\n"})
	if err != nil {
		t.Fatal(err)
	}
	if s.UserData != tenant {
		t.Fatalf("tenant user-data must pass through untouched: %q", s.UserData)
	}
	// The tenant lists stay only in user-data; the vendor-data cloud-config has no lists for them to win over.
	cc := vendorCF(t, s)
	if cc["write_files"] != nil || cc["runcmd"] != nil {
		t.Fatalf("platform list keys must not be in the vendor cloud-config: %v", cc)
	}
	script := vendorScript(t, s.VendorData)
	if script == "" || !strings.Contains(script, "PermitRootLogin yes") || !strings.Contains(script, "try-reload-or-restart ssh") {
		t.Fatalf("root-login script part must still be in vendor-data: %q", s.VendorData)
	}
	parts := vendorParts(t, s.VendorData)
	if len(parts["text/x-shellscript"]) != 2 || len(parts["text/cloud-config"]) != 1 {
		t.Fatalf("vendor-data must carry platform cfg, operator script and root-login script: %v", parts)
	}
}

func TestRenderNetworkConfig(t *testing.T) {
	cfg := VMConfig{
		"net0":      "virtio=BC:24:11:AA:BB:01,bridge=v1,firewall=1",
		"ipconfig0": "ip=10.0.0.5/24,gw=10.0.0.1",
		"net1":      "virtio=BC:24:11:AA:BB:02,bridge=vmbr1,firewall=1",
		"ipconfig1": "ip=192.0.2.5/24,gw=192.0.2.1",
	}
	raw, err := RenderNetworkConfig(cfg, []string{"192.0.2.53"})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Config []map[string]any `json:"config"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Config) != 3 || got.Config[0]["name"] != "eth0" || got.Config[1]["name"] != "eth1" || got.Config[2]["type"] != "nameserver" {
		t.Fatalf("config: %s", raw)
	}
	if got.Config[1]["mac_address"] != "bc:24:11:aa:bb:02" {
		t.Fatalf("mac: %s", raw)
	}
	raw, err = RenderNetworkConfig(VMConfig{"net0": "virtio=BC:24:11:AA:BB:01,bridge=v1", "ipconfig0": "ip=dhcp"}, nil)
	if err != nil || raw != "" {
		t.Fatalf("plain DHCP on net0 stays on the fallback: %q %v", raw, err)
	}
	if _, err := RenderNetworkConfig(VMConfig{"net0": "virtio,bridge=v1", "ipconfig0": "ip=10.0.0.5/24"}, nil); err == nil {
		t.Fatal("a NIC without a MAC must fail: cloud-init could not match it")
	}
}

func TestSmbiosWithSerial(t *testing.T) {
	got := smbiosWithSerial("uuid=abc,serial=old,base64=1", SeedSerial("http://x/y/"))
	if !strings.HasPrefix(got, "uuid=abc,base64=1,serial=") || strings.Contains(got, "old") {
		t.Fatalf("smbios1 = %q", got)
	}
}

func TestPickSeedStorage(t *testing.T) {
	caps := map[string]StorageCapability{
		"local": {Content: []string{"iso"}, Nodes: map[string]StorageNodeState{"n1": {Active: true}}},
		"nas":   {Content: []string{"iso"}, Shared: true, Nodes: map[string]StorageNodeState{"n1": {Active: true}}},
		"zfs":   {Content: []string{"images"}, Nodes: map[string]StorageNodeState{"n1": {Active: true}}},
	}
	if got := PickSeedStorage(caps, "n1", ""); got != "nas" {
		t.Fatalf("shared first, got %q", got)
	}
	if got := PickSeedStorage(caps, "n1", "local"); got != "local" {
		t.Fatalf("configured wins, got %q", got)
	}
	if got := PickSeedStorage(caps, "n2", ""); got != "" {
		t.Fatalf("nothing active on n2, got %q", got)
	}
	for _, configured := range []string{"", "nas"} {
		if got := PickSeedStorage(caps, "n1", configured, "nas"); got != "local" {
			t.Fatalf("customer store must never receive seed CDs; found %q", got)
		}
	}
}

func TestCloudInitSlot(t *testing.T) {
	if got := cloudInitSlot(VMConfig{"ide0": "local-zfs:vm-1-cloudinit,media=cdrom"}); got != "ide0" {
		t.Fatalf("PVE drive: %q", got)
	}
	cfg := VMConfig{"ide2": "nas:iso/pcseed-1-a1b2c3.iso,media=cdrom"}
	if cloudInitSlot(cfg) != "ide2" || seedVolOf(cfg) != "nas:iso/pcseed-1-a1b2c3.iso" {
		t.Fatalf("seed CD: %q %q", cloudInitSlot(cfg), seedVolOf(cfg))
	}
	if seedVolOf(VMConfig{"ide2": "nas:iso/ubuntu.iso,media=cdrom"}) != "" {
		t.Fatal("a tenant CD is not a seed")
	}
}

func TestSeedMediaSelection(t *testing.T) {
	const generated = "nas:iso/" + testSeedName
	const legacy = "nas:iso/pcseed-101-a1b2c3.iso"
	const native = "nas:101/vm-101-cloudinit.qcow2"
	const cd = ",media=cdrom"
	for _, tt := range []struct {
		name, drive, slot, seed, free string
	}{
		{"journaled seed", generated + cd, "ide2", generated, "ide2"},
		{"journaled seed with an explicit file key", "file=" + generated + cd, "ide2", generated, "ide2"},
		{"legacy seed", legacy + cd, "ide2", legacy, "ide2"},
		{"legacy seed on a dotted storage ID", "nas.iso:iso/pcseed-101-a1b2c3.iso" + cd, "ide2", "nas.iso:iso/pcseed-101-a1b2c3.iso", "ide2"},
		{"native file volume", native + cd + ",size=4M", "ide2", "", "ide2"},
		{"native raw file volume", "nas:101/vm-101-cloudinit.raw" + cd, "ide2", "", "ide2"},
		{"native block volume", "local-zfs:vm-101-cloudinit" + cd, "ide2", "", "ide2"},
		{"native volume on a dotted storage ID", "local.zfs:vm-101-cloudinit" + cd, "ide2", "", "ide2"},
		{"native template CD", "local-zfs:base-9300-cloudinit" + cd, "ide2", "", "ide2"},
		{"native shorthand as CD", "local:cloudinit" + cd, "ide2", "", "ide2"},
		{"unrelated installer CD", "nas:iso/install-cloudinit.iso" + cd, "", "", "ide2"},
		{"unrelated installer CD on a dotted storage ID", "iso.three:iso/tools.iso" + cd, "", "", "ide2"},
		{"journal-shaped CD on a non-journaled dotted storage ID", "nas.iso:iso/" + testSeedName + cd, "", "", "ide2"},
		{"unrelated seed lookalike CD", "nas:iso/pcseed-documentation.iso" + cd, "", "", "ide2"},
		{"unrelated abbreviated legacy lookalike CD", "nas:iso/pcseed-1-a.iso" + cd, "", "", "ide2"},
		{"unrelated prefix-only lookalike CD", "nas:iso/pcseed-x.iso" + cd, "", "", "ide2"},
		{"cloudinit storage name on a disk", "cloudinit-fast:vm-101-disk-0,size=10G", "", "", "ide0"},
		{"ordinary template disk", "cloudinit-fast:base-9300-disk-0,size=6G", "", "", "ide0"},
		{"ordinary template disk with CD media", "local.zfs:base-9300-disk-0" + cd, "", "", "ide0"},
		{"template cloud-init lookalike with extra suffix", "local-zfs:base-9300-cloudinit-old" + cd, "", "", "ide0"},
		{"cloudinit in an unrelated drive option", "nas:vm-101-disk-1,serial=cloudinit,size=10G", "", "", "ide0"},
		{"media name inside an unrelated option", "nas:vm-101-disk-1,serial=media=cdrom,size=10G", "", "", "ide0"},
		{"seed name outside ISO content path", "nas:images/iso/" + testSeedName + cd, "", "", "ide0"},
		{"ordinary disk path with CD media", "nas:vm-101-disk-1" + cd, "", "", "ide0"},
		{"seed without media", generated, "", "", "ide0"},
		{"native without media", native, "", "", "ide0"},
		{"template cloud-init volume without media", "local-zfs:base-9300-cloudinit", "", "", "ide0"},
		{"template cloud-init volume with conflicting media", "local-zfs:base-9300-cloudinit" + cd + ",media=disk", "", "", "ide0"},
		{"seed marked as disk", generated + ",media=disk", "", "", "ide0"},
		{"conflicting media options", native + cd + ",media=disk", "", "", "ide0"},
		{"conflicting file options", generated + cd + ",file=nas:vm-101-disk-1", "", "", "ide0"},
		{"missing volume", cd, "", "", "ide0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := VMConfig{"ide2": tt.drive}
			if slot, seed := cloudInitSlot(cfg), seedVolOf(cfg); slot != tt.slot || seed != tt.seed {
				t.Errorf("existing slot = %q, seed volume = %q; want %q, %q", slot, seed, tt.slot, tt.seed)
			}
			if free := freeSeedSlot(cfg); free != tt.free {
				t.Errorf("fallback slot = %q; want %q", free, tt.free)
			}
		})
	}
	if got := freeSeedSlot(VMConfig{"ide2": nil}); got != "ide0" {
		t.Errorf("null slot metadata: fallback slot = %q; want ide0", got)
	}
}

func TestSeedMediaSelectionOrder(t *testing.T) {
	const generated = "nas:iso/" + testSeedName
	const legacy = "nas:iso/pcseed-101-a1b2c3.iso"
	const cd = ",media=cdrom"
	cfg := VMConfig{"ide0": "nas:iso/installer.iso" + cd, "ide1": "local:vm-101-cloudinit" + cd, "ide3": legacy + cd, "scsi1": generated + cd}
	if slot, seed := seedMediaOf(cfg); slot != "ide1" || seed != "" {
		t.Fatalf("existing slot = %q, seed volume = %q; want native ide1 before either seed CD", slot, seed)
	}
	delete(cfg, "ide1")
	if slot, seed := seedMediaOf(cfg); slot != "ide3" || seed != legacy {
		t.Fatalf("existing slot = %q, seed volume = %q; want ide3 before scsi1", slot, seed)
	}
	cfg = VMConfig{"ide2": "data:vm-101-disk-2", "ide0": "nas:iso/installer.iso" + cd}
	if slot, free := cloudInitSlot(cfg), freeSeedSlot(cfg); slot != "" || free != "ide1" {
		t.Fatalf("existing slot = %q, fallback = %q; want no seed and a truly empty slot, not the unrelated CD", slot, free)
	}
}

func TestSeedMediaSelectionPreservesDisks(t *testing.T) {
	const boot = "cloudinit-fast:vm-101-disk-0,size=10G"
	const data = "cloudinit-fast:vm-101-disk-1,size=20G"
	const generated = "nas:iso/" + testSeedName
	cfg := VMConfig{"boot": "order=ide0", "ide0": boot, "ide2": data, "scsi1": data, "scsi30": generated + ",media=cdrom"}
	if slot, seed := cloudInitSlot(cfg), seedVolOf(cfg); slot != "scsi30" || seed != generated {
		t.Fatalf("existing slot = %q, seed volume = %q; want scsi30 and %q", slot, seed, generated)
	}
	delete(cfg, "scsi30")
	if slot, fallback := cloudInitSlot(cfg), freeSeedSlot(cfg); slot != "" || fallback != "ide1" {
		t.Fatalf("without existing seed: slot = %q, fallback = %q; want empty and ide1", slot, fallback)
	}
	if slot := bootSlot(cfg); slot != "ide0" {
		t.Fatalf("boot slot = %q; want ide0", slot)
	}
	for _, slot := range []string{"ide1", "ide3", "sata0", "scsi30"} {
		cfg[slot] = data
	}
	if slot, fallback := cloudInitSlot(cfg), freeSeedSlot(cfg); slot != "" || fallback != "" {
		t.Fatalf("all candidate slots occupied by disks: slot = %q, fallback = %q; want neither", slot, fallback)
	}
}
