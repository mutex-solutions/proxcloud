package pve

// write.go — VM lifecycle on one PVE cluster: clone-from-template create, delete,
// power verbs, resize, rename. The platform handler (cloud_writes_pve.go) is the
// HTTP face; everything cloud-touching lives here so it is testable against the
// httptest fake. Every mutation waits its UPID and reads back node-scoped state
// (cluster/resources lags pmxcfs — the read-back-after-wait discipline).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

// ServerSpec is the flavor demand of a create/resize (a neutral twin of the
// platform's pveflavor.Flavor — pve must not import platform packages).
type ServerSpec struct {
	Slug           string
	VCPUs          int
	RAMMb          int
	DiskGb         int
	StorageProfile string
	GPUModel       string
	GPUCount       int
}

// CreateServerReq drives CreateServer.
type CreateServerReq struct {
	ProjectID    string
	Region       string
	Name         string
	Spec         ServerSpec
	TemplateVMID int
	TemplateNode string
	ImageSlug    string
	Install      *MediaInstall `json:",omitempty"`
	Gateway      bool          `json:",omitempty"`
	// Publish records the no-destroy boundary before sending a possibly ambiguous rename.
	Publish       func(context.Context) error `json:"-"`
	Linked        bool                        `json:",omitempty"` // use the template's disk store; never fall back to a full clone
	Pool          string                      `json:",omitempty"` // explicit VM pool; "" = the project's pool
	TargetNode    string                      // scheduler pick; "" = template's node
	Storage       string                      // full-clone target storage; "" = template's
	Bridge        string                      // net0 override ("" = keep the template's NIC as cloned)
	SSHKeys       string                      // authorized_keys content (cloud-init)
	Password      string                      // cloud-init user password
	RootDiskGiB   int                         // ≥ template disk; 0 = flavor DiskGb
	GPUMappingIDs []string                    // reserved cluster PCI mappings for Spec.GPUModel, in guest order (nil = no GPU)
	// GPU is data.server.gpu of the server's row (GPURow), nil = no GPU.
	GPU map[string]any
	// SecurityGroups are firewall group ids the VM references (ServerSecurityGroups
	// resolves them; the platform always passes at least the project default).
	SecurityGroups []string
	// AssignIP picks net0's fixed address once the vmid is known, on a vnet whose zone has no
	// DHCP (nil = the zone's DHCP serves it). The caller owns the allocation and releases it
	// when CreateServer fails.
	AssignIP func(ctx context.Context, vmid int) (ip string, prefix int, gateway string, err error) `json:"-"`
	// Seed writes the server's NoCloud seed before its first boot (nil = PVE's own drive). It can wait long for its turn:
	// uuid is the VM's, to know it by then (VMConfigOf).
	Seed func(ctx context.Context, node string, vmid int, uuid string) error `json:"-"`
	// BuildName names the clone until the server is whole ("" = a new one, NewBuildName). A create that runs as a job
	// records it before the clone, so the job's next run finds what a run cut off left (building.go).
	BuildName string `json:"-"`
	// Cloned runs twice for a create that gets its server, for its job to record. First once PVE has accepted the
	// clone, with the clone's vmid and no uuid: the number can still turn out to be another create's, and it runs again
	// for the next one. Then once the clone's task is done, with the SMBIOS uuid PVE gave the VM: only that says which
	// VM is this create's, should the job's run stop later. An error undoes the clone.
	Cloned func(ctx context.Context, vmid int, uuid string) error `json:"-"`
	// CloneTask hears the task of an accepted clone right before Cloned does (nil = nobody): with it the job's next run
	// knows whether that clone is still at work (RemoveStoppedClone).
	CloneTask func(UPID) `json:"-"`
	// CloneIntent fences each dispatch, including a clone whose UPID reply is lost.
	CloneIntent func(ctx context.Context, vmid int) error `json:"-"`
	// SourceOK is asked right before each clone (nil = not asked): the wait for a vmid and the retries can take minutes,
	// in which the template can go and its vmid become another VM's. An error ends the create and is its answer.
	SourceOK func(ctx context.Context) error `json:"-"`
	// EgressDeny creates the server with its outbound traffic filtered (egressPolicy deny, egress.go): RecordEgress
	// stores what was asked first, then the platform's DNS rules, then policy_out DROP, all before the first boot.
	// false = policy_out ACCEPT, written explicitly whatever the clone inherited.
	EgressDeny   bool
	RecordEgress func(ctx context.Context, vmid int, uuid string) error `json:"-"`
	// SpreadGroup rides the VM's tags: the scheduler keeps a group's members apart.
	SpreadGroup string
	// LoadBalancerID marks the VM as a load balancer's appliance ("" for a tenant's server).
	LoadBalancerID string
	// CardsOK is asked right before GPUMappingIDs are attached (nil = not asked): a queue and the clone can take minutes, in
	// which a mapping can get another card. An error undoes the create and is its answer.
	CardsOK func(ctx context.Context) error `json:"-"`
	// StillWanted is asked once more just before the build gets its name (nil = not asked): an error undoes the
	// create and is its answer. The platform passes its gate on new usage, so a project that started its deletion
	// during the minutes of a create does not end up with a server its teardown has already passed by.
	StillWanted func(ctx context.Context) error `json:"-"`
	// createdUnix is the identity stamp, set by CreateServer.
	createdUnix int64
}

// vmTags renders the identity tags for a create/read-back.
func (r CreateServerReq) vmTags() string {
	tags := []string{TagManaged, FlavorTag(r.Spec.Slug), ImageTag(r.ImageSlug), ProfileTag(r.Spec.StorageProfile), CreatedTag(r.createdUnix)}
	if r.Install != nil {
		tags[2] = mediaServerPrefix + r.Install.ServerID
		tags = append(tags, mediaAttachedTag)
		if tag := r.Install.profileTag(); tag != "" {
			tags = append(tags, tag)
		}
		if r.Install.Compatible {
			tags = append(tags, mediaCompatibleTag)
		}
	}
	if r.Gateway {
		tags = append(tags, TagGateway)
	}
	if r.Spec.GPUModel != "" && r.Spec.GPUCount > 0 {
		tags = append(tags, GPUTag(r.Spec.GPUModel, r.Spec.GPUCount))
	}
	if r.SpreadGroup != "" {
		tags = append(tags, SpreadTag(r.SpreadGroup))
	}
	if r.LoadBalancerID != "" {
		tags = append(tags, LBTag(r.LoadBalancerID))
	}
	return JoinTags(tags...)
}

// createTimeout bounds one create end-to-end (full clones copy the whole disk).
const createTimeout = 15 * time.Minute

