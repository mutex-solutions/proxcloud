package pve

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

// A media plan is private job data. Only IDs enter through the API. Pin the
// exact attempt and its owner, not just the display name or storage ID.
type InstallDisc struct {
	ID, Owner, Volume string
}

type MediaInstall struct {
	Profile     string
	Compatible  bool
	Discs       []InstallDisc // installer, then optional drivers
	ServerID    string        // stable cloud row id; never a reusable VMID
	HeadroomPct float64       // live provider threshold, refreshed by the worker
}

const mediaServerPrefix = "pc-iso-"
const mediaCompatibleTag = "pc-sata-e1000"
const mediaAttachedTag = "pc-cd-attached"

func MediaServerID(tags string) string { return TagValue(tags, mediaServerPrefix) }

func MediaNIC(tags string) string {
	if MediaServerID(tags) != "" && HasTag(tags, mediaCompatibleTag) {
		return "e1000"
	}
	return "virtio"
}

var mediaID = regexp.MustCompile(`^[0-9a-f]{24}$`)

// MediaLibrary is backed by the same rows and row locks as URL import and delete.
type MediaLibrary interface {
	Get(context.Context, string, string, string) (media.Row, error)
	Claim(context.Context, string, string, string, string, bool) error
	AttachIntent(context.Context, string, string, string, string, string, bool) error
	BuildGone(context.Context, string, string, string) error
	BuildDiscs(context.Context, string, string) ([]media.Row, error)
	ReleaseExcept(context.Context, string, string, string, []string) error
	Ejected(context.Context, string, string, string) error
	RetiredClaims(context.Context, string, string) (map[string][]media.Row, error)
	ServerGone(context.Context, string, string, string, ...string) error
}

func (s *Service) mediaRow(ctx context.Context, project, id string) (media.Row, error) {
	if project == "" || s.Media == nil || !mediaID.MatchString(id) {
		return media.Row{}, media.ErrNotFound
	}
	row, err := s.Media.Get(ctx, s.ServiceID, project, id)
	if errors.Is(err, media.ErrNotFound) {
		row, err = s.Media.Get(ctx, s.ServiceID, "", id)
	}
	if err != nil {
		return media.Row{}, err
	}
	if row.ID != id || row.ServiceID != s.ServiceID || row.ProjectID != project && row.ProjectID != "" {
		return media.Row{}, media.ErrState
	}
	if row.ProjectID == "" && !row.CustomerReady() {
		// Keep the row for the boot path to recognize an already mounted
		// legacy disc without authorizing a new attachment or claim.
		return row, media.ErrCatalogUnverified
	}
	return row, s.mediaRowBinding(row)
}

func (s *Service) mediaRowBinding(row media.Row) error {
	if row.State != media.Ready || row.InFlight() || len(row.Attempts) != 1 || row.ClusterKey == "" || row.Size <= 0 || len(row.SHA256) != 64 {
		return media.ErrState
	}
	a := row.Attempts[0]
	if a.Name != "pc-"+row.ID+"-1.iso" || a.Node == "" || a.Storage != s.MediaStore || a.Storage == "" || a.Backing == "" || a.Size != row.Size || a.CTime <= 0 || row.Volume != a.Storage+":iso/"+a.Name {
		return media.ErrState
	}
	return nil
}

// The original backing fingerprint includes the upload node for a local
// store, but not for shared storage. Never infer locality from the upload node.
func (s *Service) mediaPresent(ctx context.Context, node string, r media.Row) (bool, error) {
	a := r.Attempts[0]
	cluster := s.C.MediaClusterKey(ctx, node)
	if cluster == "" || cluster != r.ClusterKey {
		return false, media.ErrState
	}
	if same, err := s.C.SameMediaBacking(ctx, node, a.Storage, a.Backing); err != nil || !same {
		return false, err
	}
	f, err := s.C.MediaFile(ctx, node, a.Storage, a.Name)
	if err != nil {
		return false, err
	}
	return f != nil && f.VolID == r.Volume && f.Size == a.Size && int64(f.CTime) == a.CTime && (f.SHA256 == "" || strings.EqualFold(f.SHA256, r.SHA256)), nil
}

// InstallNodes is used for placement, immediately before VM creation and
// again before boot. Only placement (server == "") may resolve unclaimed IDs.
func (s *Service) InstallNodes(ctx context.Context, project, target string, m *MediaInstall) (map[string]bool, error) {
	return s.installNodes(ctx, project, target, m, false)
}

