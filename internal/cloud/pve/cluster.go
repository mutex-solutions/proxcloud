package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ClusterResource is one row of GET /cluster/resources — the sync workhorse: a
// single call returns every VM, storage, node and pool in the cluster.
type ClusterResource struct {
	ID       string  `json:"id"`   // "qemu/101", "storage/pve1/local-zfs", "node/pve1", "/pool/tp-abc"
	Type     string  `json:"type"` // "qemu" | "lxc" | "storage" | "node" | "sdn" | "pool"
	Node     string  `json:"node"`
	VMID     int     `json:"vmid"`
	Name     string  `json:"name"`
	Status   string  `json:"status"` // qemu: "running"|"stopped"; node: "online"; storage: "available"
	Pool     string  `json:"pool"`
	Template int     `json:"template"` // 1 when the qemu row is a template
	Tags     string  `json:"tags"`     // semicolon-separated
	Lock     string  `json:"lock"`
	MaxCPU   float64 `json:"maxcpu"`
	MaxMem   int64   `json:"maxmem"`
	MaxDisk  int64   `json:"maxdisk"`
	CPU      float64 `json:"cpu"`
	Mem      int64   `json:"mem"`
	Disk     int64   `json:"disk"`
	Uptime   int64   `json:"uptime"`
	Storage  string  `json:"storage"` // storage rows: the storage id
	Shared   int     `json:"shared"`  // storage rows
	Content  string  `json:"content"` // storage rows: comma-separated content types

	// NodeDown: a qemu row whose node is not online (see markNodeDown). The VM exists, nothing else in the row counts.
	NodeDown bool `json:"-"`
	// HasUse: the row of a project's VM had its cpu, mem and uptime, so that a 0 in them is a reading (inventoryVMPage).
	HasUse bool `json:"-"`
	// StatusErr: ResolveVM could not read the node, so Status is the /cluster/resources one, which reads running for a paused VM.
	StatusErr error `json:"-"`
}

// ClusterResources lists cluster-wide resources. kind filters server-side:
// "vm" | "storage" | "node" | "sdn" (empty = all).
func (c *Client) ClusterResources(ctx context.Context, kind string) ([]ClusterResource, error) {
	var form url.Values
	if kind != "" {
		form = formVals{"type": kind}.values()
	}
	var out []ClusterResource
	if err := c.get(ctx, "/cluster/resources", form, &out); err != nil {
		return nil, err
	}
	if kind == "vm" {
		c.markNodeDown(ctx, out)
	}
	return out, nil
}

// markNodeDown makes VM rows honest about a dead node. Lab, PVE 9.2: for about five minutes after a node dies its VMs
// still read as last seen, "running" included; after that as status "unknown" with no name, template flag or sizes. So
// a row of such a node says the VM exists and nothing more. Best effort: without the node list a row just stays as PVE
// gave it for one more read.
func (c *Client) markNodeDown(ctx context.Context, rows []ClusterResource) {
	var nodes []ClusterResource
	if err := c.get(ctx, "/cluster/resources", formVals{"type": "node"}.values(), &nodes); err != nil {
		return
	}
	down := map[string]bool{}
	for _, n := range nodes {
		if n.Type == "node" && n.Status != "online" {
			down[n.Node] = true
		}
	}
	for i := range rows {
		if rows[i].Type == "qemu" && down[rows[i].Node] {
			rows[i].NodeDown, rows[i].Status = true, "unknown"
		}
	}
}

