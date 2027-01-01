package platformlife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// hostProbeReads is the time for the reads before the test. The test has as much less, so that the whole ends within
// probeDeadline+probeCleanup.
const hostProbeReads = time.Minute

// HostProbe is one test of a Proxmox node that is not open for customers yet: a VM on it, in a throwaway tenant network.
type HostProbe struct {
	Machine, Node, Address string // the machine's ID, its node name and address
	Target                 string // ip:port that a customer's server may reach
	Provider               *externalservice.ExternalService
	Portal                 *pve.Service // its client must see closed nodes
	SDNLock                func(ctx context.Context) (work context.Context, release func(), acquired bool, err error)
	Save                   func(ctx context.Context, p *TenantProbe) error
}

// RunHostProbe returns when everything it made is removed again. The last probe that it saves is not running any more.
func RunHostProbe(ctx context.Context, h HostProbe) {
	p := &TenantProbe{ID: fmt.Sprintf("host-%.12s", h.Machine), State: ProbeRunning, Node: h.Node, StartedAt: time.Now().UTC()}
	x, err := h.prepare(ctx, p)
	if err != nil {
		now := time.Now().UTC()
		p.State, p.FinishedAt, p.Message = ProbeError, &now, "The test was not started and nothing was made: "+clip(err.Error())
		_ = h.Save(ctx, p)
		return
	}
	x.Run(ctx, p)
}

// prepare only reads.
func (h HostProbe) prepare(ctx context.Context, p *TenantProbe) (*TenantProber, error) {
	ctx, cancel := context.WithTimeout(ctx, hostProbeReads)
	defer cancel()
	network := h.Provider.PVENetworkConfig()
	if network.Isolation != pve.IsolationEVPN {
		return nil, errors.New("the networks of this provider are not isolated with EVPN, and a new node can only be tested there")
	}
	if _, ok := network.Zones[network.DefaultZone]; !ok || network.CIDRPool == "" {
		return nil, errors.New("the provider names no default zone or no network pool (config.network.defaultZone, cidrPool)")
	}
	target, err := netip.ParseAddrPort(h.Target)
	if err != nil {
		return nil, errors.New("hosts.testTarget is not an address and a port")
	}
	members, _, err := h.Portal.C.ClusterMembers(ctx)
	if err != nil {
		return nil, errors.New("the cluster members could not be read")
	}
	var other string
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if name != h.Node && members[name].Online && members[name].Address != "" {
			other = members[name].Address
			break
		}
	}
	if other == "" { // one that is off would pass as closed
		return nil, errors.New("no other member of the cluster is online, so its management port cannot be tested")
	}
	p.Targets = []ProbeTarget{{Address: target.Addr().String(), Port: int(target.Port()), Expect: "open"},
		{Address: h.Address, Port: 8006, Expect: "closed"}, {Address: other, Port: 8006, Expect: "closed"}}
	rows, err := h.Portal.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, errors.New("the templates could not be read")
	}
	// The node was empty when it joined, so every template there is this site's.
	// The plain catalog too: a slug that config.templates pins to another node hides the copy on this one.
	found := pve.DiscoverTemplates(rows)
	catalog := append(h.Provider.PVEImageCatalog(found), (&externalservice.ExternalService{}).PVEImageCatalog(found)...)
	// A pin can be older than the node, and its number can belong to a server now.
	catalog = slices.DeleteFunc(catalog, func(t externalservice.PVETemplate) bool {
		return !slices.ContainsFunc(rows, func(r pve.ClusterResource) bool {
			return r.Node == h.Node && r.VMID == t.OnNode(h.Node) && r.Type == "qemu" && r.Template == 1 && r.Pool == pve.TemplatePool
		})
	})
	p.Image, p.Template, _ = probeImage(catalog, rows, h.Node, func(pve.ClusterResource) bool { return true })
	if p.Template == 0 {
		return nil, fmt.Errorf("%s has no Ubuntu or Debian template: run make servers again", h.Node)
	}
	p.Storage = h.Provider.PVEStorageProfiles()[h.Provider.PVEDefaultStorageProfile()].StorageFor(h.Node)
	p.Message = fmt.Sprintf("The test is running on %s.", h.Node)
	return &TenantProber{Portal: h.Portal, Net: network, SDNLock: h.SDNLock, Save: h.Save, Verdict: hostVerdict,
		Deadline: probeDeadline - hostProbeReads, hideErrorDetails: true}, nil
}

// hostVerdict: a server on the node must open the test target and get no answer from a management port. A reset is an
// answer, but it opens nothing.
func hostVerdict(p *TenantProbe) (state, msg string) {
	at := map[string][]string{}
	state = ProbePassed
	for _, t := range p.Targets {
		at[t.Result] = append(at[t.Result], net.JoinHostPort(t.Address, strconv.Itoa(t.Port)))
		if t.Expect == "open" && t.Result != "open" || t.Expect != "open" && t.Result != "none" {
			state = ProbeFailed
		}
	}
	var saw []string
	for _, r := range [][2]string{{"open", "answered"}, {"refused", "refused the connection"}, {"none", "did not answer"}} {
		if len(at[r[0]]) > 0 {
			saw = append(saw, strings.Join(at[r[0]], ", ")+" "+r[1])
		}
	}
	msg = fmt.Sprintf("From a customer network on %s: %s.", p.Node, strings.Join(saw, "; "))
	if state == ProbePassed {
		return state, msg + " Customers' networks end on this node, as they must."
	}
	return state, fmt.Sprintf("%s Customers' networks end on this node, and from there only %s must open: check its EVPN and its firewall, and that the target accepts connections.",
		msg, net.JoinHostPort(p.Targets[0].Address, strconv.Itoa(p.Targets[0].Port)))
}
