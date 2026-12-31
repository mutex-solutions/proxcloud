package pve

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Checks that several steps share.
const (
	checkClosed  = "the live and pending configuration must agree, with both links down"
	checkGroup   = "the project's default security group must be the only firewall rule"
	checkPending = "a configuration change is pending. Revert it in Proxmox"
	checkRunning = "the port VM is not running"
)

const (
	MetalPortPool = "proxcloud-metal"
	metalTag      = "pc-metal-"
	PortClosed    = "closed"
	PortCustomer  = "customer"
	PortService   = "service"
)

// A pool or tag is enough to refuse a generic write, never to grant ownership
// or to take a tenant VM out of inventory, quota or billing.
func refuseMetalPort(pool, tags string) error {
	if pool == MetalPortPool || strings.Contains(";"+tags, ";"+metalTag) {
		return conflictf("Only the Metal lease controller can change a port VM")
	}
	return nil
}

// MetalPortSpec comes from the qualified site, enrolled machine and held address,
// not a VM request. Stage A has no install network: net0 starts down on the VNet.
// A maintenance port has no project. Its LeaseID is the machine, its VNet the bridge of the service network.
type MetalPortSpec struct {
	LeaseID, ProjectID, ServiceID, ClusterCA, Node string
	Generation                                     int64
	Template, Storage, WireBridge, MAC             string
	WireVLAN, MTU                                  int
	VNet, CIDR, IP, Gateway                        string
}

type MetalPortIdentity struct {
	MetalPortSpec
	Pool, UUID, Stamp string
	VMID              int
	Disks             map[string]string // slot to exact volume, including the cloud-init drive
}

// The journal commits before the first start. A missing record is never
// reconstructed from a name, tag or a VMID after an interrupted clone.
type MetalPortJournal interface {
	PortIdentity(context.Context, string) (*MetalPortIdentity, error)
	SavePortIdentity(context.Context, MetalPortIdentity) error
	ForgetPortIdentity(context.Context, MetalPortIdentity) error
}

// The lease controller serializes operations with return and retirement.
// Admit must recheck the live assignment, qualification, node wire guard and
// provider isolation before a start or open. It is never needed to isolate.
type MetalPort struct {
	*Service
	MetalPortSpec
	CIDRPool string // provider pool for the default group, as on a server create
	Journal  MetalPortJournal
	// Maintenance makes this the port of a machine in the operator's hands. It opens to the service network only,
	// never to a project.
	Maintenance *MetalMaintenance
	// WorkerRules is read only when verifying or opening, never when isolating.
	WorkerRules func(context.Context) (policy *MetalWorkerPortPolicy, partial bool, err error)
	// Blocked are the addresses of cluster APIs that the machine may no longer reach (FenceWorker).
	Blocked func(context.Context) ([]string, error)
	Admit   func(context.Context) error
	Task    func(UPID) // optional: hears of every task that changes the port VM
}

// MetalMaintenance is all that a machine reaches, and is reached by, while it is inspected or erased.
type MetalMaintenance struct {
	Allow     []netip.AddrPort // agent API and install media
	Conductor netip.Prefix     // from where the engine calls the agent
}

const metalAgentPort = "9999"

func (m *MetalMaintenance) rules() []FirewallRule {
	out := []FirewallRule{{Type: "in", Action: "ACCEPT", Proto: "tcp", Source: m.Conductor.String(), DPort: metalAgentPort, Enable: 1}}
	for _, a := range m.Allow {
		out = append(out, FirewallRule{Type: "out", Action: "ACCEPT", Proto: "tcp", Dest: a.Addr().String(), DPort: strconv.Itoa(int(a.Port())), Enable: 1})
	}
	return out
}

func (p MetalPort) openStage() string {
	if p.Maintenance != nil {
		return PortService
	}
	return PortCustomer
}

type MetalPortObservation struct {
	Node, UUID, Tags, Stage string
	Live, Pending           [2]string
	Firewall                map[string]string
	Running, Forwarding     bool
}