func (s *Service) installNodes(ctx context.Context, project, target string, m *MediaInstall, preserveMounted bool) (map[string]bool, error) {
	if m == nil || !s.MediaProfiles.permits(m.hardware()) || len(m.Discs) < 1 || len(m.Discs) > 2 || target != "" && m.ServerID == "" ||
		m.Profile == MediaWindows && !m.Compatible && len(m.Discs) != 2 ||
		s.MediaOpen == nil || !s.MediaOpen(ctx) || s.MediaStore == "" || s.C.MediaStoreProblem(ctx, s.MediaStore) != "" {
		return nil, conflictf("Customer ISO installation is unavailable on this provider")
	}
	var rows []media.Row
	for i, d := range m.Discs {
		r, err := s.mediaRow(ctx, project, d.ID)
		if preserveMounted && target != "" && errors.Is(err, media.ErrCatalogUnverified) {
			err = s.mediaRowBinding(r) // require the existing claim and exact VM config below
		}
		if err != nil || i > 0 && d.ID == m.Discs[0].ID {
			return nil, conflictf("Choose ready ISO media available to this project")
		}
		resolved := InstallDisc{ID: r.ID, Owner: r.ProjectID, Volume: r.Volume}
		if target != "" && (resolved != d || !slices.Contains(r.UsedBy, m.ServerID)) {
			return nil, conflictf("The server no longer holds its ISO media")
		}
		m.Discs[i] = resolved
		rows = append(rows, r)
	}
	nodes, err := s.C.MediaNodes(ctx, s.MediaStore)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, n := range nodes {
		if !s.supportsMedia(n, m.hardware()) || target != "" && target != n.Node {
			continue
		}
		ok := true
		for _, r := range rows {
			if present, err := s.mediaPresent(ctx, n.Node, r); err != nil || !present {
				ok = false
				break
			}
		}
		if ok {
			allowed[n.Node] = true
		}
	}
	if len(allowed) == 0 {
		return nil, conflictf("No qualified node can open the selected ISO media")
	}
	return allowed, nil
}

func (m *MediaInstall) disk() string {
	if m.Compatible {
		return "sata0"
	}
	return "scsi0"
}

// S3 is not qualified: insist on explicit, stopped eject after install.
func (m *MediaInstall) bootOrder() string { return "order=sata4;" + m.disk() }

// configure leaves the boot order to setInstallBoot.
func (m *MediaInstall) configure(params map[string]string) {
	params["agent"] = "0"
	for i, d := range m.Discs {
		params["sata"+strconv.Itoa(i+4)] = d.Volume + ",media=cdrom"
	}
}

// setInstallBoot needs a call of its own after the CDs are attached: Proxmox
// takes the parameters of one call in random order and appends each new CD to
// the previous boot order, which can overwrite the order of the same call.
func (s *Service) setInstallBoot(ctx context.Context, m *MediaInstall, node string, vmid int, uuid string) error {
	cfg, err := s.VMConfigOf(ctx, node, vmid, uuid)
	if err != nil {
		return err
	}
	if cfg.Str("digest") == "" {
		return ErrBuildUnproven
	}
	up, err := s.C.SetVMConfig(ctx, node, vmid, map[string]string{"boot": m.bootOrder(), "digest": cfg.Str("digest")})
	if err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	if err != nil {
		return err
	}
	if cfg, err = s.VMConfigOf(ctx, node, vmid, uuid); err != nil {
		return err
	}
	if got := cfg.Str("boot"); got != m.bootOrder() {
		return fmt.Errorf("pve stored %q, not %q", got, m.bootOrder())
	}
	return nil
}