// CreateServer clones the template, applies the flavor + cloud-init config,
// resizes the root disk and starts the VM. Returns the cache row (the sync
// refreshes it within a cycle).
func (s *Service) CreateServer(ctx context.Context, req CreateServerReq) (*cloud.CloudResource, error) {
	if req.Gateway {
		if req.Install == nil || !IsCustomerGatewayVNet(req.Bridge) || req.AssignIP == nil || req.EgressDeny {
			return nil, conflictf("A gateway server needs an ISO and an address on a customer gateway network")
		}
		if err := s.ownedVnet(ctx, req.ProjectID, req.Bridge); err != nil {
			return nil, err
		}
	}
	if req.LoadBalancerID != "" {
		ctx = context.WithValue(ctx, applianceBuildKey{}, true)
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	pool := cmp.Or(req.Pool, s.PoolFor(req.ProjectID))
	if err := s.refuseWorkerGroups(ctx, req.ProjectID, req.SecurityGroups); err != nil {
		return nil, err
	}
	// A group whose members a rule allows takes only a server with an assigned address (memberset.go). Refused here,
	// before the clone; the attach below looks again under the lock.
	if req.AssignIP == nil && len(req.SecurityGroups) > 0 {
		sets, err := s.projectMemberSets(ctx, req.ProjectID)
		if err != nil {
			return nil, err
		}
		for _, g := range req.SecurityGroups {
			if slices.Contains(sets, MemberSetName(g)) {
				groups, err := s.projectGroups(ctx, req.ProjectID)
				if err != nil {
					return nil, err
				}
				return nil, errMemberOnDHCP(req.Name, groups[g])
			}
		}
	}

	// The clone is made under a build name and gets req.Name in the last write before the start (building.go).
	buildName := cmp.Or(req.BuildName, NewBuildName())
	var accepted func(int, UPID) error
	if req.Cloned != nil {
		accepted = func(id int, up UPID) error {
			if req.CloneTask != nil {
				req.CloneTask(up)
			}
			return req.Cloned(ctx, id, "")
		}
	}
	clone := CloneOpts{Name: buildName, Pool: pool, Target: req.TargetNode, Storage: req.Storage, Full: !req.Linked, beforeClone: req.CloneIntent}
	sourceOK := req.SourceOK
	if req.Linked {
		clone.Storage = ""
		sourceOK = func(ctx context.Context) error {
			if req.SourceOK != nil {
				if err := req.SourceOK(ctx); err != nil {
					return err
				}
			}
			if err := s.C.checkLinkedClone(ctx, req.TemplateNode, req.TemplateVMID); err != nil {
				return fmt.Errorf("linked clone: %w", err)
			}
			return nil
		}
	}
	net0, err := s.newServerNIC(ctx, req, MediaNIC(req.vmTags()))
	if err != nil {
		return nil, err
	}
	var vmid int
	var upid UPID
	if req.Install != nil {
		vmid, upid, err = s.blankInstall(ctx, req, clone)
	} else {
		vmid, upid, err = s.cloneRetry(ctx, req.TemplateNode, req.TemplateVMID, clone, sourceOK, accepted)
	}
	if err != nil {
		err = fmt.Errorf("pve create: clone: %w", err)
		if upid == "" {
			return nil, err
		}
		// A task was accepted: whatever its wait says, a clone may exist or still be written.
		err = s.undoClone(ctx, vmid, upid, buildName, err)
		if left := (*VMLeftError)(nil); errors.As(err, &left) {
			left.CloneOnly = true
		}
		return nil, err
	}
	node := req.TargetNode
	if node == "" {
		node = req.TemplateNode
	}

	uuid := "" // the VM's, once its config is read
	undo := func(cause error) error { return s.undoBuild(ctx, node, vmid, buildName, uuid, cause) }
	again := func(step func() error) error { return s.WhenFree(ctx, node, vmid, uuid, step) }

	// Every NIC the platform leaves on the VM carries firewall=1 — the cloned
	// template's NICs included — or no group / ipfilter applies to it.
	var cloned VMConfig
	err = whenFree(ctx, node, vmid, nil, func() (err error) { cloned, err = s.C.GetVMConfig(ctx, node, vmid); return err })
	if err == nil && req.Install == nil && cloned.Str("name") != buildName { // the clone went, and its number is another VM's
		err = ErrOtherVM
	}
	if err != nil {
		return nil, undo(fmt.Errorf("pve create: read config: %w", err))
	}
	uuid = vmConfigUUID(cloned)
	if req.Install != nil && (cloned.Str("name") != buildName || cloned.Str("digest") == "" || bootSlot(cloned) != req.Install.disk() || cloned.Str("lock") != "") {
		return nil, &VMLeftError{VMID: vmid, Err: ErrBuildUnproven}
	}
	if req.Install != nil {
		if err := s.verifyMediaState(ctx, node, vmid, cloned, req.Install.hardware(), req.Storage); err != nil {
			return nil, &VMLeftError{VMID: vmid, Err: err}
		}
	}
	if req.Cloned != nil {
		if uuid == "" { // PVE gives every clone one; without it the job could not know its server again and would build a second
			return nil, undo(errors.New("pve create: the clone has no SMBIOS uuid to record"))
		}
		if err := req.Cloned(ctx, vmid, uuid); err != nil {
			return nil, undo(fmt.Errorf("pve create: record the clone: %w", err))
		}
	}
	req.createdUnix = nowUTC().Unix()
	params := nicFirewallParams(cloned)
	drop := extraNICKeys(cloned)
	for _, k := range drop {
		delete(params, k)
	}
	ipconfig0, fixedIP := "ip=dhcp", ""
	if req.AssignIP != nil {
		ip, prefix, gw, aerr := req.AssignIP(ctx, vmid)
		if aerr != nil {
			return nil, undo(aerr)
		}
		fixedIP = ip
		ipconfig0 = fmt.Sprintf("ip=%s/%d", ip, prefix)
		if gw != "" && !req.Gateway {
			ipconfig0 += ",gw=" + gw
		}
		if !req.Gateway && IsCustomerGatewayVNet(req.Bridge) && gw != "" {
			// Clients use the gateway for DNS, even if the image names another resolver.
			params["nameserver"] = gw
		} else if fixedIP != "" && len(s.guestDNS) > 0 && (req.Gateway || len(vmNameservers(cloned)) == 0) {
			// Persist the fallback before the firewall and seed read it, even if the provider changes later.
			params["nameserver"] = strings.Join(s.guestDNS, " ")
		}
	}
	// Flavor + cloud-init + identity tags. sshkeys is the PVE quirk: the value must
	// be URI-encoded ONCE MORE inside the form encoding.
	for k, v := range map[string]string{
		"cores":     strconv.Itoa(req.Spec.VCPUs),
		"memory":    strconv.Itoa(req.Spec.RAMMb),
		"agent":     "1", // guest agent gives the sync its IP addresses
		"tags":      req.vmTags(),
		"ipconfig0": ipconfig0,
	} {
		params[k] = v
	}
	if len(req.GPUMappingIDs) > 0 {
		if req.CardsOK != nil {
			if err := req.CardsOK(ctx); err != nil {
				return nil, undo(err)
			}
		}
		for k, v := range GPUCreateParams(req.GPUMappingIDs) {
			params[k] = v
		}
	}
	if req.SSHKeys != "" {
		// PVE uri-unescapes the value: "+" stays literal, so spaces must be %20.
		params["sshkeys"] = strings.ReplaceAll(url.QueryEscape(strings.TrimSpace(req.SSHKeys)), "+", "%20")
	}
	if req.Password != "" {
		params["cipassword"] = req.Password
	}
	if req.Bridge != "" {
		params["net0"] = net0
	}
	if req.Install != nil {
		if err := req.SourceOK(ctx); err != nil {
			return nil, undo(err)
		}
		params["digest"] = cloned.Str("digest")
		req.Install.configure(params)
	}
	if req.LoadBalancerID != "" {
		// No package upgrade at an appliance's first boot (Proxmox's default is on, and its cloud-init then runs apt
		// over every package before the VM is of use). An image that carries the load balancer's packages would
		// still fetch from the mirror, and an upgrade of HAProxy or keepalived holds the first push
		// (ErrLBPackageBusy). The distribution's own timers upgrade the appliance later, as they do every day. A
		// tenant's server keeps Proxmox's default.
		params["ciupgrade"] = "0"
	}
	// An image made from a server with GPUs has them in its config: a server gets the cards placed for it, or none.
	for _, k := range inheritedDevices(cloned) {
		if _, set := params[k]; !set {
			drop = append(drop, k)
		}
	}
	// An image that an earlier release made from a server has that server's first password and keys in its config.
	login := slices.DeleteFunc(inheritedLogin(cloned), func(k string) bool { _, set := params[k]; return set })
	if len(login) > 0 {
		own, err := s.ownImage(ctx, req)
		if err != nil {
			return nil, undo(fmt.Errorf("pve create: read the image's pool: %w", err))
		}
		if own {
			drop = append(drop, login...)
		}
	}
	err = again(func() error {
		up, err := s.C.SetVMConfig(ctx, node, vmid, params, drop...)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		return err
	})
	if err != nil {
		// The clone exists but is misconfigured — destroy it rather than leak a
		// half-built VM into the pool (billing would meter it).
		return nil, undo(fmt.Errorf("pve create: configure: %w", err))
	}
	if req.Install != nil {
		if err := again(func() error { return s.setInstallBoot(ctx, req.Install, node, vmid, uuid) }); err != nil {
			return nil, undo(fmt.Errorf("pve create: boot order: %w", err))
		}
	}

	// Root disk grow (PVE cannot shrink; template smaller than flavor is the norm). A disk that is already as large
	// (a project image larger than the flavor's disk) is left. A grow that fails fails the create: the server would
	// come up with the template's few GiB and be reported, and billed, as the size that was asked for.
	rootGiB := req.RootDiskGiB
	if rootGiB == 0 {
		rootGiB = req.Spec.DiskGb
	}
	if rootGiB > 0 && req.Install == nil {
		if err := again(func() error { return s.growRootDisk(ctx, node, vmid, rootGiB) }); err != nil {
			return nil, undo(fmt.Errorf("pve create: grow root disk to %d GiB: %w", rootGiB, err))
		}
	}

	// Firewall before the first boot: a VM never runs unfiltered. Failure destroys
	// it rather than start it open. A clone inherits the source's firewall config, so a
	// server made from a project image starts from its groups: only the chosen ones stay. A chosen group deleted
	// while the clone ran refuses the create (attachNewServer).
	err = again(func() error { return s.newServerFirewall(ctx, req, node, vmid, fixedIP, uuid) })
	if err != nil {
		return nil, undo(fmt.Errorf("pve create: firewall: %w", err))
	}
	if req.Seed != nil {
		if err := req.Seed(ctx, node, vmid, uuid); err != nil {
			return nil, undo(fmt.Errorf("pve create: seed: %w", err))
		}
	}

	if req.StillWanted != nil {
		if err := req.StillWanted(ctx); err != nil {
			return nil, undo(err)
		}
	}

	// The build is whole: it gets its name. From here the VM is a server, whatever happens to this request; before,
	// it is RemoveStaleBuilds's.
	rename := map[string]string{"name": req.Name}
	if req.Install != nil {
		cfg, err := s.VMConfigOf(ctx, node, vmid, uuid)
		if err != nil || cfg.Str("name") != buildName || cfg.Str("digest") == "" {
			return nil, &VMLeftError{VMID: vmid, Err: ErrBuildUnproven}
		}
		if err := s.verifyMediaState(ctx, node, vmid, cfg, req.Install.hardware(), req.Storage); err != nil {
			return nil, &VMLeftError{VMID: vmid, Err: err}
		}
		rename["digest"] = cfg.Str("digest")
	}
	if req.Install != nil || req.Publish != nil {
		if err := req.Publish(ctx); err != nil {
			return nil, &VMLeftError{VMID: vmid, Err: err}
		}
		undo = func(cause error) error { return &VMLeftError{VMID: vmid, Err: cause} }
	}
	unnamed := undo
	undo = func(cause error) error {
		err := unnamed(cause)
		var left *VMLeftError
		if errors.As(err, &left) {
			left.Named = true
		}
		return err
	}
	waited := false
	err = again(func() error {
		if waited && req.StillWanted != nil { // the wait can be long
			if err := req.StillWanted(ctx); err != nil {
				return err
			}
		}
		waited = true
		up, err := s.C.SetVMConfig(ctx, node, vmid, rename)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		return err
	})
	if err != nil {
		return nil, undo(fmt.Errorf("pve create: finish: %w", err))
	}

	// A server that does not start is still the server that was asked for: it stays, stopped, and the answer says so.
	var startErr error
	if req.Install != nil {
		startErr = s.installBootOK(ctx, req, node, vmid, uuid)
	}
	if startErr == nil {
		startErr = s.startBuilt(ctx, node, vmid, uuid, req.StillWanted)
	}
	if errors.Is(startErr, ErrOtherVM) {
		return nil, undo(fmt.Errorf("pve create: start: %w", startErr))
	}

	// The server is made. A start that took the rest of the create's time does not take the server with it.
	read, done := context.WithTimeout(caller, opTimeout)
	defer done()
	var cr *cloud.CloudResource
	err = s.WhenFree(read, node, vmid, uuid, func() (err error) {
		cr, err = s.readBackServer(read, node, vmid, uuid, req, startErr)
		return err
	})
	if err != nil {
		// A VM with no row that keeps running would hold addresses the caller is about to give back.
		return nil, undo(err)
	}
	return cr, nil
}

// ownImage says whether the template of a create is the project's and not one of the operator, who may have put a key
// into it on purpose. One that is no longer listed counts as the project's: its login is not handed on unproven.
func (s *Service) ownImage(ctx context.Context, req CreateServerReq) (bool, error) {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return false, err
	}
	for _, vm := range rows {
		if vm.Type == "qemu" && vm.VMID == req.TemplateVMID {
			return vm.Pool == s.PoolFor(req.ProjectID), nil
		}
	}
	return true, nil
}