// ReadListed runs read on a VM that a list of the cluster's VMs named, and says whether the VM is gone since. A destroy
// takes the VM out of its pool first, and the token has its rights through the pool: its reads then answer 403, and 404
// only once the configuration is deleted too. So after either answer the VMs are listed again. One that is not in the new
// list is gone. One that is there is read once more, where it is now: it moved, or its number is a new VM's. A second 403
// is a right that the token lacks. read can run twice.
func (c *Client) ReadListed(ctx context.Context, vm ClusterResource, read func(vm ClusterResource) error) (gone bool, err error) {
	if err = read(vm); !IsNotFound(err) && !IsForbidden(err) {
		return false, err
	}
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(rows, func(r ClusterResource) bool { return r.Type == vm.Type && r.VMID == vm.VMID })
	if i < 0 {
		return true, nil
	}
	switch err = read(rows[i]); {
	case IsNotFound(err): // the list can lag a destroy by seconds
		return true, nil
	case IsForbidden(err):
		return false, fmt.Errorf("the portal's Proxmox token sees VM %d and may not read it; give it its role on the VM's pool again: %w", vm.VMID, err)
	}
	return false, err
}

// Node is one row of GET /nodes.
type Node struct {
	Node    string  `json:"node"`
	Status  string  `json:"status"` // "online" | "offline" | "unknown"
	MaxCPU  int     `json:"maxcpu"`
	MaxMem  int64   `json:"maxmem"`
	CPU     float64 `json:"cpu"`
	Mem     int64   `json:"mem"`
	Uptime  int64   `json:"uptime"`
	Level   string  `json:"level"`
	SSLFing string  `json:"ssl_fingerprint"`
}

// Closed reads the current placement exclusions on every call, including for long-lived clients.
func (c *Client) Closed(ctx context.Context) (map[string]bool, error) {
	if c.closedNodes == nil {
		return nil, nil
	}
	names, err := c.closedNodes(ctx)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	closed := make(map[string]bool, len(names))
	for _, name := range names {
		closed[name] = true
	}
	return closed, nil
}

func (c *Client) refuseClosed(ctx context.Context, node string) error {
	closed, err := c.Closed(ctx)
	if err != nil {
		return notSentError{err}
	}
	if closed[node] {
		return notSentError{conflictf("Node %s is not open for servers yet", node)}
	}
	return nil
}

// Nodes lists nodes open for placement. Check after the live read: a node can join while it runs.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return nil, err
	}
	closed, err := c.Closed(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(nodes, func(n Node) bool { return closed[n.Node] }), nil
}