var (
	metalLease      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	metalWire       = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{1,14}$`)
	errPortIdentity = conflictf("Metal port VM ownership could not be verified")
	errPortBlocks   = conflictf("The port VM does not block the cluster APIs of former bindings as recorded")

	// ErrPortRestarted comes with a refusal when nothing but a stop or a new start of the port VM stands against an open
	// port: all that was recorded and set is as it was.
	ErrPortRestarted = errors.New("the port VM was stopped or started again")
)

// portDrift names the failed check: a refusal must tell the operator what to repair.
func portDrift(check string) error {
	return conflictf("Metal port does not match the assignment: %s", check)
}

// Validate checks the assignment itself and that the node answers as part of its cluster.
func (p MetalPort) Validate(ctx context.Context) error {
	mac, err := net.ParseMAC(p.MAC)
	ip, _ := netip.ParseAddr(p.IP)
	gw, _ := netip.ParseAddr(p.Gateway)
	network, nerr := netip.ParsePrefix(p.CIDR)
	project, bridge := p.ProjectID != "" && ip.IsPrivate(), legBridge
	if m := p.Maintenance; m != nil {
		project, bridge = p.ProjectID == "" && len(m.Allow) > 0 && m.Conductor.IsValid() && m.Conductor.Bits() > 0, metalWire
	}
	if p.Service == nil || p.Journal == nil {
		return errPortIdentity
	}
	// No answer is not another cluster: only the second may be taken for drift.
	ca := p.C.ClusterCAFingerprint(ctx, p.Node)
	if ca == "" {
		return fmt.Errorf("pve: node %s did not report the certificate of its cluster", p.Node)
	}
	if p.MetalPortSpec.ServiceID == "" || p.MetalPortSpec.ServiceID != p.Service.ServiceID ||
		strings.HasPrefix(MetalPortPool, p.PoolPrefix) || !metalLease.MatchString(p.LeaseID) || p.Generation <= 0 || !project ||
		p.Node == "" || p.Template == "" || p.Storage == "" || p.ClusterCA == "" || !metalWire.MatchString(p.WireBridge) ||
		!bridge.MatchString(p.VNet) || p.WireBridge == p.VNet || p.WireVLAN < 1 || p.WireVLAN > 4094 || p.MTU < 1280 || p.MTU > 9216 ||
		err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() != p.MAC || p.MAC == "00:00:00:00:00:00" ||
		nerr != nil || !network.Addr().Is4() || network.Masked() != network || ip == gw || !network.Contains(ip) || !network.Contains(gw) ||
		ca != p.ClusterCA {
		return errPortIdentity
	}
	return nil
}

func (id MetalPortIdentity) name() string {
	return fmt.Sprintf("%s%s-%d-%s", metalTag, id.LeaseID, id.Generation, id.Stamp)
}

func (id MetalPortIdentity) tags() string {
	return JoinTags(metalTag+id.LeaseID, tagCreatedPref+id.Stamp)
}

func (id MetalPortIdentity) nics(down bool) [2]string {
	// Keep net1 stable across link changes. Only net0 uses the machine's MAC.
	u := uuid.MustParse(id.UUID)
	wire := net.HardwareAddr{2, u[1], u[2], u[3], u[4], u[5]}
	if wire.String() == id.MAC {
		wire[5] ^= 1
	}
	end := ",mtu=" + strconv.Itoa(id.MTU)
	if down {
		end += ",link_down=1"
	}
	return [2]string{
		"virtio=" + strings.ToUpper(id.MAC) + ",bridge=" + id.VNet + ",firewall=1" + end,
		fmt.Sprintf("virtio=%s,bridge=%s,tag=%d,firewall=0%s", strings.ToUpper(wire.String()), id.WireBridge, id.WireVLAN, end),
	}
}

func (id MetalPortIdentity) links(cfg VMConfig, down bool) bool {
	if len(nicKeys(cfg)) != 2 || cfg.Int("cores") != 1 || cfg.Int("sockets") != 1 || cfg.Int("memory") != 512 || cfg.Str("onboot") != "0" {
		return false
	}
	for i, want := range id.nics(down) {
		got := cfg.Str("net" + strconv.Itoa(i))
		// PVE may omit a default-off flag or spell it out.
		if !down {
			got = strings.ReplaceAll(got, ",link_down=0", "")
		}
		if i == 1 && !strings.Contains(got, ",firewall=") {
			got += ",firewall=0"
		}
		if !sameComponents(got, want) {
			return false
		}
	}
	return true
}

func (id MetalPortIdentity) disks(cfg VMConfig) (map[string]string, error) {
	bare := maps.Clone(cfg)
	for _, nic := range nicKeys(bare) {
		delete(bare, nic)
	}
	_, ok := runnerRoot(bare, id.Storage, id.VMID, 0, false) // always a full clone
	if !ok || !runnerIsolatedConfig(bare) || cfg.Str("name") != id.name() || cfg.Str("digest") == "" || cfg.Str("lock") != "" || cfg.Int("template") != 0 {
		return nil, errPortIdentity
	}
	disks := map[string]string{"scsi0": diskVol(cfg.Str("scsi0"))}
	if v := diskVol(cfg.Str("ide2")); v != "" {
		if v != fmt.Sprintf("%s:vm-%d-cloudinit", id.Storage, id.VMID) {
			return nil, errPortIdentity
		}
		disks["ide2"] = v
	}
	return disks, nil
}

// read checks identity in BOTH views. Never expose the full config (cloud-init
// secrets) or let a pending disk, tag or UUID authorize even a stop.
type portVM struct {
	MetalPortIdentity
	live, pending VMConfig
	running       bool
}

func (v portVM) settled() bool { return reflect.DeepEqual(v.live, v.pending) }

func (p MetalPort) read(ctx context.Context, id MetalPortIdentity, fresh bool) (portVM, error) {
	v := portVM{MetalPortIdentity: id}
	if id.MetalPortSpec != p.MetalPortSpec || id.Pool != MetalPortPool || id.VMID < 100 || id.VMID == CSIControllerVMID || id.Stamp == "" {
		return v, errPortIdentity
	}
	pool, err := p.C.GetPool(ctx, id.Pool)
	if err != nil {
		return v, err
	}
	if pool == nil || pool.PoolID != id.Pool || !slices.ContainsFunc(pool.Members, func(m PoolMember) bool {
		return m.VMID == id.VMID && m.Type == "qemu" && m.Node == id.Node && m.Template == 0
	}) {
		return v, errPortIdentity
	}
	st, err := p.C.GetVMStatus(ctx, id.Node, id.VMID)
	if err != nil {
		return v, err
	}
	if st.Lock != "" || st.Template != 0 || st.Status != "running" && st.Status != "stopped" {
		return v, errPortIdentity
	}
	v.running = st.Status == "running"
	v.live, err = p.C.GetVMConfigCurrent(ctx, id.Node, id.VMID)
	if err != nil {
		return v, err
	}
	v.pending, err = p.C.GetVMConfig(ctx, id.Node, id.VMID)
	if err != nil {
		return v, err
	}
	if fresh {
		if v.running || !v.settled() || !runnerIsolatedConfig(v.live) {
			return v, errPortIdentity
		}
		v.UUID = vmConfigUUID(v.live)
		v.Disks, err = id.disks(v.live)
		if err != nil {
			return v, err
		}
	}
	if u, err := uuid.Parse(v.UUID); err != nil || u == uuid.Nil {
		return v, errPortIdentity
	}
	for _, cfg := range []VMConfig{v.live, v.pending} {
		d, err := id.disks(cfg)
		if err != nil || !maps.Equal(d, v.Disks) || vmConfigUUID(cfg) != v.UUID {
			return v, errPortIdentity
		}
		tags := cfg.Str("tags")
		if !fresh && (len(strings.Split(tags, ";")) != 2 || !HasTag(tags, metalTag+id.LeaseID) || CreatedStamp(tags) != id.Stamp) {
			return v, errPortIdentity
		}
	}
	return v, nil
}

func (p MetalPort) owned(ctx context.Context) (portVM, error) {
	if err := p.Validate(ctx); err != nil {
		return portVM{}, err
	}
	id, err := p.Journal.PortIdentity(ctx, p.LeaseID)
	if err != nil {
		return portVM{}, err
	}
	if id == nil {
		return portVM{}, errPortIdentity
	}
	return p.read(ctx, *id, false)
}

func (p MetalPort) admit(ctx context.Context, v portVM) error {
	if p.Admit == nil {
		return portDrift("no assignment check is configured")
	}
	if !v.settled() || !v.links(v.live, true) {
		return portDrift(checkClosed)
	}
	if err := p.noHA(ctx, v); err != nil {
		return err
	}
	return p.Admit(ctx)
}

func (p MetalPort) noHA(ctx context.Context, v portVM) error {
	ha, err := p.C.ListHAResources(ctx)
	if err != nil {
		return err
	}
	if ha == nil || slices.ContainsFunc(ha, func(h HAResource) bool { return h.SID == "vm:"+strconv.Itoa(v.VMID) }) {
		return portDrift("the port VM is an HA resource, or the HA resources cannot be listed")
	}
	return nil
}

func (p MetalPort) wait(ctx context.Context, up UPID, err error) error {
	if err != nil {
		return err
	}
	if up == "" {
		return portDrift("Proxmox accepted a change without a task")
	}
	if p.Task != nil {
		p.Task(up)
	}
	return p.C.WaitTask(ctx, up)
}

func (p MetalPort) configure(ctx context.Context, v portVM, params map[string]string) error {
	params["digest"] = v.live.Str("digest")
	up, err := p.C.SetVMConfig(ctx, p.Node, v.VMID, params)
	return p.wait(ctx, up, err)
}

// leftClone refuses while the lease, which has no recorded port, still has a VM: the clone of an attach that stopped
// before it could record or remove it. Only an operator can tell that nothing uses it.
func (p MetalPort) leftClone(rows []ClusterResource) error {
	for _, r := range rows {
		if r.Pool == MetalPortPool && (HasTag(r.Tags, metalTag+p.LeaseID) || strings.HasPrefix(r.Name, metalTag+p.LeaseID+"-")) {
			return conflictf("VM %d (%s) is an unrecorded clone of an interrupted Metal attach. Check and remove it as the Metal guide describes, then try again", r.VMID, r.Name)
		}
	}
	return nil
}

func (p MetalPort) clone(ctx context.Context) error {
	if p.Admit == nil {
		return errPortIdentity
	}
	if err := p.Admit(ctx); err != nil {
		return err
	}
	if err := p.C.CreatePool(ctx, MetalPortPool, "ProxCloud Metal ports"); err != nil {
		return err
	}
	rows, err := p.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	if err := p.leftClone(rows); err != nil {
		return err
	}
	var source int
	for _, t := range DiscoverTemplates(rows) {
		if t.Slug == p.Template {
			source = t.Copies[p.Node].VMID
		}
	}
	if source < 100 {
		return conflictf("The Metal port template is not available on its pinned node")
	}
	id := MetalPortIdentity{MetalPortSpec: p.MetalPortSpec, Pool: MetalPortPool, Stamp: strconv.FormatInt(time.Now().UnixNano(), 10)}
	// Never inherit an active NIC, an external device, or a foreign disk.
	check := func(ctx context.Context) error {
		cfg, err := p.C.GetVMConfig(ctx, p.Node, source)
		if err != nil {
			return err
		}
		tags := cfg.Str("tags")
		if !HasTag(tags, TagTemplatePub) || HasTag(tags, TagTemplateWithdrawn) || TagValue(tags, TagTemplateImage) != p.Template || refuseMetalPort("", tags) != nil {
			return conflictf("The Metal port template is no longer published")
		}
		if _, ok := RunnerTemplateRoot(cfg, slotStorage(cfg.Str("scsi0")), source); !ok {
			return conflictf("The Metal port template must have no NIC and a single scsi0 disk")
		}
		return nil
	}
	opts := CloneOpts{Name: id.name(), Pool: id.Pool, Full: true, Storage: p.Storage}
	vmid, up, err := p.cloneRetry(ctx, p.Node, source, opts, check, nil)
	if err != nil {
		if up != "" {
			return p.undoClone(ctx, vmid, up, id.name(), err)
		}
		return err
	}
	id.VMID = vmid
	// Until the identity is saved, only the name with this call's stamp proves that the VM is ours to destroy.
	v, err := p.prepare(ctx, id)
	if err != nil {
		return p.undoBuild(ctx, p.Node, vmid, id.name(), "", err)
	}
	if err := p.Journal.SavePortIdentity(ctx, v.MetalPortIdentity); err != nil {
		// The commit may have landed. Keep the VM unless the journal clearly has no port.
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		saved, readErr := p.Journal.PortIdentity(read, p.LeaseID)
		if readErr != nil || saved != nil {
			return errors.Join(err, readErr)
		}
		return p.undoBuild(ctx, p.Node, vmid, id.name(), "", err)
	}
	return nil
}

// prepare gives a fresh clone its tags and both NICs, with their links down.
func (p MetalPort) prepare(ctx context.Context, id MetalPortIdentity) (portVM, error) {
	v, err := p.read(ctx, id, true)
	if err != nil {
		return v, err
	}
	nics := v.nics(true)
	if err := p.configure(ctx, v, map[string]string{"tags": id.tags(), "net0": nics[0], "net1": nics[1], "agent": "1", "cores": "1", "sockets": "1", "memory": "512", "onboot": "0", "ciupgrade": "0"}); err != nil {
		return v, err
	}
	v, err = p.read(ctx, v.MetalPortIdentity, false)
	if err != nil {
		return v, err
	}
	if v.running || !v.settled() || !v.links(v.live, true) {
		return v, portDrift(checkClosed)
	}
	return v, nil
}

// EnsurePort never starts an unrecorded clone or restarts with a link up.
func (p MetalPort) EnsurePort(ctx context.Context) error {
	if err := p.Validate(ctx); err != nil {
		return err
	}
	id, err := p.Journal.PortIdentity(ctx, p.LeaseID)
	if err != nil {
		return err
	}
	if id == nil {
		if err := p.clone(ctx); err != nil {
			return err
		}
	}
	v, err := p.owned(ctx)
	if err != nil {
		return err
	}
	if err := p.admit(ctx, v); err != nil {
		return err
	}
	if !v.running {
		up, err := p.C.StartVM(ctx, p.Node, v.VMID)
		if err := p.wait(ctx, up, err); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for p.C.AgentPing(ctx, p.Node, v.VMID) != nil {
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
	v, err = p.owned(ctx)
	if err != nil {
		return err
	}
	if !v.running {
		return portDrift(checkRunning)
	}
	if !v.settled() || !v.links(v.live, true) {
		return portDrift(checkClosed)
	}
	return p.install(ctx, v)
}

//go:embed metal_port.py
var metalGuest string

// Exit codes of metalGuest: only the blocks of former cluster APIs differ, and the system has not had its rules since it
// started.
const (
	guestBlocks    = 3
	guestRestarted = 4
)

func (v portVM) guestArgs() []string {
	return []string{v.MAC, strings.ToLower(nicMAC(v.nics(true)[1])), v.IP, v.Gateway, strconv.Itoa(v.MTU)}
}

func (p MetalPort) guestArgs(ctx context.Context, v portVM) ([]string, error) {
	if p.Blocked == nil {
		return v.guestArgs(), nil
	}
	blocked, err := p.Blocked(ctx)
	return append(v.guestArgs(), blocked...), err
}

func (p MetalPort) install(ctx context.Context, v portVM) error {
	args, err := p.guestArgs(ctx, v)
	if err != nil {
		return err
	}
	// Deliberately transient and not enabled: no forwarding after a guest
	// reboot until the controller has closed and qualified both links again.
	unit := `[Unit]
Description=ProxCloud Metal port
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/python3 -I /run/proxcloud-port.py install ` + strings.Join(args, " ") + "\n"
	if err := p.C.GuestWriteFile(ctx, p.Node, v.VMID, "/run/proxcloud-port.py", metalGuest); err != nil {
		return err
	}
	if err := p.C.GuestWriteFile(ctx, p.Node, v.VMID, "/run/systemd/system/proxcloud-port.service", unit); err != nil {
		return err
	}
	exit, _, _, err := p.C.GuestRun(ctx, p.Node, v.VMID, 45*time.Second, "/bin/sh", "-ec", "systemctl daemon-reload && systemctl restart proxcloud-port.service")
	if err != nil {
		return err
	}
	if exit != 0 {
		return portDrift("the forwarding rules could not be installed in the guest")
	}
	_, err = p.guest(ctx, v, "check")
	return err
}

func (p MetalPort) guest(ctx context.Context, v portVM, mode string) (string, error) {
	args, err := p.guestArgs(ctx, v)
	if err != nil {
		return "", err
	}
	exit, out, _, err := p.C.GuestRun(ctx, p.Node, v.VMID, 15*time.Second, append([]string{"/usr/bin/python3", "-I", "-c", metalGuest, mode}, args...)...)
	if err != nil {
		return "", err
	}
	if exit == guestBlocks {
		return "", errPortBlocks
	}
	if exit == guestRestarted {
		return "", fmt.Errorf("%w: %w", portDrift("the system of the port VM was started again"), ErrPortRestarted)
	}
	if exit != 0 {
		return "", portDrift("the forwarding rules in the guest failed the " + mode + " step")
	}
	return strings.TrimSpace(out), nil
}

var metalOptions = map[string]string{"enable": "1", "ipfilter": "1", "macfilter": "1", "policy_in": "DROP", "policy_out": "ACCEPT", "dhcp": "0", "ndp": "0", "radv": "0"}

// firewall is metalOptions, and for a maintenance port also closed towards the network.
func (p MetalPort) firewall() map[string]string {
	if p.Maintenance == nil {
		return metalOptions
	}
	out := maps.Clone(metalOptions)
	out["policy_out"] = "DROP"
	return out
}

func (p MetalPort) policy(ctx context.Context, v portVM) error {
	return p.fwLocked(ctx, func(ctx context.Context) error {
		var group string
		if p.Maintenance == nil {
			var err error
			if group, err = p.EnsureDefaultSecurityGroup(ctx, p.ProjectID, p.CIDRPool); err != nil {
				return err
			}
		}
		if err := p.C.SetVMFirewallOptions(ctx, p.Node, v.VMID, p.firewall()); err != nil {
			return err
		}
		if err := p.setIPFilter(ctx, p.Node, v.VMID, "net0", []string{p.IP + "/32"}); err != nil {
			return err
		}
		if err := p.clearVMRules(ctx, p.Node, v.VMID); err != nil {
			return err
		}
		if p.Maintenance != nil {
			for _, r := range p.Maintenance.rules() {
				if err := p.C.AddVMFirewallRule(ctx, p.Node, v.VMID, r); err != nil {
					return err
				}
			}
			return nil
		}
		if err := p.C.AddVMGroupRule(ctx, p.Node, v.VMID, group); err != nil {
			return err
		}
		worker, _, err := p.workerRules(ctx)
		if err != nil {
			return err
		}
		for _, rule := range worker {
			if err := p.C.AddVMFirewallRule(ctx, p.Node, v.VMID, rule); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p MetalPort) verify(ctx context.Context, v portVM, opts map[string]string) error {
	rules, partial, err := p.workerRules(ctx)
	if err != nil {
		return err
	}
	return p.verifyPortRules(ctx, v, opts, rules, partial)
}

func (p MetalPort) workerRules(ctx context.Context) ([]FirewallRule, bool, error) {
	if p.WorkerRules == nil {
		return nil, false, nil
	}
	policy, partial, err := p.WorkerRules(ctx)
	if err != nil || policy == nil {
		return nil, partial, err
	}
	rules, err := policy.rules(p.LeaseID)
	return rules, partial, err
}

// verifyPortRules looks at the VM's state last: only a port with nothing else against it may count as restarted.
func (p MetalPort) verifyPortRules(ctx context.Context, v portVM, opts map[string]string, worker []FirewallRule, partial bool) error {
	if !v.settled() {
		return portDrift(checkPending)
	}
	if !maps.Equal(opts, p.firewall()) {
		return portDrift("the VM firewall options differ")
	}
	entries, err := p.C.ListVMIPSetEntries(ctx, p.Node, v.VMID, "ipfilter-net0")
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].NoMatch != 0 || strings.TrimSuffix(entries[0].CIDR, "/32") != p.IP {
		return portDrift("the address filter must hold only the leased address")
	}
	rules, err := p.C.ListVMFirewallRules(ctx, p.Node, v.VMID)
	if err != nil {
		return err
	}
	if p.Maintenance != nil {
		got := make([]FirewallRule, len(rules))
		for i, r := range rules {
			got[i], got[i].Pos, got[i].Digest = r, 0, ""
		}
		want := p.Maintenance.rules()
		if len(got) != len(want) || slices.ContainsFunc(want, func(r FirewallRule) bool { return !slices.Contains(got, r) }) {
			return portDrift("the rules must allow the install services only")
		}
		return p.checkGuest(ctx, v)
	}
	seen := make([]bool, len(worker))
	var group FirewallRule
	for _, rule := range rules {
		if rule.Type == "group" && group.Action == "" && rule.Enable == 1 && rule.Iface == "" {
			group = rule
			continue
		}
		i := metalRuleIndex(worker, rule)
		if i < 0 || seen[i] {
			return portDrift(checkGroup)
		}
		seen[i] = true
	}
	if group.Action == "" || (!partial && slices.Contains(seen, false)) {
		return portDrift(checkGroup)
	}
	groups, err := p.C.ListFirewallGroups(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(groups, func(g FirewallGroup) bool {
		owner, name, ok := aliasProject(g.Comment)
		return g.Group == group.Action && ok && owner == p.ProjectID && name == DefaultSecurityGroupName
	}) {
		return portDrift(checkGroup)
	}
	return p.checkGuest(ctx, v)
}

// checkGuest is the guest's readback. A block that is missing or no longer wanted is no drift: it is put right in place.
func (p MetalPort) checkGuest(ctx context.Context, v portVM) error {
	if !v.running {
		return fmt.Errorf("%w: %w", portDrift(checkRunning), ErrPortRestarted)
	}
	_, err := p.guest(ctx, v, "check")
	if errors.Is(err, errPortBlocks) {
		return p.install(ctx, v)
	}
	return err
}

func (p MetalPort) options(ctx context.Context, v portVM) (map[string]string, error) {
	opts, err := p.C.GetVMFirewallOptions(ctx, p.Node, v.VMID)
	if err != nil {
		return nil, err
	}
	got := map[string]string{}
	for k := range metalOptions {
		got[k] = fmt.Sprint(opts[k])
	}
	return got, nil
}

func (p MetalPort) Observe(ctx context.Context) (MetalPortObservation, error) {
	v, err := p.owned(ctx)
	if err != nil {
		return MetalPortObservation{}, err
	}
	o := MetalPortObservation{Node: v.Node, UUID: v.UUID, Tags: v.live.Str("tags"), Running: v.running,
		Live: [2]string{v.live.Str("net0"), v.live.Str("net1")}, Pending: [2]string{v.pending.Str("net0"), v.pending.Str("net1")}}
	o.Firewall, err = p.options(ctx, v)
	if err != nil {
		return o, err
	}
	if err := p.noHA(ctx, v); err != nil {
		return o, err
	}
	if !v.settled() {
		return o, portDrift(checkPending)
	}
	if v.links(v.live, true) {
		o.Stage = PortClosed
		return o, nil
	}
	if !v.links(v.live, false) {
		return o, portDrift("the NICs differ")
	}
	if err = p.verify(ctx, v, o.Firewall); err != nil {
		return o, err
	}
	o.Stage, o.Forwarding = p.openStage(), true
	return o, nil
}

// close uses the live bridges, not the desired ones. A changed destination
// must never travel in the same write as a link-up. If hot unplug fails,
// stop only the positively identified port and report the unverified close.
func (p MetalPort) close(ctx context.Context) (portVM, error) {
	v, err := p.owned(ctx)
	if err != nil {
		return v, err
	}
	// Do not overwrite a pending NIC change with the live value and then
	// mistake the cleared difference for permission to open.
	if !v.settled() {
		if v.running && !v.links(v.live, true) {
			up, stopErr := p.C.StopVM(ctx, p.Node, v.VMID)
			return v, errors.Join(portDrift(checkPending), p.wait(ctx, up, stopErr))
		}
		return v, portDrift(checkPending)
	}
	if v.isolated() {
		return v, nil
	}
	params := map[string]string{}
	for _, key := range nicKeys(v.live) {
		parts := strings.Split(v.live.Str(key), ",")
		parts = slices.DeleteFunc(parts, func(s string) bool { return strings.HasPrefix(s, "link_down=") })
		params[key] = strings.Join(append(parts, "link_down=1"), ",")
	}
	if len(params) > 0 {
		err = p.configure(ctx, v, params)
	}
	after, readErr := p.owned(ctx)
	if readErr != nil {
		return v, errors.Join(err, readErr)
	}
	if err == nil && after.settled() && after.isolated() {
		return after, nil
	}
	if after.running {
		up, stopErr := p.C.StopVM(ctx, p.Node, after.VMID)
		err = errors.Join(err, p.wait(ctx, up, stopErr))
	}
	return after, errors.Join(portDrift("the links were not confirmed down"), err)
}

// isolated: every link is down, whatever a NIC was changed to. That is enough to close and to delete. An open needs the
// exact NICs.
func (v portVM) isolated() bool {
	return !slices.ContainsFunc(nicKeys(v.live), func(nic string) bool {
		return !strings.Contains(","+v.live.Str(nic)+",", ",link_down=1,")
	})
}

// checkServiceBridge refuses a service network that is a network of a project.
func (p MetalPort) checkServiceBridge(ctx context.Context) error {
	var vnets []SDNVnet
	if err := p.C.get(ctx, "/cluster/sdn/vnets", nil, &vnets); err != nil {
		return err
	}
	for _, v := range vnets {
		if _, _, tenant := aliasProject(v.Alias); v.Vnet == p.VNet && tenant {
			return portDrift("the service bridge is a project's network")
		}
	}
	return nil
}

// SetStage always breaks the old path before preparing a new one. Only an
// exact readback can open, and an uncertain final write triggers isolation.
func (p MetalPort) SetStage(ctx context.Context, stage string) (err error) {
	if stage != PortClosed && stage != p.openStage() {
		return conflictf("Unsupported Metal port stage")
	}
	v, err := p.close(ctx)
	if stage == PortClosed {
		if err != nil {
			// A VM that no longer exists, or was never recorded and so never started, has no path. A detach that
			// is repeated goes on to Delete.
			if id, gone, goneErr := p.gone(ctx); goneErr == nil && (gone || id == nil) {
				return nil
			}
		}
		return err
	}
	if err != nil {
		return err
	}
	if !v.running {
		return portDrift(checkRunning)
	}
	if !v.links(v.live, true) {
		nics := v.nics(true)
		if err = p.configure(ctx, v, map[string]string{"net0": nics[0], "net1": nics[1]}); err != nil {
			return err
		}
		if v, err = p.owned(ctx); err != nil {
			return err
		}
		if !v.settled() || !v.links(v.live, true) {
			return portDrift(checkClosed)
		}
	}
	if err = p.admit(ctx, v); err != nil {
		return err
	}
	if p.Maintenance != nil {
		err = p.checkServiceBridge(ctx)
	} else {
		err = p.checkMetalVNet(ctx, p.ProjectID, p.VNet, p.CIDR, p.Node, p.MTU)
	}
	if err != nil {
		return err
	}
	if err = p.policy(ctx, v); err != nil {
		return err
	}
	why, warn, err := p.C.FirewallNotEnforcing(ctx)
	if err != nil {
		return err
	}
	if why != "" || warn != "" {
		return portDrift("the Proxmox firewall is not enforcing every rule: " + strings.Trim(why+"; "+warn, "; "))
	}
	opts, err := p.options(ctx, v)
	if err != nil {
		return err
	}
	if err = p.verify(ctx, v, opts); err != nil {
		return err
	}
	if v, err = p.owned(ctx); err != nil {
		return err
	}
	if err = p.admit(ctx, v); err != nil {
		return err
	}
	if !v.running {
		return portDrift(checkRunning)
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, closeErr := p.close(cleanup)
			err = errors.Join(err, closeErr)
		}
	}()
	// Learn how the link-up task ended even if the caller has gone: a close before the task applied would read both
	// links as down and leave the port to open after it.
	open, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	nics := v.nics(false)
	if err = p.configure(open, v, map[string]string{"net0": nics[0], "net1": nics[1]}); err != nil {
		return err
	}
	o, err := p.Observe(ctx)
	if err == nil && !o.Forwarding {
		return portDrift("the port did not open")
	}
	return err
}

// Seen samples only the assigned address on this port, not an arbitrary guest.
func (p MetalPort) Seen(ctx context.Context) (machine, gateway bool, err error) {
	v, err := p.owned(ctx)
	if err != nil {
		return false, false, err
	}
	if !v.running || !v.settled() || !v.links(v.live, false) {
		return false, false, portDrift("the port is not open")
	}
	out, err := p.guest(ctx, v, "seen")
	if err != nil {
		return false, false, err
	}
	if !slices.Contains([]string{"0 0", "0 1", "1 0", "1 1"}, out) {
		return false, false, portDrift("the guest wire check gave no answer")
	}
	return out[0] == '1', out[2] == '1', nil
}

// gone reports the recorded port and whether its VM and disks are proven absent, as for a runner VM. A volume that is
// left keeps the port recorded: the number alone does not say whose it is.
func (p MetalPort) gone(ctx context.Context) (id *MetalPortIdentity, gone bool, err error) {
	if err := p.Validate(ctx); err != nil {
		return nil, false, err
	}
	id, err = p.Journal.PortIdentity(ctx, p.LeaseID)
	if err != nil || id == nil {
		return nil, false, err
	}
	if id.MetalPortSpec != p.MetalPortSpec || id.Pool != MetalPortPool {
		return id, false, errPortIdentity
	}
	pool, err := p.C.GetPool(ctx, id.Pool)
	if err != nil {
		return id, false, err
	}
	if pool == nil || pool.PoolID != id.Pool {
		return id, false, errPortIdentity
	}
	if slices.ContainsFunc(pool.Members, func(m PoolMember) bool { return m.VMID == id.VMID }) {
		return id, false, nil
	}
	if free, err := p.C.VMIDFree(ctx, id.VMID); err != nil || !free {
		return id, false, err
	}
	vols, err := p.C.StorageContents(ctx, id.Node, id.Storage, "images", id.VMID)
	if err != nil {
		return id, false, err
	}
	if vols == nil || len(vols) > 0 {
		return id, false, conflictf("Metal port VM %d is gone, but storage %s on node %s is not confirmed free of its disks", id.VMID, id.Storage, id.Node)
	}
	return id, true, nil
}

// Delete can be repeated: it goes on after a destroy whose end, or whose journal write, was lost.
func (p MetalPort) Delete(ctx context.Context) error {
	id, gone, err := p.gone(ctx)
	if err != nil {
		return err
	}
	if id == nil {
		rows, err := p.C.ClusterResources(ctx, "vm")
		if err != nil {
			return err
		}
		return p.leftClone(rows)
	}
	if !gone {
		if err := p.destroy(ctx); err != nil {
			return err
		}
		if id, gone, err = p.gone(ctx); err != nil {
			return err
		}
		if id == nil || !gone {
			return errPortIdentity
		}
	}
	return p.Journal.ForgetPortIdentity(ctx, *id)
}

func (p MetalPort) destroy(ctx context.Context) error {
	v, err := p.owned(ctx)
	if err != nil {
		return err
	}
	if !v.settled() || !v.isolated() {
		return portDrift(checkClosed)
	}
	if err := p.noHA(ctx, v); err != nil {
		return err
	}
	if v.running {
		up, err := p.C.StopVM(ctx, p.Node, v.VMID)
		if err := p.wait(ctx, up, err); err != nil {
			return err
		}
	}
	snaps, err := p.C.ListSnapshots(ctx, p.Node, v.VMID)
	if err != nil {
		return err
	}
	if len(snaps) != 1 || snaps[0].Name != "current" {
		return conflictf("Metal port VM %d has a snapshot. Remove it in Proxmox, then try again", v.VMID)
	}
	v, err = p.owned(ctx)
	if err != nil {
		return err
	}
	if v.running || !v.settled() || !v.isolated() {
		return portDrift(checkClosed)
	}
	up, err := p.C.DeleteVMConfigDisks(ctx, p.Node, v.VMID)
	return p.wait(ctx, up, err)
}