// DataCreateWarning is the key, on the row a create answers with, of what the create could not do on a server it
// still made (it did not start). The next sync writes the row without it; the server's fault says the same and stays until
// the next power action (CarryServerFault).
const DataCreateWarning = "createWarning"

const createNotStarted = "The server was created but could not be started. Start it from its page; if it does not start, contact support."

// ResumedServer is the server a create made whole before its run stopped (a restart after the rename): vmid holds
// req.Name, with the portal's tag, in the requested pool (the project's by default). It is started if it does not run and req.StillWanted lets
// it (a project suspended or being deleted since keeps it stopped), and read back as CreateServer answers. nil = vmid
// holds no such server, so nothing of that run is left there. uuid is the SMBIOS uuid of the VM the run cloned:
// another VM under vmid is not it, whatever its name. "" = not recorded (an earlier release ran the build): a VM with
// the name and the tag can then be this create's or another one's of that name, and the answer is ErrBuildUnproven.
// ErrBuildBusy: the VM is locked or its node is down; try again when its state is known.
func (s *Service) ResumedServer(ctx context.Context, req CreateServerReq, vmid int, uuid string) (*cloud.CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Type != "qemu" || r.VMID != vmid {
			continue
		}
		if r.Pool != cmp.Or(req.Pool, s.PoolFor(req.ProjectID)) || r.Template == 1 {
			return nil, nil
		}
		if r.NodeDown || r.Lock != "" {
			return nil, ErrBuildBusy
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, vmid)
		if err != nil {
			return nil, err
		}
		if cfg.Str("lock") != "" {
			return nil, ErrBuildBusy
		}
		if cfg.Str("name") != req.Name || !hasTag(cfg.Str("tags"), TagManaged) || (uuid != "" && vmConfigUUID(cfg) != uuid) ||
			(req.LoadBalancerID != "" && LBOfTags(cfg.Str("tags")) != req.LoadBalancerID) {
			return nil, nil
		}
		if uuid == "" {
			return nil, ErrBuildUnproven
		}
		req.createdUnix, _ = strconv.ParseInt(CreatedStamp(cfg.Str("tags")), 10, 64)
		st, err := s.C.GetVMStatus(ctx, r.Node, vmid)
		if err != nil {
			return nil, err
		}
		var startErr error
		if st.Status != "running" && (req.StillWanted == nil || req.StillWanted(ctx) == nil) {
			if req.Install != nil {
				startErr = s.installBootOK(ctx, req, r.Node, vmid, uuid)
			}
			if startErr == nil {
				startErr = s.beforeGatewayStart(ctx, &r, cfg, false)
			}
			if startErr == nil {
				startErr = s.startBuilt(ctx, r.Node, vmid, uuid, req.StillWanted)
			}
		}
		if errors.Is(startErr, ErrOtherVM) {
			return nil, startErr
		}
		return s.readBackServer(ctx, r.Node, vmid, uuid, req, startErr)
	}
	return nil, nil
}

// growRootDisk grows the boot disk to gib, and does nothing for a disk that is already that large or a VM without
// a boot disk (bootSlot). The sizes are compared in bytes, as ResizeServer does: ParseDisks rounds up, so a 3584M disk
// would count as the 4 GiB it is not. A size too large to count in bytes fails, as Proxmox refused it before.
func (s *Service) growRootDisk(ctx context.Context, node string, vmid, gib int) error {
	target, err := volumeTargetBytes(gib)
	if err != nil {
		return err
	}
	cfg, err := s.C.GetVMConfig(ctx, node, vmid)
	if err != nil {
		return err
	}
	slot := bootSlot(cfg)
	if slot == "" {
		return nil
	}
	if cur, ok := diskSizeBytes(cfg.Str(slot)); ok && cur >= target {
		return nil
	}
	up, err := s.C.ResizeDisk(ctx, node, vmid, slot, fmt.Sprintf("%dG", gib))
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, up)
}

// VMLeftError: a create failed and the VM it made is not known to be gone. Its addresses stay held, since the VM may
// still be using them. Unless Named, the VM still has its build name, so no sync takes it for a server: RemoveStaleBuilds
// destroys it once it is past buildingGrace, and the sync frees its addresses then. Named: the create had begun to give the
// VM its name, so it can be whole, and the sync then gives it a row. Only another look tells (RemoveBuild, ResumedServer).
type VMLeftError struct {
	VMID  int
	Err   error
	Named bool
	// CloneOnly: the create ended at its clone. The VM has no address, no network and no tag of the create, and nothing
	// has to wait for it: one that Proxmox finishes later comes into the pool under its build name.
	CloneOnly bool
}

func (e *VMLeftError) Error() string {
	return fmt.Sprintf("pve create: vm %d not confirmed destroyed: %v", e.VMID, e.Err)
}
func (e *VMLeftError) Unwrap() error { return e.Err }

// leftUnlessGone answers cause when the cluster does not list vmid and its id is free, and a VMLeftError when it is not so
// or cannot be asked. Asking the VM itself cannot tell: a token whose rights come from the pool gets 403 for a VM that
// left it.
func (s *Service) leftUnlessGone(ctx context.Context, vmid int, cause error) error {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil || slices.ContainsFunc(rows, func(r ClusterResource) bool { return r.Type == "qemu" && r.VMID == vmid }) {
		return &VMLeftError{VMID: vmid, Err: cause}
	}
	if free, err := s.C.VMIDFree(ctx, vmid); err != nil || !free { // the list can lag a clone by seconds
		return &VMLeftError{VMID: vmid, Err: cause}
	}
	return cause
}

type applianceBuildKey struct{}

// An appliance build runs under the balancer's lease. Once lost, even a VM
// that still has the right UUID may have been taken back by the next holder.
func buildCleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Value(applianceBuildKey{}) == nil {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, opTimeout)
}

// undoBuild destroys the VM of a create that failed or stopped and answers cause, or a VMLeftError unless PVE confirms
// the VM is gone: its destroy task ended well, or the cluster does not list it and its id is free. It has its own clock:
// the create's may be what ran out.
//
// The vmid alone does not say that the VM is still the create's, so that is asked before the stop and again before the
// destroy: the stop's task can take minutes, in which the number can go to another create. A job that lost its lease
// leaves the VM to its next run (VMLeftError), which removes it (RemoveBuild) and gives back what it held, or has taken
// it as its server by now. That holds also when the lease went after the create had ended for another reason, such as a
// stop of its process (durablejobs.LeaseLost). Any other caller destroys only the VM of uuid, or of buildName while
// uuid is not known ("").
func (s *Service) undoBuild(ctx context.Context, node string, vmid int, buildName, uuid string, cause error) error {
	create := ctx
	ctx, cancel := buildCleanup(ctx)
	defer cancel()
	// ours: the VM is this create's to touch. Otherwise answer is what the undo ends with.
	ours := func() (ok bool, answer error) {
		if errors.Is(cause, durablejobs.ErrLeaseLost) || durablejobs.LeaseLost(create) {
			return false, &VMLeftError{VMID: vmid, Err: cause}
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid) // the uuid in effect: one that waits for a start proves nothing
		switch {
		case err != nil: // gone, or on another node, or not to be read: whose it is cannot be told, so it is not touched
			return false, s.leftUnlessGone(ctx, vmid, cause)
		case MediaServerID(cfg.Str("tags")) != "" && cfg.Str("name") != buildName:
			return false, &VMLeftError{VMID: vmid, Err: cause}
		case uuid != "" && vmConfigUUID(cfg) == uuid, uuid == "" && cfg.Str("name") == buildName:
			if err := s.verifyInstalledState(ctx, node, vmid, cfg); err != nil {
				return false, &VMLeftError{VMID: vmid, Err: errors.Join(cause, err)}
			}
			return true, nil
		case vmConfigUUID(cfg) == "": // nothing to tell it by, and it can be this create's, named meanwhile
			return false, &VMLeftError{VMID: vmid, Err: cause}
		}
		return false, cause // another create's VM holds the number: nothing of this create is left
	}
	if ok, answer := ours(); !ok {
		return answer
	}
	if up, err := s.C.StopVM(ctx, node, vmid); err == nil {
		_ = s.C.WaitTask(ctx, up)
	}
	if ok, answer := ours(); !ok {
		return answer
	}
	// Its own disks only: a volume that stood under its number before it (PassOver) can be somebody's.
	up, err := s.C.DeleteVMConfigDisks(ctx, node, vmid)
	if err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	if err == nil {
		return cause
	}
	return s.leftUnlessGone(ctx, vmid, cause)
}

// destroyBestEffort reaps a half-created VM with its own disks, as undoBuild does (stop → delete, errors swallowed).
func (s *Service) destroyBestEffort(ctx context.Context, node string, vmid int) {
	if up, err := s.C.StopVM(ctx, node, vmid); err == nil {
		_ = s.C.WaitTask(ctx, up)
	}
	if up, err := s.C.DeleteVMConfigDisks(ctx, node, vmid); err == nil {
		_ = s.C.WaitTask(ctx, up)
	}
}