// AllNodes includes closed nodes for inventory, metering and cleanup.
func (c *Client) AllNodes(ctx context.Context) ([]Node, error) {
	var out []Node
	if err := c.get(ctx, "/nodes", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ClusterCAFingerprint reads the cluster-wide root, not the node's own API certificate.
// An empty result is unknown and cannot distinguish two registrations.
func (c *Client) ClusterCAFingerprint(ctx context.Context, node string) string {
	var certs []struct{ Filename, Fingerprint string }
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/certificates/info", nil, &certs); err != nil {
		return ""
	}
	for _, cert := range certs {
		if cert.Filename == "pve-root-ca.pem" {
			fp := strings.ToLower(strings.ReplaceAll(cert.Fingerprint, ":", ""))
			if sha256Fingerprint.MatchString(fp) {
				return fp
			}
		}
	}
	return ""
}

var sha256Fingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NextID reserves nothing — it just returns the lowest free VMID. Racy by nature;
// a server's create and a rebuild ask again when another create took the id (cloneRefused, vmidTaken).
// A number whose volumes are still on a storage (PassOver) is free to Proxmox and of no use: the answer is then a free one
// after it, below the end of the datacenter's next-id range.
func (c *Client) NextID(ctx context.Context) (int, error) {
	return c.nextID(ctx, nil)
}

// nextID also skips numbers lost by this operation that PVE may still advertise (e.g. a competing create holds the
// destination lock but hasn't published its config). Unlike a left volume, this is not a provider-wide exclusion.
func (c *Client) nextID(ctx context.Context, lost map[int]bool) (int, error) {
	// PVE returns the id as a JSON string.
	var s string
	if err := c.get(ctx, "/cluster/nextid", nil, &s); err != nil {
		return 0, err
	}
	first, err := strconv.Atoi(s)
	if err != nil || !lost[first] && !c.passedOver(first) {
		return first, err
	}
	end := nextIDEnd
	var options map[string]json.RawMessage
	if err := c.get(ctx, "/cluster/options", nil, &options); err != nil {
		slog.Warn("pve: the datacenter's next-id range could not be read; Proxmox's own default holds", "err", err)
	} else if m := nextIDUpper.FindSubmatch(options["next-id"]); m != nil {
		end, _ = strconv.Atoi(string(m[1]))
	}
	return c.freeVMID(ctx, first+1, end, lost)
}

// nextIDEnd is where Proxmox's own search for a free id ends when the datacenter's options set no other upper end; the end
// itself is not given out.
const nextIDEnd = 1000 * 1000

var nextIDUpper = regexp.MustCompile(`upper\W+(\d{1,9})`)

// FreeVMID is an id from `from` on that no guest of the cluster has and that is not passed over (PassOver): Proxmox was
// asked for this very id.
func (c *Client) FreeVMID(ctx context.Context, from int) (int, error) {
	return c.freeVMID(ctx, from, max(nextIDEnd, from+1), nil)
}

// freeVMID asks for the first ids one by one. After those it looks ahead in steps that double until an id is free, and then
// between the last taken id and that one: a thousand taken ids in a row cost some fifty questions, not a thousand for each
// create. When every step meets a taken id, in a range that is nearly full, the first maxAsked are asked one by one.
func (c *Client) freeVMID(ctx context.Context, from, end int, lost map[int]bool) (int, error) {
	const oneByOne, maxAsked = 32, 500
	free := func(id int) (bool, error) {
		if lost[id] || c.passedOver(id) {
			return false, nil
		}
		return c.VMIDFree(ctx, id)
	}
	taken, found := from-1, 0
	for step := 1; found == 0 && taken < end-1; {
		if taken >= from+oneByOne {
			step *= 2
		}
		id := min(taken+step, end-1)
		if ok, err := free(id); err != nil {
			return 0, err
		} else if ok {
			found = id
		} else {
			taken = id
		}
	}
	for found-taken > 1 {
		id := (found + taken) / 2
		if ok, err := free(id); err != nil {
			return 0, err
		} else if ok {
			found = id
		} else {
			taken = id
		}
	}
	for id := from; found == 0 && id < min(end, from+maxAsked); id++ {
		if ok, err := free(id); err != nil {
			return 0, err
		} else if ok {
			found = id
		}
	}
	if found == 0 {
		return 0, fmt.Errorf("pve: no usable VM id found from %d to %d", from, end-1)
	}
	return found, nil
}

// VMIDFree reports whether no guest in the cluster holds vmid. /cluster/nextid?vmid= reads the cluster's
// whole guest list, so unlike /cluster/resources it also sees guests this token has no VM.Audit on; any
// user may call it. PVE answers 400 with a vmid error for a held id and echoes a free id back: "VM <id> already exists"
// up to pve-manager 9.2.29, "guest ID <id> is already in use" from 9.2.30 (seen on 9.3.1).
// Any other refusal, and any 2xx that does not carry that id (null, an empty body, another number), is an
// error: callers delete on "free", so only the documented answer may count as one.
func (c *Client) VMIDFree(ctx context.Context, vmid int) (bool, error) {
	var raw json.RawMessage
	err := c.get(ctx, "/cluster/nextid", formVals{"vmid": strconv.Itoa(vmid)}.values(), &raw)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusBadRequest && vmidHeld(ae.Errors["vmid"]) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// PVE sends the id as a JSON string; a number is accepted too.
	if got := strings.Trim(string(raw), `"`); got != strconv.Itoa(vmid) {
		return false, fmt.Errorf("/cluster/nextid?vmid=%d answered %q, not the id", vmid, raw)
	}
	return true, nil
}

// CSIControllerVMID is proxmox-csi's default features.controllerVmID, which neither the platform cluster's plugin nor
// a tenant cluster's changes. The plugin names every volume it creates vm-<id>-pvc-<uuid>, and to Proxmox a disk named
// vm-<id>-… is VM <id>'s, whether a VM's config names it or not.
const CSIControllerVMID = 9999

// CSIVMIDCheck is the csi-vmid row of the connection test and of the managed-services preflight: whether a guest of
// the cluster holds CSIControllerVMID. The row is ok when the id is known to be free and a warning otherwise; it never
// fails, since the platform works either way and the danger is in what an operator may do to that guest later.
func (c *Client) CSIVMIDCheck(ctx context.Context) (msg string, free, known bool) {
	id := strconv.Itoa(CSIControllerVMID)
	free, err := c.VMIDFree(ctx, CSIControllerVMID)
	switch {
	case err != nil:
		return "Could not read whether VM id " + id + " is in use: " + err.Error() + ". proxmox-csi names its volumes vm-" + id +
			"-pvc-<uuid>; if a guest has that id, never destroy it with \"Destroy unreferenced disks owned by guest\" (docs/managed-services.md).", false, false
	case !free:
		return "VM id " + id + " is in use on this cluster. proxmox-csi names every volume it creates vm-" + id + "-pvc-<uuid>: on a site with managed " +
			"services or tenant Kubernetes, the platform's own (Kamaji etcd, the registry, managed databases) and the volumes of tenant clusters. " +
			"To Proxmox these are disks of VM " + id +
			". Never destroy VM " + id + " with \"Destroy unreferenced disks owned by guest\" ticked (qm destroy " + id +
			" --destroy-unreferenced-disks 1): that removes these volumes with it. Keep the VM as it is, and read docs/managed-services.md before you remove or move it.", false, true
	}
	return "No guest has VM id " + id + ", the id proxmox-csi names its volumes after.", true, true
}

// ManagementBridges maps each bridge that carries a node's own IP — the node
// address from /cluster/status, or the default gateway — to that node. A public
// network on such a bridge would put tenant VMs on the hypervisor's L2. nodes
// narrows the check (none = every node in the cluster).
func (c *Client) ManagementBridges(ctx context.Context, nodes ...string) (map[string]string, error) {
	mgmt, err := c.managementIfaces(ctx, nodes...)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range mgmt {
		out[m.iface] = m.node
	}
	return out, nil
}

// ManagementCIDRs lists the IPv4 networks of the bridges ManagementBridges finds on every node:
// what a tenant must not reach through an exit node, storage on that network included. A node that
// cannot answer is left out and complete comes back false: a dead node must not stop the other
// nodes' tenants from changing their networks.
func (c *Client) ManagementCIDRs(ctx context.Context) (cidrs []string, complete bool, err error) {
	nodeIP, err := c.clusterNodeIPs(ctx)
	if err != nil {
		return nil, false, err
	}
	complete = true
	for node, ip := range nodeIP {
		mgmt, err := c.nodeManagementIfaces(ctx, node, ip)
		if err != nil {
			complete = false
			continue
		}
		for _, m := range mgmt {
			if _, n, err := net.ParseCIDR(m.cidr); err == nil && n.IP.To4() != nil && !slices.Contains(cidrs, n.String()) {
				cidrs = append(cidrs, n.String())
			}
		}
	}
	return cidrs, complete, nil
}

// IfaceAddress is the address node holds on iface in /nodes/{node}/network: empty when the node has no interface of
// that name or the interface holds none. It reads the node's saved network configuration, so an address put on the
// interface at runtime (ip addr add) is not seen.
func (c *Client) IfaceAddress(ctx context.Context, node, iface string) (string, error) {
	var ifaces []struct {
		Iface   string `json:"iface"`
		Address string `json:"address"`
	}
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/network", nil, &ifaces); err != nil {
		return "", err
	}
	for _, i := range ifaces {
		if i.Iface == iface {
			return i.Address, nil
		}
	}
	return "", nil
}

