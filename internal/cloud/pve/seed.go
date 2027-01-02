package pve

// seed.go — the NoCloud seed of a server with user-data, vendor-data or instance metadata. PVE's own
// cloud-init drive cannot carry those: its only input is cicustom snippets, and snippets cannot be
// uploaded through the API. So the platform writes the seed itself, one of two ways:
//
//   - URL: smbios1 serial "ds=nocloud;s=<url>", the platform serves the files (per-VM token). Only
//     on a vnet with DHCP. cloud-init fetches a URL seed in its network stage, and until then the
//     only network config it has is the fallback (DHCP on the first NIC); a seed URL also makes the
//     local stage give up on any CD (lab-verified on cloud-init 25.1), so a static address cannot
//     come from anywhere else.
//   - ISO: a cidata CD in the VM's PVE cloud-init slot. Needs no network, so it carries the address
//     of a vnet without DHCP, and it is the fallback where the API is not reachable from tenants.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// SeedISOPrefix names a platform-written seed CD on storage.
const SeedISOPrefix = "pcseed-"

// RootLoginSSHDDropIn and RootLoginSSHDConfig let root log in over SSH with the password or key of a create whose
// login user is root. The drop-in sorts before every other in sshd_config.d (cloud-init writes 50-cloud-init.conf),
// and sshd uses the first value of an option it reads.
const (
	RootLoginSSHDDropIn = "/etc/ssh/sshd_config.d/00-proxcloud-root-login.conf"
	RootLoginSSHDConfig = "PermitRootLogin yes\n"
)

// SeedSpec is what a seed says about one server.
type SeedSpec struct {
	InstanceID string
	Hostname   string
	UserData   string
	// OperatorVendorData is the provider's own vendor-data (cloud-config or a script).
	OperatorVendorData string
	// PasswordHash is a crypt(3) hash for LoginUser, or for the image's default user when that is empty.
	PasswordHash string
	// LoginUser is a sudo user to create next to the image's default one.
	LoginUser string
	SSHKeys   string // authorized_keys lines
	Metadata  map[string]string
	// Network is the rendered network-config ("" = none: DHCP on the first NIC).
	Network string
}

// Seed is the rendered NoCloud file set.
type Seed struct {
	MetaData      string
	UserData      string
	VendorData    string
	NetworkConfig string
}

// Files lists the non-empty parts in the shape BuildSeedISO takes.
func (s Seed) Files() map[string]string {
	out := map[string]string{"meta-data": s.MetaData, "user-data": s.UserData}
	if s.VendorData != "" {
		out["vendor-data"] = s.VendorData
	}
	if s.NetworkConfig != "" {
		out["network-config"] = s.NetworkConfig
	}
	return out
}

// RenderSeed renders the file set. JSON is valid YAML, which is what cloud-init reads meta-data,
// network-config and the body of a cloud-config as, and it leaves nothing for user input to break
// out of. The platform's own settings travel in vendor-data: on the same key a tenant's user-data
// wins, which is what a tenant setting their own password expects.
// Instance metadata sits under "meta" so a tenant key can never set instance-id, dsmode or seedfrom.
func RenderSeed(spec SeedSpec) (Seed, error) {
	meta := map[string]any{"instance-id": spec.InstanceID, "local-hostname": spec.Hostname}
	if len(spec.Metadata) > 0 {
		meta["meta"] = spec.Metadata
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return Seed{}, err
	}
	out := Seed{MetaData: string(raw), UserData: spec.UserData, NetworkConfig: spec.Network}
	if out.UserData == "" {
		// cloud-init requires the file; an empty cloud-config is the no-op.
		out.UserData = "#cloud-config\n{}\n"
	}
	// Later boots re-read the seed for its network: a public NIC attached after create needs it,
	// and a new instance-id would re-run the tenant's user-data.
	cc := map[string]any{"manage_etc_hosts": true, "updates": map[string]any{"network": map[string]any{"when": []string{"boot"}}}}
	if spec.PasswordHash != "" {
		cc["ssh_pwauth"] = true
		if spec.LoginUser != "" {
			cc["users"] = []any{"default", map[string]any{
				"name": spec.LoginUser, "lock_passwd": false, "shell": "/bin/bash",
				"sudo": "ALL=(ALL) NOPASSWD:ALL", "hashed_passwd": spec.PasswordHash,
			}}
		} else {
			cc["password"] = spec.PasswordHash
			cc["chpasswd"] = map[string]any{"expire": false}
		}
	}
	// root login with a password: every published image (Ubuntu, Debian, Arch) includes
	// /etc/ssh/sshd_config.d/*.conf before its defaults, and OpenSSH's first value wins. The drop-in's name
	// sorts before cloud-init's own 50-cloud-init.conf, so it beats PermitRootLogin prohibit-password.
	// It is written by a vendor-data script part, not write_files/runcmd: cloud-init merges user-data lists
	// before vendor-data first-list-wins, so a tenant user-data with its own write_files or runcmd would
	// otherwise drop it. disable_root: false keeps cloud-init's cc_ssh from wrapping root's authorized_keys
	// in a forced command.
	rootScript := ""
	if spec.LoginUser == "root" {
		cc["disable_root"] = false
		if spec.PasswordHash != "" {
			rootScript = rootLoginScript()
		}
	}
	if keys := splitKeys(spec.SSHKeys); len(keys) > 0 {
		cc["ssh_authorized_keys"] = keys
	}
	raw, err = json.Marshal(cc)
	if err != nil {
		return Seed{}, err
	}
	platform := "#cloud-config\n" + string(raw) + "\n"
	if strings.TrimSpace(spec.OperatorVendorData) == "" && rootScript == "" {
		out.VendorData = platform
		return out, nil
	}
	out.VendorData, err = multipartVendorData(platform, spec.OperatorVendorData, rootScript)
	return out, err
}