// readBackServer builds the cache row from node-scoped live state.
func (s *Service) readBackServer(ctx context.Context, node string, vmid int, uuid string, req CreateServerReq, startErr error) (*cloud.CloudResource, error) {
	st, err := s.C.GetVMStatus(ctx, node, vmid)
	if err != nil {
		return nil, fmt.Errorf("pve create: read back vm %d: %w", vmid, err)
	}
	r := ClusterResource{
		VMID: vmid, Name: st.Name, Node: node, Status: st.Status, Lock: st.Lock,
		Pool:   s.PoolFor(req.ProjectID),
		Tags:   req.vmTags(),
		MaxCPU: float64(req.Spec.VCPUs), MaxMem: int64(req.Spec.RAMMb) << 20,
		MaxDisk: int64(req.Spec.DiskGb) << 30,
	}
	if st.MaxDisk > 0 { // a project image can be larger than the flavor's disk
		r.MaxDisk = st.MaxDisk
	}
	if r.Name == "" {
		r.Name = req.Name
	}
	now := nowUTC()
	data := s.ReadServerData(ctx, r)
	s.StampMedia(ctx, r, data)
	s.StampNetworkSpeed(ctx, r, nil, data)
	if _, err := s.VMConfigOf(ctx, node, vmid, uuid); err != nil { // what was read is of the VM that holds the number now
		return nil, fmt.Errorf("pve create: read back vm %d: %w", vmid, err)
	}
	srv := data["server"].(map[string]any)
	if req.GPU != nil {
		srv["gpu"] = req.GPU
	}
	if uuid != "" { // who the row stands for: the GPU hold, the guarded delete and the attachments are checked against it
		data[vmUUIDKey] = uuid
	}
	if startErr != nil {
		slog.Warn("pve create: the server was created but its start failed", "project", req.ProjectID, "vmid", vmid, "node", node, "status", st.Status, "err", startErr)
		if st.Status != "running" { // else the start came through after all
			data[DataCreateWarning] = createNotStarted
			srv["fault"] = map[string]any{"message": createNotStarted}
		}
	}
	return &cloud.CloudResource{
		ExternalID: strconv.Itoa(vmid),
		ProjectID:  req.ProjectID,
		Region:     req.Region,
		Type:       cloud.TypeServer,
		Data:       data,
		CreatedAt:  &now, UpdatedAt: &now,
		Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now},
	}, nil
}

// opTimeout bounds one power/config operation.
const opTimeout = 5 * time.Minute

// PoweredOn reports a VM holding a QEMU process, which has to be stopped before it is off or can be destroyed. A suspended VM
// reads "paused", not "running": a project's VMs are paused while it is DISABLED, and its members can still stop and delete them.
func (r *ClusterResource) PoweredOn() bool { return r.Status == "running" || r.Status == "paused" }

// ErrNotInProject is ResolveVM refusing a vmid that names no VM of the project's pool. Tenant input reaches it (an attach
// target, a load balancer member), so callers answer it as a missing server, not as a failing backend.
var ErrNotInProject = errors.New("pve: server not in this project")

func (s *Service) newServerFirewall(ctx context.Context, req CreateServerReq, node string, vmid int, fixedIP, uuid string) error {
	err := s.clearVMRules(ctx, node, vmid)
	if err == nil {
		err = s.fwLocked(ctx, func(ctx context.Context) error {
			if req.Gateway {
				cfg, err := s.VMConfigOf(ctx, node, vmid, uuid)
				if err != nil {
					return err
				}
				if err := s.ensureGatewayRules(ctx, node, vmid, cfg); err != nil {
					return err
				}
			}
			return s.attachNewServer(ctx, req, node, vmid, fixedIP)
		})
	}
	if err == nil {
		err = s.SecureVM(ctx, node, vmid)
	}
	if err == nil && fixedIP != "" && !req.Gateway {
		err = s.SetIPFilter(ctx, node, vmid, "net0", []string{fixedIP + "/32"})
	}
	if err == nil && !req.EgressDeny {
		err = s.writeOpenEgress(ctx, node, vmid)
	}
	if err == nil && req.EgressDeny {
		if req.RecordEgress != nil {
			err = req.RecordEgress(ctx, vmid, uuid)
		}
		if err == nil {
			_, err = s.DenyEgress(ctx, node, vmid)
		}
	}
	return err
}

// attachNewServer gives a server being created its groups, under the firewall lock. The groups were resolved before
// the clone, which takes its time: one deleted since is refused here, because a server that names a missing group
// stops every firewall update on its node. The server joins the members of each group a rule names.
func (s *Service) attachNewServer(ctx context.Context, req CreateServerReq, node string, vmid int, fixedIP string) error {
	if len(req.SecurityGroups) == 0 {
		return nil // a load balancer's appliance: its rules are its listeners'
	}
	groups, err := s.projectGroups(ctx, req.ProjectID)
	if err != nil {
		return err
	}
	for _, g := range req.SecurityGroups {
		name, owned := groups[g]
		if !owned {
			return conflictf("Security group %s was deleted while the server was being created", g)
		}
		set, named, err := s.memberSetOf(ctx, req.ProjectID, g)
		if err != nil {
			return err
		}
		if named && fixedIP == "" {
			return errMemberOnDHCP(req.Name, name)
		}
		if err := s.C.addServerGroupRule(ctx, node, vmid, g, req.Gateway); err != nil {
			return err
		}
		if named {
			if err := s.addMember(ctx, set, fixedIP); err != nil {
				return err
			}
		}
	}
	return nil
}

type applianceIdentityKey struct{}

// WithApplianceIdentity holds a subsequent BindVM to the appliance selected
// before the delete, not merely to the first VM seen after admission.
func WithApplianceIdentity(ctx context.Context, vm ClusterResource) context.Context {
	return context.WithValue(ctx, applianceIdentityKey{}, vm)
}

type serverIdentityKey struct{}

// WithServerIdentity holds every BindVM under ctx to the VM of this SMBIOS uuid, the one a record of the portal names,
// and not to whichever VM the first look finds: a VM of the bound number with another uuid, or with none, is refused
// with an error that is ErrOtherVM. The uuid is the one in effect, not one that waits for the next start. A delete then
// looks at the VM once more before each step that changes something: protection, the stop, the destroy. The uuid proves the
// VM, not what else carries its number: disks that its config does not name stay (DeleteVMConfigDisks), and so do backups
// of a VM with another uuid (DeleteServerBackups). A VM that is gone stays what it was, no error.
func WithServerIdentity(ctx context.Context, uuid string) context.Context {
	return context.WithValue(ctx, serverIdentityKey{}, uuid)
}

// vmBinding is what BindVM puts in a ctx.
type vmBinding struct {
	vmid                int
	check               func(ctx context.Context, tags string) error
	uuid                string // the VM's, once it was read
	seen                bool   // a positive identity check, even if its config had no UUID
	gone                bool   // a look found no VM
	requireUUID         bool   // guarded retirement proved the VM's current UUID
	backupDeleteChecked bool   // guarded retirement proved absence under the backup-creation lock
	backupDeleteProject string // the pool covered by that inventory
}

type vmBindingKey struct{}

// BindVM holds an operation that ends a server, or gives it another disk, to one VM. The operation finds its server by
// number at every step, with waits in between (a lock, the project's lease, a stop), and PVE gives the number of a VM that
// is gone to the next one, which can be a worker of a Kubernetes cluster. So under the ctx it answers each look at the
// server also reads the VM's config: one that cannot be read is an error, another VM than the one seen before, or any VM
// after a look that found none, is a ConflictError, and check is asked about the VM's tags (sameVM).
func BindVM(ctx context.Context, externalID string, check func(ctx context.Context, tags string) error) context.Context {
	vmid, err := strconv.Atoi(externalID)
	if err != nil {
		return ctx // no VM has this id: ResolveVM refuses it
	}
	return context.WithValue(ctx, vmBindingKey{}, &vmBinding{vmid: vmid, check: check})
}

func boundTo(ctx context.Context, vmid int) *vmBinding {
	if b, _ := ctx.Value(vmBindingKey{}).(*vmBinding); b != nil && b.vmid == vmid {
		return b
	}
	return nil
}

// sameVM refuses vm, whose config was just read as cfg, when ctx is bound to its number (BindVM) and it is not the VM the
// operation began with, or is one the binding's check refuses. A VM that a failed restore cut down has no uuid and no tags.
func sameVM(ctx context.Context, vm *ClusterResource, cfg VMConfig) error {
	if err := refuseMetalPort(vm.Pool, cfg.Str("tags")); err != nil {
		return err
	}
	if row := gatewayRow(ctx, vm, cfg); row != nil && !missingRestoreUUID(cfg) {
		if expected := vmRowUUID(row); expected == "" || expected != vmConfigUUID(cfg) {
			return conflictf("The server identity changed; reload the page")
		}
	}
	b := boundTo(ctx, vm.VMID)
	if b == nil {
		return nil
	}
	if want, ok := ctx.Value(applianceIdentityKey{}).(ClusterResource); ok {
		tags := cfg.Str("tags") // the cluster list can still show the previous VM
		if want.VMID != vm.VMID || vm.Template != 0 || cfg.Int("template") != 0 || LBOfTags(tags) == "" ||
			LBOfTags(tags) != LBOfTags(want.Tags) || CreatedStamp(tags) != CreatedStamp(want.Tags) {
			return conflictf("The load balancer appliance changed before deletion")
		}
	}
	// ResolveVM and holder mutation proofs both read the bound source here.
	// A role mismatch is sticky even if a later failure read looks clean.
	if roles, ok := ctx.Value(guardedRolesKey{}).(guardedRoles); ok {
		if err := roles.check(cfg); err != nil || vmConfigUUID(cfg) != b.uuid {
			return errGuardedRolesChanged
		}
	}
	if len(cfg) == 0 {
		return fmt.Errorf("pve: vm %d answered no config", vm.VMID)
	}
	uuid := vmConfigUUID(cfg)
	if want, ok := ctx.Value(serverIdentityKey{}).(string); ok && (want == "" || uuid != want) {
		return fmt.Errorf("%w: %w", ErrOtherVM, conflictf("The VM of this server was replaced by another one, which was not changed"))
	}
	if b.gone || uuid != b.uuid && (b.requireUUID || b.uuid != "" && uuid != "") {
		return conflictf("The VM of this server was replaced by another one, which was not changed. Reload the page and try again")
	}
	b.uuid = cmp.Or(b.uuid, uuid)
	if err := b.check(ctx, cmp.Or(cfg.Str("tags"), vm.Tags)); err != nil {
		return err
	}
	b.seen = true
	return nil
}