// NodesWithIface lists, sorted, the nodes whose saved network configuration (/nodes/{node}/network, every type:
// bridges, bonds, VLANs, physical ports) has an interface named iface. An SDN vnet is not in that list. A node that
// cannot answer is an error: the caller is about to give the name to something new.
func (c *Client) NodesWithIface(ctx context.Context, iface string) ([]string, error) {
	nodeIP, err := c.clusterNodeIPs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for node := range nodeIP {
		var ifaces []struct {
			Iface string `json:"iface"`
		}
		if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/network", nil, &ifaces); err != nil {
			return nil, fmt.Errorf("the networks of %s: %w", node, err)
		}
		for _, i := range ifaces {
			if i.Iface == iface {
				out = append(out, node)
				break
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// NodeAddresses lists every IPv4 address the nodes hold, as /32: the /cluster/status address and the address of every
// interface in /nodes/{node}/network (uplinks, bonds and VLANs too, not only bridges with a gateway). What a node
// cannot answer for is left out and complete comes back false, as in ManagementCIDRs.
func (c *Client) NodeAddresses(ctx context.Context) (addrs []string, complete bool, err error) {
	nodeIP, err := c.clusterNodeIPs(ctx)
	if err != nil {
		return nil, false, err
	}
	complete = true
	add := func(a string) {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil && !slices.Contains(addrs, ip.String()+"/32") {
			addrs = append(addrs, ip.String()+"/32")
		}
	}
	for node, ip := range nodeIP {
		add(ip)
		var ifaces []struct {
			Address string `json:"address"`
		}
		if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/network", nil, &ifaces); err != nil {
			complete = false
			continue
		}
		for _, i := range ifaces {
			add(i.Address)
		}
	}
	slices.Sort(addrs)
	return addrs, complete, nil
}

type mgmtIface struct{ iface, node, cidr string }

func (c *Client) managementIfaces(ctx context.Context, nodes ...string) ([]mgmtIface, error) {
	nodeIP, err := c.clusterNodeIPs(ctx)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		for n := range nodeIP {
			nodes = append(nodes, n)
		}
	}
	var out []mgmtIface
	for _, node := range nodes {
		mgmt, err := c.nodeManagementIfaces(ctx, node, nodeIP[node])
		if err != nil {
			return nil, err
		}
		out = append(out, mgmt...)
	}
	return out, nil
}

// Members are the nodes of the cluster and the address each has in it; a machine that stands alone is its only member.
// None is an error: the token cannot see them.
func (c *Client) Members(ctx context.Context) (map[string]string, error) {
	members, err := c.clusterNodeIPs(ctx)
	if err == nil && len(members) == 0 {
		err = errors.New("Proxmox names no node in /cluster/status")
	}
	return members, err
}

// ClusterMember is a node as /cluster/status shows it.
type ClusterMember struct {
	Address string
	Online  bool
}

// ClusterMembers are the nodes of the cluster by name, and whether it has quorum. A machine that stands alone has none.
func (c *Client) ClusterMembers(ctx context.Context) (members map[string]ClusterMember, quorate bool, err error) {
	var status []struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		IP      string `json:"ip"`
		Online  int    `json:"online"`
		Quorate int    `json:"quorate"`
	}
	if err := c.get(ctx, "/cluster/status", nil, &status); err != nil {
		return nil, false, err
	}
	members = map[string]ClusterMember{}
	for _, s := range status {
		switch s.Type {
		case "node":
			members[s.Name] = ClusterMember{s.IP, s.Online == 1}
		case "cluster":
			quorate = s.Quorate == 1
		}
	}
	return members, quorate, nil
}