// rootLoginScript is a vendor-data script part (scripts_vendor): it writes the drop-in and reloads sshd,
// and cloud-init runs it whatever the tenant's user-data lists say. Fixed constants only, idempotent, and
// the reload tolerates either unit name or none, so it never fails the boot.
func rootLoginScript() string {
	return "#!/bin/sh\n" +
		"mkdir -p /etc/ssh/sshd_config.d\n" +
		"cat > '" + RootLoginSSHDDropIn + "' <<'EOF'\n" + RootLoginSSHDConfig + "EOF\n" +
		"chmod 0644 '" + RootLoginSSHDDropIn + "'\n" +
		"systemctl try-reload-or-restart ssh 2>/dev/null || systemctl try-reload-or-restart sshd 2>/dev/null || true\n"
}

func splitKeys(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// multipartVendorData joins the platform's cloud-config, the operator's vendor-data (when set) and an
// optional platform script part in the one file cloud-init reads: a MIME multipart, which it processes
// for vendor-data like for user-data. A script part runs in scripts_vendor, apart from user-data lists.
func multipartVendorData(platform, operator, script string) (string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	type mimePart struct{ typ, name, content string }
	parts := []mimePart{{"text/cloud-config", "platform.cfg", platform}}
	if strings.TrimSpace(operator) != "" {
		opType := "text/x-shellscript"
		if strings.HasPrefix(strings.TrimSpace(operator), "#cloud-config") {
			opType = "text/cloud-config"
		}
		parts = append(parts, mimePart{opType, "operator", operator})
	}
	if script != "" {
		parts = append(parts, mimePart{"text/x-shellscript", "platform-root-login.sh", script})
	}
	for _, p := range parts {
		part, err := w.CreatePart(textproto.MIMEHeader{
			"Content-Type":        {p.typ},
			"Content-Disposition": {`attachment; filename="` + p.name + `"`},
		})
		if err != nil {
			return "", err
		}
		if _, err := part.Write([]byte(p.content)); err != nil {
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return "Content-Type: multipart/mixed; boundary=\"" + w.Boundary() + "\"\nMIME-Version: 1.0\n\n" + body.String(), nil
}

// RenderNetworkConfig renders a version 1 network-config from a VM's netN + ipconfigN keys, the same
// shape PVE writes on its own drive. "" when every NIC is plain DHCP on net0 alone: that is
// cloud-init's fallback, and a URL seed answering 404 keeps it.
func RenderNetworkConfig(cfg VMConfig, dns []string) (string, error) {
	keys := nicKeys(cfg)
	slices.SortFunc(keys, func(a, b string) int {
		x, _ := strconv.Atoi(a[3:])
		y, _ := strconv.Atoi(b[3:])
		return x - y
	})
	var entries []any
	plain := true
	for _, key := range keys {
		idx := key[3:]
		ipcfg := cfg.Str("ipconfig" + idx)
		sub := map[string]any{"type": "dhcp4"}
		if addr, gw := ipconfigStatic(ipcfg); addr != "" {
			sub = map[string]any{"type": "static", "address": addr}
			if gw != "" {
				sub["gateway"] = gw
			}
			plain = false
		}
		if key != "net0" {
			plain = false
		}
		mac := nicMAC(cfg.Str(key))
		if mac == "" {
			return "", fmt.Errorf("pve: %s has no MAC address yet", key)
		}
		entries = append(entries, map[string]any{
			"type": "physical", "name": "eth" + idx, "mac_address": strings.ToLower(mac),
			"subnets": []any{sub},
		})
	}
	if plain {
		return "", nil
	}
	if len(dns) > 0 {
		entries = append(entries, map[string]any{"type": "nameserver", "address": dns})
	}
	raw, err := json.Marshal(map[string]any{"version": 1, "config": entries})
	return string(raw), err
}

// ipconfigStatic returns the static CIDR and gateway of an ipconfigN value.
func ipconfigStatic(val string) (addr, gw string) {
	for _, p := range strings.Split(val, ",") {
		if v, ok := strings.CutPrefix(p, "ip="); ok && v != "dhcp" && v != "manual" {
			addr = v
		}
		if v, ok := strings.CutPrefix(p, "gw="); ok {
			gw = v
		}
	}
	return addr, gw
}

var nicMACRe = regexp.MustCompile(`(?i)\b(?:virtio|e1000|e1000e|rtl8139|vmxnet3)=([0-9a-f:]{17})\b`)

func nicMAC(val string) string {
	if m := nicMACRe.FindStringSubmatch(val); m != nil {
		return m[1]
	}
	return ""
}

// SeedSerial is the smbios1 serial of a URL seed.
func SeedSerial(seedURL string) string { return "ds=nocloud;s=" + seedURL }

// smbiosWithSerial sets the serial of an smbios1 value, keeping the rest (the uuid above all).
func smbiosWithSerial(val, serial string) string {
	v := smbiosWithoutSerial(val)
	if v != "" {
		v += ","
	}
	return v + "base64=1,serial=" + base64.StdEncoding.EncodeToString([]byte(serial))
}

func smbiosWithoutSerial(val string) string {
	var keep []string
	for _, p := range strings.Split(val, ",") {
		if p != "" && !strings.HasPrefix(p, "serial=") && !strings.HasPrefix(p, "base64=") {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, ",")
}

// Slot selection accepts dotted storage IDs. The artifact journal keeps its own
// storage grammar; a recognizable attachment does not grant cleanup authority.
const seedSlotStorageRE = `^[A-Za-z][A-Za-z0-9._-]*:`

var (
	nativeSeedVolumeRE = regexp.MustCompile(seedSlotStorageRE + `(?:cloudinit|(?:[0-9]+/)?(?:vm|base)-[0-9]+-cloudinit(?:\.(?:qcow2|raw|vmdk))?)$`)
	legacySeedVolumeRE = regexp.MustCompile(seedSlotStorageRE + `iso/` + SeedISOPrefix + `[0-9]+-[a-z0-9]{6}\.iso$`)
	seedSlotISOVolRE   = regexp.MustCompile(seedSlotStorageRE + `iso/[^/:=]+$`)
)

// seedCDVolume requires one explicit CD media option and an unambiguous file field.
// A storage name or another drive option may contain either label on an ordinary disk.
func seedCDVolume(raw string) string {
	vol, options, _ := strings.Cut(raw, ",")
	vol = strings.TrimPrefix(vol, "file=")
	if vol == "" || strings.Contains(vol, "=") {
		return ""
	}
	var cd bool
	for option := range strings.SplitSeq(options, ",") {
		key, value, ok := strings.Cut(option, "=")
		if !ok || key == "" || key == "file" {
			return ""
		}
		if key == "media" {
			if cd || value != "cdrom" {
				return ""
			}
			cd = true
		}
	}
	if cd {
		return vol
	}
	return ""
}

// platformSeedCDVolume recognizes an attached seed filename, not an owned artifact.
func platformSeedCDVolume(vol string) bool {
	return ownedSeedRE.MatchString(vol) || legacySeedVolumeRE.MatchString(vol)
}

// seedMediaOf finds an existing Proxmox cloud-init drive or a ProxCloud seed CD.
// The seed name identifies the attached media, not ownership for storage cleanup.
func seedMediaOf(cfg VMConfig) (slot, seed string) {
	for _, slot := range []string{"ide0", "ide1", "ide2", "ide3", "scsi1", "scsi30", "sata0"} {
		raw, _ := cfg[slot].(string)
		vol := seedCDVolume(raw)
		if vol == "" {
			continue
		}
		if platformSeedCDVolume(vol) {
			return slot, vol
		}
		if nativeSeedVolumeRE.MatchString(vol) {
			return slot, ""
		}
	}
	return "", ""
}

// cloudInitSlot finds the CD slot of a VM's cloud-init drive (PVE's own or a seed CD).
func cloudInitSlot(cfg VMConfig) string {
	slot, _ := seedMediaOf(cfg)
	return slot
}

func emptySeedSlot(cfg VMConfig, slot string) bool {
	v, present := cfg[slot]
	raw, text := v.(string)
	return !present || text && raw == ""
}

// freeSeedSlot is the slot a seed drive goes on when the VM has none (cloudInitSlot): ide2, in place of another CD too,
// else the first empty slot cloudInitSlot looks at. scsi1 is left to volumes. A disk is never replaced: "" = no room.
func freeSeedSlot(cfg VMConfig) string {
	raw, _ := cfg["ide2"].(string)
	vol := seedCDVolume(raw)
	if vol == "none" || vol == "cdrom" || seedSlotISOVolRE.MatchString(vol) || nativeSeedVolumeRE.MatchString(vol) {
		return "ide2"
	}
	for _, slot := range []string{"ide2", "ide0", "ide1", "ide3", "sata0", "scsi30"} {
		if emptySeedSlot(cfg, slot) {
			return slot
		}
	}
	return ""
}

// seedVolOf returns the volid of a VM's seed CD ("" = none).
func seedVolOf(cfg VMConfig) string {
	_, seed := seedMediaOf(cfg)
	return seed
}

// SeedCDVolume returns the platform seed in the selected cloud-init slot only if it is a CD.
func (cfg VMConfig) SeedCDVolume() string {
	if slices.Contains(strings.Split(cfg.Str(cloudInitSlot(cfg)), ","), "media=cdrom") {
		return seedVolOf(cfg)
	}
	return ""
}

// PickSeedStorage is the storage a seed CD goes on for a VM on node: the configured one, else the
// first active iso storage there, shared ones first (a CD on node-local storage blocks migration).
// Excluded stores are never used, even on a provider whose offer is disabled.
func PickSeedStorage(caps map[string]StorageCapability, node, configured string, excluded ...string) string {
	if configured != "" && !slices.Contains(excluded, configured) {
		return configured
	}
	var names []string
	for name := range caps {
		names = append(names, name)
	}
	slices.Sort(names)
	best := ""
	for _, name := range names {
		c := caps[name]
		if slices.Contains(excluded, name) || !c.HasContent("iso") || !c.Nodes[node].Active {
			continue
		}
		if c.Shared {
			return name
		}
		if best == "" {
			best = name
		}
	}
	return best
}

// AttachSeedISO uploads a seed CD to storage and puts it in the VM's cloud-init slot in place of the
// drive that was there (two cidata CDs would make the pick arbitrary). The VM must be stopped for the
// new CD to count at the next start; the journal keeps the old CD for guarded cleanup. Returns the new volid.
func (s *Service) AttachSeedISO(ctx context.Context, node string, vmid int, storage string, seed Seed, artifact ...SeedArtifact) (string, error) {
	if s.SeedArtifacts == nil || len(artifact) != 1 {
		return "", fmt.Errorf("server seed artifact journal is not configured")
	}
	var volume string
	err := s.SeedArtifacts.Locked(ctx, s.ServiceID, func(ctx context.Context) error {
		a := artifact[0]
		a.ServiceID, a.Node, a.ServerID = s.ServiceID, node, strconv.Itoa(vmid)
		files, err := json.Marshal(seed.Files())
		if err != nil {
			return err
		}
		a.Content = fmt.Sprintf("%x", sha256.Sum256(files))
		prepared, err := s.SeedArtifacts.unattached(ctx, a, storage)
		if err == nil && prepared == nil {
			prepared, err = s.SeedArtifacts.Prepare(ctx, s.C, a, storage)
		}
		if err != nil {
			return err
		}
		volume = prepared.Volume
		return s.attachSeedISO(ctx, node, vmid, storage, seed, prepared)
	})
	return volume, err
}

func (s *Service) attachSeedISO(ctx context.Context, node string, vmid int, storage string, seed Seed, artifact *SeedArtifact) error {
	iso, err := BuildSeedISO(seed.Files())
	if err != nil {
		return err
	}
	// The VM's config, and the slot for the CD: that of its cloud-init drive, else a free one. Both are asked again once the
	// CD is uploaded: another server can have taken the number by then, or a disk the slot. No write is under way at either
	// time, so the outcome is known: the artifact does not keep a later seed of the number waiting for an operator.
	// freed is the slot a dropped cloud-init drive left, which can be one freeSeedSlot does not offer (scsi1).
	current := func(freed string) (cfg VMConfig, slot string, err error) {
		if cfg, err = s.VMConfigOf(ctx, node, vmid, artifact.VMUUID); err == nil {
			if slot = freed; slot == "" || !emptySeedSlot(cfg, slot) {
				slot = cmp.Or(cloudInitSlot(cfg), freeSeedSlot(cfg))
			}
			if slot == "" {
				err = errNoSeedSlot
			}
		}
		if err != nil {
			err = errors.Join(err, s.SeedArtifacts.mutation(ctx, artifact, false))
		}
		return cfg, slot, err
	}
	cfg, _, err := current("")
	if err != nil {
		return err
	}
	artifact.VMUUID = vmConfigUUID(cfg)
	_, name, _, _, _ := ownedSeedVolume(artifact.Volume)
	if artifact.State != "uploaded" && artifact.ISOSize == 0 { // else an earlier try brought it up
		if err := s.SeedArtifacts.mutation(ctx, artifact, true); err != nil {
			return err
		}
		up, err := s.C.UploadISO(ctx, node, storage, name, iso)
		if err != nil {
			if seedRefused(err) || notSent(err) {
				err = errors.Join(err, s.SeedArtifacts.mutation(ctx, artifact, false))
			}
			return fmt.Errorf("pve seed: upload: %w", err)
		}
		err = s.SeedArtifacts.uploadStarted(ctx, artifact, up)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if err != nil {
			return fmt.Errorf("pve seed: upload: %w", err)
		}
		if err := s.SeedArtifacts.uploaded(ctx, s.C, artifact, storage, iso); err != nil {
			return err
		}
	}
	cfg, slot, err := current("")
	if err != nil {
		return err
	}
	// The journal keeps the task of the write until its end is known, so that the sync can settle one that failed.
	setConfig := func(params map[string]string, del ...string) error {
		if err := s.SeedArtifacts.mutation(ctx, artifact, true); err != nil { // still ours after the wait before it
			return err
		}
		up, err := s.C.SetVMConfig(ctx, node, vmid, params, del...)
		if seedRefused(err) || vmLocked(err) || notSent(err) { // nothing was written
			return errors.Join(err, s.SeedArtifacts.mutation(ctx, artifact, false))
		}
		if err == nil {
			err = seedTaskID(up, node)
		}
		if err == nil {
			err = s.SeedArtifacts.configStarted(ctx, artifact, up)
		}
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if vmLocked(err) { // its task ended, and wrote nothing. A wait that failed says neither (EndSeedWrites).
			err = errors.Join(err, s.SeedArtifacts.mutation(ctx, artifact, false))
		}
		return err
	}
	existing, old := seedMediaOf(cfg)
	if existing != "" && old == "" {
		if err := setConfig(map[string]string{"digest": cfg.Str("digest")}, existing); err != nil {
			return fmt.Errorf("pve seed: drop cloud-init drive: %w", err)
		}
		cfg, slot, err = current(slot)
		if err != nil {
			return err
		}
	}
	if err := setConfig(map[string]string{slot: artifact.Volume + ",media=cdrom", "digest": cfg.Str("digest")}); err != nil {
		return fmt.Errorf("pve seed: attach: %w", err)
	}
	cfg, err = s.C.GetVMConfig(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("pve seed: read the attached CD back: %w", err)
	}
	if !seedMentions(map[string]any(cfg), name) {
		return fmt.Errorf("pve seed: attached CD could not be verified")
	}
	// A rebuild or NIC change starts from the old CD, not a create's UUID.
	artifact.VMUUID = cmp.Or(artifact.VMUUID, vmConfigUUID(cfg))
	if err := s.SeedArtifacts.Attached(ctx, artifact); err != nil {
		return err
	}
	if old != "" && old != artifact.Volume {
		s.dropUnattachedSeed(ctx, node, old)
	}
	return nil
}

// EndSeedWrites looks once at the tasks that an earlier try of a seed lost sight of. While one runs or cannot be seen, the
// journal keeps its write as it is and the answer is ErrSeedOperationPending: no wait here, since the caller holds the lock
// of all the provider's seeds. What an ended one did is read from the VM's config by the next write.
func (s *Service) EndSeedWrites(ctx context.Context, seedID string) error {
	rows, err := s.SeedArtifacts.ForSeed(ctx, s.ServiceID, seedID)
	if err != nil {
		return err
	}
	for i := range rows {
		a := &rows[i]
		task := cmp.Or(a.ConfigTask, a.UploadTask)
		if !a.MutationPending || task == "" {
			continue
		}
		st, err := s.C.TaskStatus(ctx, task)
		if err != nil && !transientPoll(ctx, err) {
			return err
		}
		if err != nil || st.Status != "stopped" || st.ExitStatus == "" {
			return ErrSeedOperationPending
		}
		if err := s.SeedArtifacts.mutation(ctx, a, false); err != nil {
			return err
		}
	}
	return nil
}

// seedRefused: Proxmox refused the request itself, which proves that it started no task. Any other error does not.
func seedRefused(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden ||
		ae.Status == http.StatusBadRequest && len(ae.Errors) > 0)
}

var errNoSeedSlot = conflictf("The server has a disk on every slot its start-up data could go on. Move a disk from an ide or sata slot to a scsi slot in Proxmox first")

// dropUnattachedSeed requests cleanup of a superseded CD. Its independent
// artifact journal survives a failed active-seed save and the sync retries it.
func (s *Service) dropUnattachedSeed(ctx context.Context, node, volid string) {
	if err := s.DeleteSeedVolume(ctx, node, volid); err != nil {
		slog.Error("seed CD left on storage with its user-data", "volume", volid, "err", err)
	}
}

// ErrOtherVM: the vmid holds another VM than the one asked for.
var ErrOtherVM = errors.New("pve: the vmid holds another VM now")

// VMConfigOf is the config of vmid while it holds the VM of the SMBIOS uuid ("" = whichever it holds), and ErrOtherVM
// once it holds another one. A write that sends the config's digest with it changes no other VM.
func (s *Service) VMConfigOf(ctx context.Context, node string, vmid int, uuid string) (VMConfig, error) {
	cfg, err := s.C.GetVMConfig(ctx, node, vmid)
	if err == nil && uuid != "" && vmConfigUUID(cfg) != uuid {
		return nil, ErrOtherVM
	}
	return cfg, err
}

// SetSeedURL points the smbios1 serial of the VM of uuid ("" = not checked) at a URL seed and drops PVE's drive, whose
// user-data the URL seed replaces anyway.
func (s *Service) SetSeedURL(ctx context.Context, node string, vmid int, uuid, seedURL string) error {
	if u, err := url.Parse(seedURL); err != nil || u.Host == "" {
		return fmt.Errorf("pve seed: invalid url %q", seedURL)
	}
	cfg, err := s.VMConfigOf(ctx, node, vmid, uuid)
	if err != nil {
		return err
	}
	var del []string
	if slot := cloudInitSlot(cfg); slot != "" {
		del = []string{slot}
	}
	up, err := s.C.SetVMConfig(ctx, node, vmid, map[string]string{
		"smbios1": smbiosWithSerial(cfg.Str("smbios1"), SeedSerial(seedURL)),
		"digest":  cfg.Str("digest"),
	}, del...)
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, up)
}

// ReconcileSeedUploads lifts the fences of interrupted uploads, attachments and removals without changing any VM or
// stored CD, and with them the claim that a dead holder of such a write left. A dead claim without such a write ends too.
// Without a recorded task (including older journal entries), there is no proof
// the write stopped. The regular cleanup proof and grace still apply.
func (s *Service) ReconcileSeedUploads(ctx context.Context) error {
	if s.SeedArtifacts == nil {
		return nil
	}
	var rows []SeedArtifact
	filter := pgdoc.M{"serviceId": s.ServiceID, "mutationPending": true, "$or": []pgdoc.M{
		{"uploadTask": pgdoc.M{"$exists": true}}, {"configTask": pgdoc.M{"$exists": true}}, {"removeTask": pgdoc.M{"$exists": true}},
	}}
	if err := s.SeedArtifacts.col.Find(ctx, filter, &rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		return s.SeedArtifacts.EndDeadClaim(ctx, s.ServiceID)
	}
	err := s.SeedArtifacts.LockedRows(ctx, s.ServiceID, func(ctx context.Context) error {
		var result error
		for _, row := range rows {
			if err := s.reconcileSeedUpload(ctx, row.Volume); err != nil {
				result = errors.Join(result, fmt.Errorf("artifact %s: %w", row.ID, err))
			}
		}
		return result
	})
	return errors.Join(err, s.SeedArtifacts.EndDeadClaim(ctx, s.ServiceID))
}

func (s *Service) reconcileSeedUpload(ctx context.Context, volume string) error {
	a, err := s.SeedArtifacts.artifact(ctx, s.ServiceID, volume)
	if err != nil || !a.MutationPending {
		return err
	}
	task := cmp.Or(a.RemoveTask, a.UploadTask)
	if a.RemoveTask == "" && seedUploadTaskID(task) != nil {
		if task = a.ConfigTask; seedTaskID(task, a.Node) != nil {
			return nil
		}
	}
	cluster, err := s.C.seedClusterIdentity(ctx, a.Node)
	if err != nil || cluster != a.Cluster {
		return err
	}
	st, err := s.C.TaskStatus(ctx, task)
	if err != nil || st.Status != "stopped" || st.ExitStatus == "" {
		return err
	}
	if a.RemoveTask != "" { // it touches the CD alone, whatever has the number now
		if taskEnd(task, st.ExitStatus) != nil {
			return s.SeedArtifacts.settle(ctx, a, "", "") // the CD is looked at anew, with a new grace
		}
		state, reason := seedRemovalEnd(seedUploadTaskID(task) == nil)
		return s.SeedArtifacts.settle(ctx, a, state, reason)
	}
	vmid, err := strconv.Atoi(a.ServerID)
	if err != nil || vmid <= 0 {
		return err
	}
	settled, err := s.seedWriteSettled(ctx, a, vmid)
	if err != nil || !settled {
		return err
	}
	return s.SeedArtifacts.settle(ctx, a, "", "")
}

// seedWriteSettled: the journaled task has stopped, and either the VM of the seed is gone or, after a config write, its
// config names the CD neither in effect nor as a pending change.
func (s *Service) seedWriteSettled(ctx context.Context, a *SeedArtifact, vmid int) (bool, error) {
	// Unlike a filtered inventory, nextid checks the cluster-wide guest list.
	if free, err := s.C.VMIDFree(ctx, vmid); err != nil || free {
		return free, err
	}
	if a.VMUUID == "" {
		return false, nil
	}
	c := s.C
	if s.SeedReader != nil {
		cluster, err := s.SeedReader.seedClusterIdentity(ctx, a.Node)
		if err != nil || cluster != a.Cluster {
			return false, err
		}
		c = s.SeedReader
	}
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.VMID != vmid || r.Type != "qemu" || r.NodeDown || r.Lock != "" {
			continue
		}
		_, name, _, _, _ := ownedSeedVolume(a.Volume)
		// Both views: a pending change can hide a CD, or an identity, that the running VM still has.
		for _, read := range []func(context.Context, string, int) (VMConfig, error){c.GetVMConfig, c.GetVMConfigCurrent} {
			cfg, err := read(ctx, r.Node, vmid)
			if err != nil {
				return false, err
			}
			uuid := vmConfigUUID(cfg)
			if cfg.Str("lock") != "" || uuid == "" ||
				strings.EqualFold(uuid, a.VMUUID) && (a.ConfigTask == "" || seedMentions(map[string]any(cfg), name)) {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}

// DeleteSeedVolume requests cleanup of one CD. A pending result keeps the
// encrypted source for a later attempt. Only the journal chooses the node.
func (s *Service) DeleteSeedVolume(ctx context.Context, node, volid string) error {
	return s.SweepSeedVolumes(ctx, []SeedArtifact{{Volume: volid}}, nil, nil)
}

// SweepSeedVolumes retires each proven-absent source under the seed lock, even
// during grace and even if another CD later stops the pass. On success finish
// runs under the same fence as removal, or under the lock if there was no removal.
// Direct cleanup requests have no source to retire and report pending work.
func (s *Service) SweepSeedVolumes(ctx context.Context, candidates []SeedArtifact, retire func(*SeedArtifact) error, finish func(context.Context)) error {
	if s.SeedArtifacts == nil {
		return fmt.Errorf("%w: seed artifact journal is unavailable", ErrSeedCleanupPending)
	}
	sweep := func(ctx context.Context) error {
		type removal struct {
			artifact *SeedArtifact
			empty    bool
		}
		var ready []removal
		// Many CDs, one look at the guests: each is judged by the same reads, and
		// those to be removed by fresh ones below.
		pass := WithPassReads(ctx)
		for _, candidate := range candidates {
			a, err := s.SeedArtifacts.artifact(ctx, s.ServiceID, candidate.Volume)
			if err != nil {
				return err
			}
			done := a.State == "deleted" || a.State == "emptied"
			if !done {
				// A known veto holds only this CD. A failed read stops the batch.
				if err := s.checkSeedVolume(pass, a); err != nil {
					if retire != nil && errors.Is(err, ErrSeedCleanupPending) {
						continue
					}
					return err
				}
			}
			if retire != nil {
				if err := retire(a); err != nil {
					return err
				}
			}
			if done {
				continue
			}
			empty, err := s.planSeedRemoval(ctx, a)
			if err != nil {
				if retire != nil && errors.Is(err, ErrSeedCleanupPending) {
					continue
				}
				return err
			}
			ready = append(ready, removal{a, empty})
			if len(ready) == 4 {
				break
			}
		}
		// Complete all fresh checks before the first DELETE or overwrite.
		pass = WithPassReads(ctx)
		for _, r := range ready {
			if err := s.checkSeedReferences(pass, r.artifact); err != nil {
				return err
			}
		}
		removeAndFinish := func(ctx context.Context) error {
			for _, r := range ready {
				if err := s.removeSeedVolume(ctx, r.artifact, r.empty); err != nil {
					return err
				}
			}
			if finish != nil {
				finish(ctx)
			}
			return nil
		}
		if len(ready) == 0 {
			return removeAndFinish(ctx)
		}
		// Only the PVE work and its final writes need the durable claim.
		return s.SeedArtifacts.Locked(ctx, s.ServiceID, removeAndFinish)
	}
	if ctx.Value(seedSweepLockKey{}) == s.ServiceID {
		return sweep(ctx)
	}
	return s.SeedArtifacts.Locked(ctx, s.ServiceID, sweep)
}

func (s *Service) checkSeedReferences(ctx context.Context, a *SeedArtifact) error {
	// Never retry a failing configured reader with a different view.
	reader, pool := s.SeedReader, ""
	if reader == nil {
		reader, pool = s.C, s.PoolFor(a.ProjectID)
	}
	recorded := a.Backing
	err := reader.SeedReferences(ctx, s.C, a, pool)
	if a.Backing != recorded {
		if serr := s.SeedArtifacts.backingSeen(ctx, a); serr != nil {
			return errors.Join(err, serr)
		}
	}
	if err == nil {
		return nil
	}
	if err == seedInUse && a.State == "attached" && a.NoRefsAt == nil {
		return fmt.Errorf("%w: %s", ErrSeedCleanupPending, err)
	}
	if _, ok := err.(seedVeto); ok {
		return s.SeedArtifacts.deferRemoval(ctx, a, err.Error(), nil)
	}
	var since *time.Time
	if errors.Is(err, errSeedBusy) {
		since = a.NoRefsAt
	}
	return errors.Join(err, s.SeedArtifacts.status(ctx, a, "cleanup-pending", err.Error(), since))
}

func (s *Service) checkSeedVolume(ctx context.Context, a *SeedArtifact) error {
	unknown, err := s.SeedArtifacts.ServerMutationUnknown(ctx, s.ServiceID, a.ServerID, a.VMUUID)
	if err != nil {
		return err
	}
	if unknown {
		return s.SeedArtifacts.deferRemoval(ctx, a, "a seed mutation of this CD's VM is unknown; operator reconciliation required", nil)
	}
	pinned, err := s.SeedArtifacts.recoveryPinned(ctx, s.ServiceID, a.ServerID)
	if err != nil {
		return err
	}
	if pinned {
		return s.SeedArtifacts.deferRemoval(ctx, a, "a backup/restore recovery pin retains this server's seed CDs; check its archives and tasks", nil)
	}
	if a.MutationPending {
		return s.SeedArtifacts.deferRemoval(ctx, a, "PVE mutation outcome is unknown; operator task reconciliation required", nil)
	}
	if a.Cluster == "" || a.Backing == "" {
		return s.SeedArtifacts.deferRemoval(ctx, a, "original cluster/storage identity was not available; operator inspection required", nil)
	}
	if a.CreatedAt.IsZero() {
		return s.SeedArtifacts.deferRemoval(ctx, a, "seed creation time is unknown", nil)
	}
	return s.checkSeedReferences(ctx, a)
}

// Choose the operation from the writer's effective rights, never the reader's.
func (s *Service) planSeedRemoval(ctx context.Context, a *SeedArtifact) (empty bool, err error) {
	now := time.Now().UTC()
	if a.NoRefsAt == nil || a.NoRefsAt.Before(a.CreatedAt) {
		return false, s.SeedArtifacts.deferRemoval(ctx, a, "awaiting a second complete reference scan (24-hour orphan grace)", &now)
	}
	if now.Sub(*a.NoRefsAt) < 24*time.Hour {
		return false, s.SeedArtifacts.deferRemoval(ctx, a, "awaiting the 24-hour orphan grace", a.NoRefsAt)
	}
	store, _, _, _, _ := ownedSeedVolume(a.Volume)
	path := "/storage/" + store
	perms, err := s.C.seedPermissions(ctx, path)
	if err != nil {
		return false, errors.Join(err, s.SeedArtifacts.status(ctx, a, "cleanup-pending", err.Error(), nil))
	}
	if _, ok := perms["Datastore.Allocate"]; ok {
		return false, nil
	}
	if _, ok := perms["Datastore.AllocateTemplate"]; ok {
		return true, nil
	}
	return false, s.SeedArtifacts.deferRemoval(ctx, a, "grant the portal user and token Datastore.AllocateTemplate on "+path+" to empty the seed CD or Datastore.Allocate on that store to delete it", a.NoRefsAt)
}

// removeSeedVolume is the only destructive path, after the batch passed both scans.
func (s *Service) removeSeedVolume(ctx context.Context, a *SeedArtifact, empty bool) error {
	volid := a.Volume
	storage, name, _, _, _ := ownedSeedVolume(volid)
	// Journal before asynchronous mutations too. An uncertain worker must
	// not be retried against an ISO it may have begun deleting/uploading.
	if err := s.SeedArtifacts.mutation(ctx, a, true); err != nil {
		return err
	}
	priv := "Datastore.Allocate"
	var up UPID
	var err error
	if empty {
		priv = "Datastore.AllocateTemplate"
		var iso []byte
		if iso, err = BuildSeedISO(nil); err == nil {
			up, err = s.C.UploadISO(ctx, a.Node, storage, name, iso)
		}
	} else {
		up, err = s.C.startVolumeDelete(ctx, a.Node, storage, "iso/"+name)
	}
	if IsForbidden(err) {
		// A direct 403 started no worker. Recheck rights and references on a
		// fresh pass, never switch to an overwrite midway through this batch.
		if err := s.SeedArtifacts.mutation(ctx, a, false); err != nil {
			return err
		}
		return s.SeedArtifacts.deferRemoval(ctx, a, "PVE denied seed cleanup; check "+priv+" on /storage/"+storage+" for the portal user and token", a.NoRefsAt)
	}
	absent := !empty && IsNotFound(err)
	if err == nil {
		// The journal keeps the task until its end is known, so that the sync can settle one whose wait was cut.
		if err = s.SeedArtifacts.removeStarted(ctx, a, up); err == nil {
			err = s.C.WaitTask(ctx, up)
		}
	}
	if err != nil && !absent {
		return s.SeedArtifacts.deferRemoval(ctx, a, "PVE seed removal outcome is unknown; operator task reconciliation required", nil)
	}
	state, reason := seedRemovalEnd(empty)
	slog.Info("seed ISO "+state, "service", a.ServiceID, "server", a.ServerID, "artifact", a.ID, "volume", volid, "alreadyAbsent", absent)
	return s.SeedArtifacts.ended(ctx, a, state, reason)
}

// seedRemovalEnd is what the journal says of a CD once its removal has succeeded.
func seedRemovalEnd(empty bool) (state, reason string) {
	if empty {
		return "emptied", "empty stub retained; physical removal needs Datastore.Allocate"
	}
	return "deleted", ""
}

// seedTaskID is narrower than WaitTask: seed upload/config/delete endpoints
// are asynchronous. A malformed/missing 200 response is an unknown mutation,
// never a synchronous no-op that can clear the durable in-flight fence.
func seedTaskID(up UPID, node string) error {
	parts := strings.Split(string(up), ":")
	if len(parts) != 9 || parts[0] != "UPID" || parts[1] != node || parts[5] == "" || parts[8] != "" {
		return fmt.Errorf("pve seed: missing or invalid asynchronous task identity")
	}
	return nil
}

// seedUploadTaskID cannot require the requested storage node: PVE's upload
// handler runs imgcopy on the API-entry node and scp's to another target node.
// WaitTask follows the node reported by this authenticated response. Config and
// content-delete endpoints retain their target-node checks in seedTaskID.
func seedUploadTaskID(up UPID) error {
	if up.Node() == "" {
		return fmt.Errorf("pve seed: missing or invalid upload task identity")
	}
	if err := seedTaskID(up, up.Node()); err != nil {
		return err
	}
	if strings.Split(string(up), ":")[5] != "imgcopy" {
		return fmt.Errorf("pve seed: unexpected upload task type")
	}
	return nil
}

// NodeDNS lists the DNS servers the node resolves through: what PVE's own drive tells a guest
// whose VM sets none.
func (c *Client) NodeDNS(ctx context.Context, node string) ([]string, error) {
	var d struct {
		DNS1 string `json:"dns1"`
		DNS2 string `json:"dns2"`
		DNS3 string `json:"dns3"`
	}
	if err := c.get(ctx, "/nodes/"+node+"/dns", nil, &d); err != nil {
		return nil, err
	}
	var out []string
	for _, v := range []string{d.DNS1, d.DNS2, d.DNS3} {
		if v != "" {
			out = append(out, v)
		}
	}
	return out, nil
}

// vmNameservers splits the VM's setting in the order given. Proxmox's own drive only splits it at spaces, but
// the field also takes commas and semicolons, and a seed must not carry "a,b" as one address.
func vmNameservers(cfg VMConfig) []string {
	return strings.FieldsFunc(cfg.Str("nameserver"), func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' })
}

// GuestDNS lists the DNS servers a server's cloud-init is given: the VM's own nameserver (from its template or
// the provider's fallback on a new static server), else the node's. A guest asks its first DNS server first.
func (c *Client) GuestDNS(ctx context.Context, node string, cfg VMConfig) ([]string, error) {
	if own := vmNameservers(cfg); len(own) > 0 {
		return own, nil
	}
	return c.NodeDNS(ctx, node)
}

// SeedDNS lists the DNS servers for a server's seed. With DHCP on the first NIC the VM's own nameserver is left out, so
// that it does not compete with the lease.
func (c *Client) SeedDNS(ctx context.Context, node string, cfg VMConfig) ([]string, error) {
	if addr, _ := ipconfigStatic(cfg.Str("ipconfig0")); addr == "" {
		return c.NodeDNS(ctx, node)
	}
	return c.GuestDNS(ctx, node, cfg)
}

// UploadISO stores a file on an iso-capable storage (POST .../upload, multipart). Needs
// Datastore.AllocateTemplate there. Returns the UPID of the copy.
func (c *Client) UploadISO(ctx context.Context, node, storage, filename string, data []byte) (UPID, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("content", "iso"); err != nil {
		return "", err
	}
	part, err := w.CreateFormFile("filename", filename)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var upid UPID
	path := "/nodes/" + node + "/storage/" + url.PathEscape(storage) + "/upload"
	err = c.doBody(ctx, "POST", path, &body, w.FormDataContentType(), &upid)
	if err == nil {
		err = seedUploadTaskID(upid)
	}
	return upid, err
}

// DeleteStorageVolume removes a volume from a storage (vol is the part after "storage:").
func (c *Client) DeleteStorageVolume(ctx context.Context, node, storage, vol string) error {
	up, err := c.startVolumeDelete(ctx, node, storage, vol)
	if err != nil {
		return err
	}
	return c.WaitTask(ctx, up) // the request only starts it: a delete that fails, fails here
}

func (c *Client) startVolumeDelete(ctx context.Context, node, storage, vol string) (UPID, error) {
	up, err := c.deleteTask(ctx, "/nodes/"+node+"/storage/"+url.PathEscape(storage)+"/content/"+url.PathEscape(vol), nil)
	if err == nil {
		err = seedTaskID(up, node)
	}
	return up, err
}

// ServerImageSlug reads the image slug out of a cached server row's data ("" = unknown).
func ServerImageSlug(data map[string]any) string {
	srv, _ := data["server"].(map[string]any)
	img, _ := srv["image"].(map[string]any)
	s, _ := img["id"].(string)
	return s
}