// ResolveVM finds a pool VM by vmid string, verifying pool membership — the
// per-op ownership re-check (platform-is-the-PDP): a cached row names the vmid,
// but the pool is re-verified against the live cluster before any mutation.
// Under a ctx of BindVM the VM is also held to be the one the operation began with.
// No VM and no error means that the VM is proved gone (VMGone), not only missing from the list.
func (s *Service) ResolveVM(ctx context.Context, projectID, externalID string) (*ClusterResource, error) {
	vmid, err := strconv.Atoi(externalID)
	if err != nil {
		return nil, fmt.Errorf("%w: bad vmid %q", ErrNotInProject, externalID)
	}
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	if rows == nil { // an answer without a list: a cluster with no VM answers an empty one
		return nil, errors.New("pve: the VM list came back without data")
	}
	pool := s.PoolFor(projectID)
	for i := range rows {
		if rows[i].Type == "qemu" && rows[i].VMID == vmid {
			if rows[i].Pool != pool {
				return nil, fmt.Errorf("%w: vm %d is not in project pool %s", ErrNotInProject, vmid, pool)
			}
			if err := refuseMetalPort(rows[i].Pool, rows[i].Tags); err != nil {
				return nil, err
			}
			// cluster/resources lags a just-finished task by seconds: pool and node come
			// from it, power state, name and config from the node itself (when it answers).
			r := &rows[i]
			if !r.NodeDown {
				if st, err := s.C.GetVMStatus(ctx, r.Node, vmid); err != nil {
					r.StatusErr = err
				} else if st.Status == "" { // nothing in it: what the list says of the VM, its tags too, must stay
					r.StatusErr = fmt.Errorf("pve: vm %d answered no status", vmid)
				} else {
					r.Status, r.Lock = st.Status, st.Lock
					r.Tags, r.MaxCPU, r.MaxMem, r.MaxDisk = st.Tags, st.CPUs, st.MaxMem, st.MaxDisk
					if st.Name != "" { // an answer without a name must not hide a build the list names
						r.Name = st.Name
					}
					if st.QMPStatus == "paused" { // a suspended billing profile or disabled project
						r.Status = "paused"
					}
				}
			}
			if err := refuseMetalPort(r.Pool, r.Tags); err != nil {
				return nil, err
			}
			// A VM whose create has not finished is nobody's server yet (building.go). The list keeps the build name
			// for seconds after the create's rename: its name counts only when the node could not be asked.
			if IsBuildName(r.Name) || strings.HasPrefix(r.Name, imageJobPrefix) {
				return nil, fmt.Errorf("%w (vm %d)", ErrBuilding, vmid)
			}
			gateway := gatewayRow(ctx, r, nil) != nil
			if b := boundTo(ctx, vmid); b != nil || gateway {
				read := s.C.GetVMConfig
				if gateway || b.requireUUID || ctx.Value(applianceIdentityKey{}) != nil || ctx.Value(serverIdentityKey{}) != nil {
					read = s.C.GetVMConfigCurrent
				}
				cfg, err := read(ctx, r.Node, vmid)
				if err == nil {
					err = sameVM(ctx, r, cfg)
				}
				if err != nil {
					return nil, err
				}
				rememberGateway(r, cfg)
				if gateway { // the row keeps the role that a restore or a rollback took from the tags
					r.Tags = addTag(r.Tags, TagGateway)
				}
			}
			return r, nil
		}
	}
	b := boundTo(ctx, vmid)
	if b != nil && (b.requireUUID || ctx.Value(applianceIdentityKey{}) != nil) {
		return nil, conflictf("The server's VM is no longer visible; its deletion could not be verified")
	}
	// The caller archives the row and gives back what it held: a list that only hides the VM is no reason for that.
	if err := s.VMGone(ctx, rows, vmid, ""); err != nil {
		return nil, err
	}
	if b != nil {
		b.gone = true
	}
	return nil, nil
}

// ReadServerData projects the node's current VM config and any available guest addresses.
func (s *Service) ReadServerData(ctx context.Context, r ClusterResource) map[string]any {
	cfg, err := s.C.GetVMConfig(ctx, r.Node, r.VMID)
	if err != nil {
		return ServerData(r, nil, nil)
	}
	var ifaces []AgentInterface
	if shouldReadServerAgent(r) {
		if MediaServerID(r.Tags) != "" {
			ifaces, _ = s.C.inventoryAgentInterfaces(ctx, r.Node, r.VMID)
		} else {
			ifaces, _ = s.C.AgentNetworkInterfaces(ctx, r.Node, r.VMID)
		}
	}
	return s.observedServerData(ctx, r, cfg, ifaces, nil, func() map[string]int { return s.installBridgeMTUs(ctx) })
}

// ipconfigAddr extracts the static address of an ipconfigN value ("" for dhcp or none).
func ipconfigAddr(val string) string {
	for _, p := range strings.Split(val, ",") {
		if v, ok := strings.CutPrefix(p, "ip="); ok && v != "dhcp" && v != "manual" {
			addr, _, _ := strings.Cut(v, "/")
			return addr
		}
	}
	return ""
}

// DeleteServer stops (hard) and destroys a VM.
func (s *Service) DeleteServer(ctx context.Context, projectID, externalID string) error {
	return s.deleteServer(ctx, projectID, externalID, nil)
}

// A non-nil retention plan means this operation has seen the VM and expects to destroy only its original boot disk and CDs.
func (s *Service) deleteServer(ctx context.Context, projectID, externalID string, expected map[string]bool) error {
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return err
		}
		defer release()
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opTimeout)
		defer cancel()
	}
	gone := func() error { // already, or since the first look
		if expected != nil {
			return conflictf("The server disappeared from the VM list before deleting it. Reload the page and try again")
		}
		return nil
	}
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if vm == nil {
		return gone()
	}
	var check func(VMConfig) error
	if expected != nil {
		check = func(cfg VMConfig) error { return checkRetainedServerDisks(vm, cfg, expected) }
	}
	if s.HolderOperations != nil {
		return s.deleteFencedServer(ctx, projectID, vm, false, check)
	}
	// HA would restart what we stop below.
	if err := s.disableProtectionOn(ctx, vm); err != nil {
		return err
	}
	s.waitReplicaRemoved(ctx, vm.VMID)
	identified := ctx.Value(serverIdentityKey{}) != nil
	if identified { // the wait above can be long
		if vm, err = s.ResolveVM(ctx, projectID, externalID); err != nil {
			return err
		}
		if vm == nil {
			return gone()
		}
	}
	if vm.PoweredOn() {
		if up, err := s.C.StopVM(ctx, vm.Node, vm.VMID); err == nil {
			_ = s.C.WaitTask(ctx, up)
		}
	}
	var proof holderProof
	b := boundTo(ctx, vm.VMID)
	guarded := b != nil && b.requireUUID
	if guarded || ctx.Value(applianceIdentityKey{}) != nil || identified {
		// Resolve again immediately before dispatch, not just before the
		// stop/protection waits. An incomplete census is not a destroy.
		vm, err = s.ResolveVM(ctx, projectID, externalID)
		if err != nil {
			return err
		}
		if vm == nil { // only with WithServerIdentity: the others refuse that
			return gone()
		}
		if guarded {
			proof = holderProof{Kind: "delete", Pool: s.PoolFor(projectID), Source: holderVMIdentity{Node: vm.Node, VMID: vm.VMID, UUID: "uuid=" + b.uuid}}
		}
	}
	if check != nil {
		cfg, err := s.holderCurrentConfig(ctx, vm.Node, vm.VMID)
		if err != nil {
			return conflictf("The server's disk configuration could not be verified before deleting it: %v", err)
		}
		if err := sameVM(ctx, vm, cfg); err != nil {
			return err
		}
		if err := check(cfg); err != nil {
			return err
		}
	}
	destroy := s.C.DeleteVM
	if identified {
		destroy = s.C.DeleteVMConfigDisks
	}
	up, err := destroy(ctx, vm.Node, vm.VMID)
	if err != nil {
		if guarded && !holderRefused(err) {
			return fmt.Errorf("%w: %w", ErrGuardedDestroyUncertain, err)
		}
		return err
	}
	if guarded {
		parts := strings.Split(string(up), ":")
		if !validHolderUPID(up, proof.Source) || parts[5] != "qmdestroy" || parts[6] != strconv.Itoa(vm.VMID) {
			return fmt.Errorf("%w: destroy returned no valid task for this VM", ErrGuardedDestroyUncertain)
		}
		if observed := s.C.WaitTaskBounded(ctx, up, opTimeout); observed.Outcome != TaskSucceeded {
			return fmt.Errorf("%w: destroy task was not verified: %w", ErrGuardedDestroyUncertain, observed.Err)
		}
		// Use the same positive pool read as the journaled path; a successful
		// task plus an authorized pool read must confirm removal of this VM.
		gone, err := s.holderDeleteEffect(ctx, &HolderOperation{Proof: proof, UPID: up})
		if err != nil {
			return fmt.Errorf("%w: cannot verify server removal: %w", ErrGuardedDestroyUncertain, err)
		}
		if !gone {
			return fmt.Errorf("%w: cannot verify server removal in its pool", ErrGuardedDestroyUncertain)
		}
		return nil
	}
	return s.C.WaitTask(ctx, up)
}