func (c *Client) clusterNodeIPs(ctx context.Context) (map[string]string, error) {
	members, _, err := c.ClusterMembers(ctx)
	if err != nil {
		return nil, err
	}
	nodeIP := map[string]string{}
	for name, m := range members {
		nodeIP[name] = m.Address
	}
	return nodeIP, nil
}

func (c *Client) nodeManagementIfaces(ctx context.Context, node, ip string) ([]mgmtIface, error) {
	bridges, err := c.nodeBridges(ctx, node, ip)
	if err != nil {
		return nil, err
	}
	var out []mgmtIface
	for _, b := range bridges {
		if b.Management {
			out = append(out, mgmtIface{b.Iface, node, b.CIDR})
		}
	}
	return out, nil
}

// NodeBridge is one bridge of a node. Management: it carries the node's own address or a default gateway, so a
// public network must not use it (ManagementBridges).
type NodeBridge struct {
	Node       string `json:"node"`
	Iface      string `json:"iface"`
	Type       string `json:"type"` // "bridge" | "OVSBridge" | "vnet"
	CIDR       string `json:"cidr,omitempty"`
	Management bool   `json:"management"`
}

// NodeBridges lists the bridges of every node, by node and name. A node that cannot answer is left out.
func (c *Client) NodeBridges(ctx context.Context) ([]NodeBridge, error) {
	nodeIP, err := c.clusterNodeIPs(ctx)
	if err != nil {
		return nil, err
	}
	out := []NodeBridge{}
	for node, ip := range nodeIP {
		bridges, err := c.nodeBridges(ctx, node, ip)
		if err != nil {
			continue
		}
		out = append(out, bridges...)
	}
	slices.SortFunc(out, func(a, b NodeBridge) int {
		return cmp.Or(strings.Compare(a.Node, b.Node), strings.Compare(a.Iface, b.Iface))
	})
	return out, nil
}