// Create only the blank build here. No CD, network, automatic start or
// credentials until the job has durably recorded the VM's UUID.
func (s *Service) blankInstall(ctx context.Context, req CreateServerReq, o CloneOpts) (int, UPID, error) {
	if req.SourceOK == nil || req.Cloned == nil || req.Publish == nil || req.Seed != nil || req.TemplateVMID != 0 || req.Linked || req.Pool != "" ||
		req.Password != "" || req.SSHKeys != "" || req.TargetNode == "" || req.Storage == "" || req.Bridge == "" || !mediaID.MatchString(req.Install.ServerID) {
		return 0, "", media.ErrState
	}
	demand, err := req.Install.DiskDemand(req.Spec.DiskGb)
	if err != nil {
		return 0, "", err
	}
	if req.Install.Profile == MediaWindows && (req.Spec.VCPUs < 2 || req.Spec.RAMMb < 4096 || req.Spec.DiskGb < 64) {
		return 0, "", media.ErrState
	}
	return s.takeVMIDRetry(ctx, o, nil, func(ctx context.Context, id int) (UPID, error) {
		if err := req.SourceOK(ctx); err != nil {
			return "", err
		}
		// cpu=host as in every image template. Proxmox's default, kvm64, is too
		// old for Enterprise Linux 9 and newer: their installers panic.
		params := map[string]string{"vmid": strconv.Itoa(id), "name": o.Name, "pool": o.Pool, "bios": "seabios", "scsihw": "virtio-scsi-pci",
			"vga": "std", "serial0": "socket", "agent": "0", "cpu": "host", req.Install.disk(): req.Storage + ":" + strconv.Itoa(req.Spec.DiskGb), "boot": "order=" + req.Install.disk()}
		req.Install.firmware(params, req.Storage)
		if req.Install.Profile != MediaBIOS {
			stores, err := s.C.NodeStorages(ctx, req.TargetNode)
			if err != nil {
				return "", err
			}
			if !slices.ContainsFunc(stores, func(st NodeStorage) bool {
				return st.Storage == req.Storage && st.Enabled == 1 && st.Total > 0 && st.Avail <= st.Total && slices.Contains(strings.Split(st.Content, ","), "images") &&
					StorageHasRoom(StorageNodeState{Active: st.Active == 1, Total: st.Total, Avail: st.Avail}, int64(demand)<<30, req.Install.HeadroomPct)
			}) {
				return "", ErrStorageFull
			}
			// No tags here: Proxmox checks a create's tags on /vms/<id> without
			// the pool, and the token's rights reach a VM only through its pool.
			// They go on with the first configuration write, the one that attaches
			// the CDs. Until then the build name, the recorded number and the UUID
			// say whose the VM is, and its removal takes its firmware disks along:
			// they are in its config.
			// A lost reply can still allocate both the root and firmware disks.
			// Persist the attempted number while holding the VMID lock. This is
			// not proof of ownership; the unique build name and UUID still are.
			if err := req.Cloned(ctx, id, ""); err != nil {
				return "", err
			}
		}
		up, err := s.C.CreateVM(ctx, req.TargetNode, params)
		if req.Install.Profile != MediaBIOS && up == "" && !vmidCreateRefused(err, id) && !holderRefused(err) {
			return "", &VMLeftError{VMID: id, Err: ErrBuildUnproven}
		}
		if err == nil && up == "" {
			return "", media.ErrState
		}
		return up, err
	})
}

func (s *Service) installBootOK(ctx context.Context, req CreateServerReq, node string, vmid int, uuid string) error {
	if _, err := s.installNodes(ctx, req.ProjectID, node, req.Install, true); err != nil {
		return err
	}
	vm := &ClusterResource{Node: node, VMID: vmid}
	cfg, err := s.mediaConfig(ctx, vm)
	if err != nil {
		return err
	}
	refs, err := customerSlots(cfg)
	if err != nil || mediaHardwareOf(cfg.Str("tags")) != req.Install.hardware() {
		return media.ErrState
	}
	if err := s.verifyMediaState(ctx, node, vmid, cfg, req.Install.hardware(), req.Storage); err != nil {
		return err
	}
	if len(refs) != len(req.Install.Discs) || vmConfigUUID(cfg) != uuid || cfg.Str("name") != req.Name || MediaServerID(cfg.Str("tags")) != req.Install.ServerID || cfg.Str("boot") != req.Install.bootOrder() || bootSlot(cfg) != req.Install.disk() || cfg.Str("sata5") != "" && len(req.Install.Discs) != 2 {
		return media.ErrState
	}
	if protected, err := s.mediaProtected(ctx, vm, cfg); err != nil || protected {
		return media.ErrState
	}
	for i, d := range req.Install.Discs {
		if seedCDVolume(cfg.Str("sata"+strconv.Itoa(i+4))) != d.Volume {
			return media.ErrState
		}
	}
	return nil
}