// PowerAction runs one FE power verb. It answers once Proxmox has accepted the task and returns its UPID; a refusal
// Proxmox answers at once (a 403, a VM that is not running, a host that is down, a lock "got timeout") is still an
// error here. An UPID of "" is a no-op (the VM is already in the state asked for). FollowPowerTask waits for the
// task; the API answers at acceptance and shows a later failure on the server's row.
func (s *Service) PowerAction(ctx context.Context, projectID, externalID, verb string) (UPID, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return "", err
	}
	if vm == nil {
		return "", fmt.Errorf("pve: vm %s not found", externalID)
	}
	if vm.NodeDown { // what follows reads a stop of a VM that is not running as already done
		return "", conflictf("The host of this server is down. Try again when it is back")
	}
	running := vm.Status == "running"
	var up UPID
	if verb != "STOP" && verb != "SHUTDOWN" && verb != "SHUTOFF" && !(verb == "START" && running) {
		check := ctx
		if verb == "REBOOT_HARD" || verb == "HARDREBOOT" {
			check = context.WithValue(ctx, gatewayResetKey{}, true)
		}
		if err := s.beforeMediaStart(check, projectID, vm, false); err != nil {
			return "", err
		}
	}
	switch verb {
	case "START":
		if running {
			return "", nil
		}
		if vm.Status == "paused" { // a resume that did not reach it: a project that can start things is not held
			up, err = s.C.ResumeVM(ctx, vm.Node, vm.VMID)
			break
		}
		up, err = s.C.StartVM(ctx, vm.Node, vm.VMID)
	case "STOP", "SHUTOFF", "SHUTDOWN":
		if !vm.PoweredOn() {
			// An accepted start may not have reached QEMU yet. Do not answer that the VM stayed stopped.
			starting, err := s.C.TaskRunning(ctx, vm.Node, vm.VMID, "qmstart")
			if err != nil {
				return "", err
			}
			if starting {
				return "", conflictf("The server is still starting. Try stopping it again in a moment")
			}
			status, err := s.C.GetVMStatus(ctx, vm.Node, vm.VMID)
			if err != nil {
				return "", err
			}
			if status.Status == "stopped" {
				if !HasTag(vm.Tags, tagProtected) && !HasTag(status.Tags, tagProtected) {
					return "", nil
				}
				// A finished qmstart of an HA VM only asked HA: QEMU stays stopped until HA starts it.
				ha, err := s.C.ListHAResources(ctx)
				if err != nil {
					return "", err
				}
				if ha == nil {
					return "", conflictf("The server's power state is not known. Try again in a moment")
				}
				sid := "vm:" + strconv.Itoa(vm.VMID)
				if slices.ContainsFunc(ha, func(h HAResource) bool {
					return h.SID == sid && h.State != "stopped" && h.State != "disabled" && h.State != "ignored"
				}) {
					return "", conflictf("HA has not stopped requesting the server to run. Try stopping it again in a moment")
				}
				return "", nil
			} else if status.Status != "running" && status.Status != "paused" {
				return "", conflictf("The server's power state is not known. Try again in a moment")
			}
		}
		up, err = s.C.ShutdownVM(ctx, vm.Node, vm.VMID, 60) // forceStop: PVE stops a paused VM at once
	case "REBOOT_SOFT", "SOFTREBOOT", "REBOOT":
		if !running {
			return "", conflictf("Server %s is not running", vm.Name)
		}
		up, err = s.C.RebootVM(ctx, vm.Node, vm.VMID)
	case "REBOOT_HARD", "HARDREBOOT":
		if !running {
			return "", conflictf("Server %s is not running", vm.Name)
		}
		up, err = s.C.ResetVM(ctx, vm.Node, vm.VMID)
	default:
		return "", fmt.Errorf("pve: unsupported power verb %q", verb)
	}
	if err != nil {
		return "", err
	}
	return up, nil
}

// FollowPowerTask waits for a power task PowerAction accepted and returns the tenant-facing fault text of a task
// Proxmox ended failed ("" when it succeeded). err reports that the outcome is not yet known (ctx ended, or a poll
// that failed for good): the caller asks again later. For an HA-managed VM the task only asks the HA stack and ends
// at once (lab: 2 s, the VM changed state up to 20 s later), so it then waits for the VM to reach the state as
// waitHAPower does (best effort: after a minute the row follows at the next sample).
func (s *Service) FollowPowerTask(ctx context.Context, projectID, externalID string, up UPID, verb string) (fault string, err error) {
	if up == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout) // the task, then the HA wait when the VM is HA-managed
	defer cancel()
	werr := s.C.WaitTask(ctx, up)
	if werr != nil {
		var tf *TaskFailedError
		if errors.As(werr, &tf) {
			vm, rerr := s.ResolveVM(ctx, projectID, externalID)
			name := externalID
			if rerr == nil && vm != nil && vm.Name != "" {
				name = vm.Name
			}
			// The provider's own words are for the log only: they can carry an internal path or a UPID, so the
			// row gets the sanitized fault below.
			slog.Warn("pve power: task failed", "project", projectID, "server", externalID, "upid", tf.UPID, "exitStatus", tf.ExitStatus)
			return powerTaskFault(name, verb, tf.ExitStatus), nil
		}
		return "", werr
	}
	if vm, rerr := s.ResolveVM(ctx, projectID, externalID); rerr == nil && vm != nil && HasTag(vm.Tags, tagProtected) {
		s.waitHAPower(ctx, vm, verb)
	}
	return "", nil
}

// powerTaskFault is the tenant-facing text of a power task Proxmox ended failed. The provider's own words go to the
// log (FollowPowerTask), not the row: they can carry an internal path or a UPID.
func powerTaskFault(name, verb, exitStatus string) string {
	switch {
	case strings.Contains(exitStatus, "can't lock file") || strings.Contains(exitStatus, "VM is locked"):
		return fmt.Sprintf("Server %s was busy with another operation. Try again in a moment", name)
	case strings.Contains(exitStatus, "got timeout"):
		// The same words the request answered 409 with before power actions stopped waiting.
		switch verb {
		case "REBOOT_SOFT", "SOFTREBOOT", "REBOOT":
			// cloud-init's first package upgrade: a guest refuses a shutdown while its package manager works.
			return fmt.Sprintf("Server %s did not respond in time. A new server installs updates in its first minutes and does not restart until they are done: try again in a few minutes", name)
		}
		return fmt.Sprintf("Server %s did not respond in time. If it is still booting, try again when it is up", name)
	}
	return fmt.Sprintf("The power action on server %s did not complete. Try again, or open its console to check it", name)
}

// ClearServerFault drops a power task's fault (data.server.fault) from a server row's data: a power action that
// Proxmox takes replaces what the last one left. The sync and the refreshes keep the fault until then (CarryServerFault).
func ClearServerFault(data map[string]any) {
	if srv, ok := data["server"].(map[string]any); ok {
		delete(srv, "fault")
	}
}

// CarryServerFault copies a server's power fault (data.server.fault) from the stored row into a fresh read of the VM.
// Only the power task runner writes it; a full sync, a sample or a refresh after an action does not know it.
func CarryServerFault(stored, fresh map[string]any) {
	old, _ := stored["server"].(map[string]any)
	cur, _ := fresh["server"].(map[string]any)
	if old == nil || cur == nil {
		return
	}
	if f, ok := old["fault"]; ok {
		if _, has := cur["fault"]; !has {
			cur["fault"] = f
		}
	}
}