func (c *Client) nodeBridges(ctx context.Context, node, ip string) ([]NodeBridge, error) {
	var ifaces []struct {
		Iface    string `json:"iface"`
		Type     string `json:"type"`
		Address  string `json:"address"`
		Address6 string `json:"address6"`
		Gateway  string `json:"gateway"`
		Gateway6 string `json:"gateway6"`
		CIDR     string `json:"cidr"`
	}
	form := formVals{"type": "any_bridge"}.values()
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/network", form, &ifaces); err != nil {
		return nil, err
	}
	var out []NodeBridge
	for _, i := range ifaces {
		mgmt := i.Gateway != "" || i.Gateway6 != "" || (ip != "" && (i.Address == ip || i.Address6 == ip))
		out = append(out, NodeBridge{Node: node, Iface: i.Iface, Type: i.Type, CIDR: i.CIDR, Management: mgmt})
	}
	return out, nil
}

// NodesWithoutPackage lists the online nodes where a Debian package is not installed, from the package list
// `pveversion -v` prints (GET /nodes/{node}/apt/versions). The installer's preflight reads frr-pythontools the same
// way with its install credential; reading it with PVEAuditor on /nodes is not lab-verified.
func (c *Client) NodesWithoutPackage(ctx context.Context, pkg string) ([]string, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		var pkgs []struct {
			Package      string `json:"Package"`
			CurrentState string `json:"CurrentState"`
		}
		if err := c.get(ctx, "/nodes/"+url.PathEscape(n.Node)+"/apt/versions", nil, &pkgs); err != nil {
			return nil, err
		}
		installed := false
		for _, p := range pkgs {
			installed = installed || (p.Package == pkg && p.CurrentState == "Installed")
		}
		if !installed {
			out = append(out, n.Node)
		}
	}
	slices.Sort(out)
	return out, nil
}

// installedPackages is the installed version of each package in the node's list (GET /nodes/{node}/apt/versions).
func (c *Client) installedPackages(ctx context.Context, node string) (map[string]string, error) {
	var rows []struct {
		Package      string `json:"Package"`
		CurrentState string `json:"CurrentState"`
		OldVersion   string `json:"OldVersion"` // the installed one, beside Version, the one apt would install
		Version      string `json:"Version"`
	}
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/apt/versions", nil, &rows); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		if r.CurrentState == "Installed" {
			out[r.Package] = cmp.Or(r.OldVersion, r.Version)
		}
	}
	return out, nil
}

// vmidHeld reads the vmid error of /cluster/nextid?vmid= for a held id, in the wording of either pve-manager line.
// Nothing else counts: VMIDFree's callers delete on "free" and keep on "held", so an unknown error stays an error.
func vmidHeld(msg string) bool {
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "is already in use")
}