// ResizeServer applies a new flavor: graceful stop when running, set cores/memory + flavor tag, grow the root disk when the
// new flavor's is larger, start again if it was running. A flavor with another GPU model or count is refused before
// anything changes: a resize moves no cards. aliasOf names a mapping's GPU model (nil: only the server's tag is known).
func (s *Service) ResizeServer(ctx context.Context, projectID, externalID string, spec ServerSpec, headroomPct float64, aliasOf GPUAliasFunc) error {
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return err
		}
		defer release()
	}
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("pve: vm %s not found", externalID)
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	// Proxmox applies pending changes at the stop below: a card taken off or added by hand would go or come with the resize.
	if HasTag(cfg.Str("tags"), mediaWindowsTag) && (spec.VCPUs < 2 || spec.RAMMb < 4096) {
		return conflictf("The Windows 11 profile requires at least two CPUs and 4096 MiB RAM")
	}
	live, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	rememberGateway(vm, cfg)
	if HasTag(vm.Tags, TagGateway) {
		if err := sameVM(ctx, vm, live); err != nil {
			return err
		}
		if err := sameVM(ctx, vm, cfg); err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(hostPCI(live), hostPCI(cfg)) {
		return conflictf("The GPUs of this server have a pending change in Proxmox, which a resize would apply. Ask the operator to apply or revert it, then resize")
	}
	gpus := GPUSpecsFromConfig(cfg, aliasOf)
	if gpus == nil {
		gpus = GPUSpecsFromTags(cfg.Str("tags"))
	}
	if model, count := cloud.GPUFromFlavor(gpus); count != spec.GPUCount || model != cloud.NormalizeGPUAlias(spec.GPUModel) {
		return conflictf("A resize cannot change the GPUs of a server. Choose a flavor with the same GPU model and count, or create a new server")
	}
	// A resize stays on this host. Count only the increase: CommittedMem already includes this VM.
	if current := configRAMMb(live); spec.RAMMb > current {
		rows, err := s.C.ClusterResources(ctx, "vm")
		if err != nil {
			return err
		}
		nodes, err := s.C.Nodes(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(r ClusterResource) bool {
			return r.Type == "qemu" && r.VMID == vm.VMID && r.Pool == vm.Pool && r.Node == vm.Node
		})
		if i < 0 {
			return conflictf("The server moved while checking its host. Try again")
		}
		rows[i].MaxMem, rows[i].Status = int64(current)<<20, vm.Status
		used := CommittedMem(nodes, rows)[vm.Node]
		if !slices.ContainsFunc(nodes, func(n Node) bool {
			return n.Node == vm.Node && n.Status == "online" && (n.MaxMem-used)>>20 >= int64(spec.RAMMb-current)
		}) {
			return conflictf("The server's host does not have enough free RAM for this size. Choose a smaller size or ask your operator")
		}
	}
	// Read policy before even the disk grow. Rebuild the tags again after shutdown
	// so an unrelated tag added in the meantime survives the config write.
	tagsForSize := func(cfg VMConfig) string {
		var tags []string
		for _, t := range strings.Split(cfg.Str("tags"), ";") {
			if t != "" && !strings.HasPrefix(t, tagFlavorPref) {
				tags = append(tags, t)
			}
		}
		return JoinTags(append(tags, FlavorTag(spec.Slug))...)
	}
	lookup, err := s.speeds(ctx)
	if err != nil {
		return err
	}
	var speed *int
	if lookup != nil {
		uuid := vmConfigUUID(live)
		previous := lookup(projectID, vm.VMID, uuid, live.Str("tags"))
		speed = lookup(projectID, vm.VMID, uuid, tagsForSize(live))
		if speed == nil && previous != nil {
			speed = new(int) // leaving a managed flavor must not leave its limit behind
		}
	}
	// Grow first: an unverified/full storage must not stop the VM or change its
	// flavor. ExtendVolume joins this holder session and preserves R1 intent and
	// effect checks; failures (including uncertain backend effects) propagate.
	if spec.DiskGb > 0 {
		target, err := volumeTargetBytes(spec.DiskGb)
		if err != nil {
			return err
		}
		cfg, err := s.volumeGrowthConfig(ctx, vm)
		if err != nil {
			return err
		}
		var root VMDisk
		for _, d := range ParseDisks(cfg) {
			if d.Boot {
				root = d
			}
		}
		if root.Slot == "" {
			return noBootDisk(vm)
		}
		current, known := diskSizeBytes(cfg.Str(root.Slot))
		if !known {
			return conflictf("The live boot disk size is unknown or invalid")
		}
		// A smaller flavor keeps the existing disk; never ask PVE to shrink.
		if target > current {
			if err := s.ExtendVolume(ctx, projectID, vm.VMID, root.VolID, spec.DiskGb, headroomPct); err != nil {
				return err
			}
		}
	}
	wasRunning := vm.Status == "running"
	if wasRunning {
		if err := s.keepStartAgain(ctx, &cloud.StartAgain{}); err != nil {
			return err
		}
	}
	if vm.PoweredOn() {
		if up, err := s.C.ShutdownVM(ctx, vm.Node, vm.VMID, 120); err == nil {
			if werr := s.C.WaitTask(ctx, up); werr != nil {
				return fmt.Errorf("pve resize: shutdown: %w", werr)
			}
			if werr := s.waitStopped(ctx, vm); werr != nil {
				return werr
			}
		} else {
			return fmt.Errorf("pve resize: shutdown: %w", err)
		}
	}
	var resizedTags string
	var cards map[string]string
	cfg, err = s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err == nil && HasTag(vm.Tags, TagGateway) {
		if err := sameVM(ctx, vm, cfg); err != nil {
			return err
		}
	}
	if err == nil && speed != nil && vmConfigUUID(cfg) != vmConfigUUID(live) {
		return ErrOtherVM
	}
	if err == nil {
		resizedTags = tagsForSize(cfg)
		params := map[string]string{
			"cores":  strconv.Itoa(spec.VCPUs),
			"memory": strconv.Itoa(spec.RAMMb),
			"tags":   resizedTags,
			"digest": cfg.Str("digest"),
		}
		if speed != nil {
			cards, err = speedParams(cfg, *speed)
			if err != nil {
				slog.Warn("pve resize: leaving network cards unchanged", "vmid", vm.VMID, "err", err)
			}
			maps.Copy(params, cards)
		}
		var up UPID
		up, err = s.C.SetVMConfig(ctx, vm.Node, vm.VMID, params)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
	}
	if err != nil {
		if wasRunning { // it goes back to how it was
			serr := s.beforeMediaStart(ctx, projectID, vm, false)
			if serr == nil {
				serr = s.startAgain(ctx, vm)
			}
			if serr != nil {
				slog.Error("pve resize: the server is still off after a refused change", "project", projectID, "vmid", vm.VMID, "err", serr)
			}
		}
		return fmt.Errorf("pve resize: configure: %w", err)
	}
	if wasRunning {
		if err := s.beforeMediaStart(ctx, projectID, vm, false); err != nil {
			return err
		}
		if answered, err := s.startAndWait(ctx, vm); !answered {
			return fmt.Errorf("pve resize: start: %w", err)
		} else if err != nil {
			// Keep the restart record until the second start is answered. Never undo a later edit.
			failed := conflictf("The host could not start this size. Check the server settings and power state before trying again")
			stopped, err := s.ResolveVM(ctx, projectID, externalID)
			if err != nil || stopped == nil || stopped.Node != vm.Node || stopped.StatusErr != nil || stopped.Status != "stopped" {
				return failed
			}
			now, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
			if err != nil || vmConfigUUID(now) != vmConfigUUID(cfg) || now.Int("cores") != spec.VCPUs || configRAMMb(now) != spec.RAMMb || !SameTags(now.Str("tags"), resizedTags) {
				return failed
			}
			old := map[string]string{"cores": live.Str("cores"), "memory": live.Str("memory"), "tags": cfg.Str("tags")}
			var unset []string
			for k, value := range old {
				if value == "" {
					unset = append(unset, k)
				}
			}
			// Undo only our rate, on the card as it is now. Never replay an old NIC string.
			for key, written := range cards {
				val := now.Str(key)
				rate, had := nicRate(val)
				sent, set := nicRate(written)
				if rate == sent && had == set && nicBridge(val) != "" && nicMAC(val) != "" {
					previous, _ := nicRate(cfg.Str(key))
					old[key] = nicWithRate(val, previous)
				}
			}
			old["digest"] = now.Str("digest")
			up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, old, unset...)
			if err != nil || s.C.WaitTask(ctx, up) != nil {
				return failed
			}
			if err := s.beforeMediaStart(ctx, projectID, vm, false); err != nil {
				return err
			}
			if err := s.startAgain(ctx, vm); err != nil || !s.waitUnderHA(ctx, vm, "START") {
				return failed
			}
			return conflictf("The host could not start this size. The server restarted with its previous CPUs and RAM. Any disk growth remains")
		}
		s.dropStartAgain(ctx)
		if !s.waitUnderHA(ctx, vm, "START") {
			return conflictf("Server %s was resized but has not come back yet. Start it if it stays off", vm.Name)
		}
	}
	return nil
}

// RenameServer sets the VM name (display-only; vmid is the identity).
func (s *Service) RenameServer(ctx context.Context, projectID, externalID, name string) error {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("pve: vm %s not found", externalID)
	}
	up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, map[string]string{"name": name})
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, up)
}

// Console mints a one-shot VNC (or serial when serial=true) websocket target.
// The returned URL is the PVE backend socket; the platform console proxy dials it
// with the API-token header. password is the VNC ticket — noVNC must present it
// as the RFB credential. A serial session (termproxy) opens by sending "<user>:<ticket>\n".
func (s *Service) Console(ctx context.Context, projectID, externalID string, serial bool) (backendURL, user, password string, err error) {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return "", "", "", err
	}
	if vm == nil {
		return "", "", "", fmt.Errorf("pve: vm %s not found", externalID)
	}
	var t *VNCProxyTicket
	if serial {
		t, err = s.C.TermProxy(ctx, vm.Node, vm.VMID)
	} else {
		t, err = s.C.VNCProxy(ctx, vm.Node, vm.VMID)
	}
	if err != nil {
		return "", "", "", err
	}
	q := url.Values{}
	q.Set("port", t.PortString())
	q.Set("vncticket", t.Ticket)
	u := s.C.BaseURL() + qemuPath(vm.Node, vm.VMID) + "/vncwebsocket?" + q.Encode()
	return u, t.User, t.Ticket, nil
}

// imageBuildPrefix names a clone that is not a server: one CreateImage has not converted yet, or the
// disk donor of a rebuild (rebuildJobDonor). No sync takes it for a server.
const imageBuildPrefix = "pc-img-build-"

// SetPassword changes a user's password in a running guest through its agent. The guest's own
// users are the guest's business: an unknown user comes back as the agent's error.
func (s *Service) SetPassword(ctx context.Context, projectID, externalID, username, password string) error {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("pve: vm %s not found", externalID)
	}
	if vm.Status != "running" {
		return conflictf("Start server %s to set a password: the guest agent does it", vm.Name)
	}
	if MediaServerID(vm.Tags) != "" && !HasTag(vm.Tags, mediaAgentTag) {
		return conflictf("Install and enable the guest agent or use the console")
	}
	err = s.C.AgentSetUserPassword(ctx, vm.Node, vm.VMID, username, password)
	if IsForbidden(err) {
		return conflictf("The provider's API token cannot set guest passwords (it needs VM.GuestAgent.Unrestricted)")
	}
	var ae *APIError
	if errors.As(err, &ae) && ae.Status >= 500 {
		// A 500 is the agent answering (or not): no agent yet, or no such user.
		return conflictf("The guest agent could not set the password for user %q: %s", username, ae.Message)
	}
	return err
}

// DefaultUserOf is the login user of a server's image: cloud images name it after the distro.
func DefaultUserOf(imageSlug string) string {
	first, _, _ := strings.Cut(imageSlug, "-")
	switch first {
	case "debian", "ubuntu", "fedora", "centos", "rocky", "almalinux", "alpine", "arch", "cachyos", "omarchy":
		return first
	case "rhel":
		return "cloud-user"
	}
	return "root"
}

// RebuildReq drives PlanRebuild and ResumeRebuild, which replace a server's boot disk with a fresh copy of an image. Its
// identity (vmid, NICs, addresses, firewall, data disks) stays. PVE moves a disk between VMs only on one node, so the
// copy lands on the storage the old disk is on; a boot disk with snapshots cannot be moved away from: 409.
type RebuildReq struct {
	ProjectID, ServerID string
	TemplateVMID        int
	TemplateNode        string
	ImageSlug           string
	SourceOK            func(ctx context.Context) error // as CreateServerReq's
	// CardsOK says whether the image goes with the cards in the server's config cfg (nil = not asked). It is asked before the
	// clone, and again on each later look before the old disk goes: its cards can change meanwhile.
	CardsOK func(ctx context.Context, node string, cfg VMConfig) error
	// Reseed runs once the new disk is in, before the first boot (nil = PVE's own drive), and with restore once the old
	// one is back. It can run again after a run that was cut.
	Reseed func(ctx context.Context, node string, vmid int, restore bool) error
	// CanStart rechecks project admission just before the worker powers on a VM.
	CanStart func(context.Context) (bool, error)
}

// noBootDisk refuses what needs the boot disk of a VM without one (bootSlot). The portal's own servers have one.
func noBootDisk(vm *ClusterResource) error {
	return conflictf("Server %s has no boot disk: its boot order in Proxmox names none of its disks. Ask your operator to add the system disk to it", vm.Name)
}

func nodeIfOther(node, templateNode string) string {
	if node == templateNode {
		return ""
	}
	return node
}

const (
	vmidLockLease = 15 * time.Second
	vmidLockWait  = time.Minute
	vmidSeenWait  = 10 * time.Second // how long the task of an accepted create may take to write the VM's config
)

// takeVMID runs start with the next free VM id, one create of the provider at a time: NextID reserves nothing, and the
// id is free until the task start began has written the VM's config. Two creates in the same second got one id, and the task of the second
// ended with "can't lock file '/var/lock/qemu-server/lock-<id>.conf'" and its server in ERROR (#1135).
//
// ponytail: only the portal's creates wait for each other. Cluster API's provider and a person in Proxmox can still take
// the id in between. The lock is an optimisation: PVE rejects collisions and takeVMIDRetry and cloneRetry
// retry confirmed refusals with another ID. An uncertain outcome never authorizes an overwrite.
func (s *Service) takeVMID(ctx context.Context, start func(ctx context.Context, id int) (UPID, error)) (int, UPID, error) {
	return s.takeVMIDSkipping(ctx, nil, start)
}

func (s *Service) takeVMIDSkipping(ctx context.Context, lost map[int]bool, start func(ctx context.Context, id int) (UPID, error)) (int, UPID, error) {
	if s.FirewallLock != nil { // any name: it is the provider's lock across API replicas
		work, release, acquired, err := s.FirewallLock(ctx, "pve-vmid-"+s.ServiceID, vmidLockLease, vmidLockWait)
		if err != nil || !acquired {
			slog.Warn("pve: a create asks for a VM id without the lock", "serviceId", s.ServiceID, "err", err)
		} else {
			defer release()
			ctx = work
		}
	}
	id, err := s.C.nextID(ctx, lost)
	if err != nil {
		return 0, "", err
	}
	up, err := start(ctx, id)
	if err != nil || up == "" || s.FirewallLock == nil {
		return id, up, err
	}
	for end := time.Now().Add(vmidSeenWait); time.Now().Before(end); {
		if free, err := s.C.VMIDFree(ctx, id); err == nil && !free {
			break
		}
		if st, err := s.C.TaskStatus(ctx, up); err == nil && st.Status == "stopped" {
			break // the caller reads how it ended
		}
		if !sleepCtx(ctx, 200*time.Millisecond) {
			break
		}
	}
	return id, up, nil
}

// takeVMIDRetry repeats only a rejected create. A wait with no terminal answer
// does not authorize a retry or cleanup. A start that already waited (holderTask) returns no UPID.
// Keep lost IDs through a broader left-volume retry if the caller supplies the map.
func (s *Service) takeVMIDRetry(ctx context.Context, o CloneOpts, lost map[int]bool, start func(context.Context, int) (UPID, error)) (int, UPID, error) {
	if lost == nil {
		lost = make(map[int]bool)
	}
	for attempt := 0; ; attempt++ {
		id, up, err := s.takeVMIDSkipping(ctx, lost, start)
		refused := up == "" && vmidCreateRefused(err, id)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if !refused && !vmidTaken(err, id) && !(up != "" && s.gaveWay(ctx, id, o, err)) {
			return id, up, err
		}
		lost[id] = true
		slog.Warn("pve: VM ID taken or storage busy; retrying", "vmid", id, "name", o.Name, "pool", o.Pool, "attempt", attempt+1, "reason", busyReason(err))
		if !sleepCtx(ctx, cloneBackoff(attempt)) {
			return id, up, err
		}
	}
}

// cloneRetry clones under a fresh vmid and waits for the clone. takeVMID keeps only the portal's creates apart, so it
// asks for another vmid when the clone is refused for a taken one or a lock (cloneRefused), and when its task finds the
// vmid taken (vmidTaken), the source locked (vmLocked), the storage busy (gaveWay) or a volume under its name (PassOver,
// MaxLeftVolumes times). sourceOK (nil = not asked) says right
// before each clone whether vmid is still what is to be cloned: the lock and the retries can take minutes. accepted (nil =
// none) hears each vmid PVE accepted a clone under, before the wait. An error with a task is the caller's to clean up
// after (undoClone): that task's clone may be there, under the vmid answered. An error without one left nothing.
func (s *Service) cloneRetry(ctx context.Context, node string, vmid int, o CloneOpts, sourceOK func(context.Context) error, accepted func(vmid int, up UPID) error) (int, UPID, error) {
	left := 0
	var away nodeGone
	for attempt := 0; ; attempt++ {
		var gone error
		id, up, err := s.takeVMID(ctx, func(ctx context.Context, id int) (UPID, error) {
			if sourceOK != nil {
				if gone = sourceOK(ctx); gone != nil {
					return "", gone
				}
			}
			if o.beforeClone != nil {
				if gone = o.beforeClone(ctx, id); gone != nil {
					return "", gone
				}
			}
			o.NewID = id
			return s.C.CloneVM(ctx, node, vmid, o)
		})
		tooLong := away.tooLong(notSent(err))
		if err != nil {
			if gone == nil && (cloneRefused(err) || notSent(err)) {
				if !tooLong && cloneAgain(ctx, attempt, o, err) {
					continue
				}
				err = stayedBusy(err)
			}
			return 0, "", err
		}
		if accepted != nil {
			if err := accepted(id, up); err != nil {
				return id, up, fmt.Errorf("record its vmid: %w", err)
			}
		}
		if err = s.C.WaitTask(ctx, up); vmidTaken(err, id) || vmLocked(err) || s.gaveWay(ctx, id, o, err) {
			if cloneAgain(ctx, attempt, o, err) {
				continue
			}
			return 0, "", stayedBusy(err) // no VM of its own under id: nothing to clean up
		}
		if err == nil {
			return id, up, nil
		}
		// Any other end of the task, or one whose clone is not proven gone.
		if perr := s.C.PassOver(ctx, node, vmid, o, err); perr != nil {
			return id, up, perr
		}
		if left == MaxLeftVolumes {
			return 0, "", err
		}
		left++
	}
}

// Clone retries wait cloneBackoffBase doubled per attempt, up to cloneBackoffMax (variables so tests can shrink them).
var cloneBackoffBase, cloneBackoffMax = 500 * time.Millisecond, 15 * time.Second

// cloneRefused reports a refusal the next clone attempt can get past: a vmid another create took meanwhile, or the
// template's clone lock. A burst of clones can hit this lock until earlier work finishes.
func cloneRefused(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exist") || strings.Contains(msg, "can't lock") || vmLocked(err)
}

// notSent: the API node got no connection to the node that was to do the work (HTTP 595), so that one never heard of it.
func notSent(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == 595
}

// cloneAgain waits before the next clone attempt, and says why it is made: the server stays in BUILD meanwhile. The wait
// doubles per attempt up to cloneBackoffMax and is drawn between half and all of it, so a burst does not retry in step.
// Only ctx ends the retries (false then), and a node that stays out of reach (nodeGoneFor).
func cloneAgain(ctx context.Context, attempt int, o CloneOpts, cause error) bool {
	slog.Warn("pve: a clone did not get its vmid or its template; it is made again under the next free vmid",
		"vmid", o.NewID, "name", o.Name, "pool", o.Pool, "attempt", attempt+1, "reason", busyReason(cause))
	return sleepCtx(ctx, cloneBackoff(attempt))
}

// vmidTaken reports that a clone's task ended because another VM or container has vmid. PVE finds that out before it
// writes anything, so such a task made nothing. Its texts, each whole and for this very number:
//   - the lock of the number, which a clone, a create or a restore on the same node holds while it runs;
//   - the config file of the number, on the same node ("unable to create VM");
//   - the number in the cluster's guest list (qemu-server 9.2.16 and later);
//   - the cluster file system refusing a second config of the number, the other one being on another node: how
//     qemu-server before 9.2.16 finds out, and later ones when their guest list is behind.
//
// What fails once the VM is this clone's reads "clone failed: ..." and is not this.
func vmidTaken(err error, vmid int) bool {
	var failed *TaskFailedError
	if !errors.As(err, &failed) { // a wait that failed says nothing: that task may still run
		return false
	}
	return vmidCollisionText(failed.ExitStatus, vmid)
}

// A PVE refusal is conclusive only when it names this exact destination ID.
func vmidCreateRefused(err error, vmid int) bool {
	var ae *APIError
	if vmid <= 0 || !errors.As(err, &ae) || ae.Status != 400 && ae.Status != 500 {
		return false
	}
	// The create handler wraps a collision from inside the destination lock.
	msg := strings.TrimPrefix(ae.Message, fmt.Sprintf("unable to create VM %d - ", vmid))
	return vmidCollisionText(msg, vmid) || vmidCollisionText(ae.Errors["vmid"], vmid) || vmidCollisionText(ae.Errors["newid"], vmid)
}

// CloneMadeNothing reports that Proxmox refused a clone to vmid before it made anything: in its answer, or in a task that
// found the number taken.
func CloneMadeNothing(err error, vmid int) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return vmidTaken(err, vmid)
	}
	return cloneRefused(ae) || vmidCreateRefused(ae, vmid) || taskRefused(ae) && ae.Status != 408 && ae.Status != 499
}

// CloneRunner sends the linked clone of a runner VM under the next free number, one create of the provider at a time
// (takeVMID). fence hears the number right before the request.
func (s *Service) CloneRunner(ctx context.Context, node string, template int, o CloneOpts, fence func(context.Context, int) error) (UPID, error) {
	_, up, err := s.takeVMID(ctx, func(ctx context.Context, id int) (UPID, error) {
		if err := fence(ctx, id); err != nil {
			return "", err
		}
		o.NewID = id
		return s.C.CloneVM(ctx, node, template, o)
	})
	return up, err
}

func vmidCollisionText(text string, vmid int) bool {
	return regexp.MustCompile(fmt.Sprintf(`^(can't lock file '/var/lock/qemu-server/lock-%[1]d\.conf' - got timeout`+
		`|unable to create VM %[1]d: config file already exists`+
		`|(VM|CT) %[1]d already exists( on node '[^']+'| on node [^ ']+)?`+
		`|guest ID %[1]d is already in use`+
		`|close \(rename\) atomic file '/etc/pve/nodes/[^/']+/qemu-server/%[1]d\.conf' failed: File exists)$`, vmid)).MatchString(strings.TrimSpace(text))
}

func cloneBackoff(attempt int) time.Duration {
	d := cloneBackoffMax
	if attempt < 20 {
		d = min(cloneBackoffBase<<attempt, cloneBackoffMax)
	}
	return d/2 + rand.N(d/2+1)
}

// BootDiskGiB is the size of the boot disk in a VM or template config, rounded up; 0 when the config names none.
func BootDiskGiB(cfg VMConfig) int {
	for _, d := range ParseDisks(cfg) {
		if d.Boot {
			return d.SizeGiB
		}
	}
	return 0
}
