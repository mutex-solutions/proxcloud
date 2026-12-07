package sandbox

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// Network is a sandbox's egress policy, E2B's SandboxNetworkConfig subset:
//
//	allowOut   CIDRs, bare IPs or domains ("example.com", "*.example.com") always reachable
//	denyOut    CIDRs or bare IPs blocked; "0.0.0.0/0" switches the sandbox to allow-list mode
//	dnsServers resolvers reachable on port 53 in allow-list mode when allowOut has a domain (default 8.8.8.8)
//
// allowInternet is the native API's switch (the console, the MCP tool): false is the allow-list mode, the same as
// "0.0.0.0/0" in denyOut. It is never stored: stored() folds it into denyOut, the one form every reader sees.
//
// Private, CGNAT and link-local ranges stay unreachable whatever this says: the cluster-wide
// policy denies them with an egressDeny, which no per-sandbox allow can override.
type Network struct {
	AllowOut   []string  `json:"allowOut,omitempty"`
	DenyOut    []string  `json:"denyOut,omitempty"`
	DNSServers *[]string `json:"dnsServers,omitempty"`

	AllowInternet *bool `json:"allowInternet,omitempty"`
}

// NetworkFromData decodes the `network` block of a native create or of SET_NETWORK. Absent or null is no policy
// (open internet). A field it does not know is an error, never ignored: a misspelt "allowInternet" would otherwise
// start a sandbox with the open internet behind a request that asked for none. A rule the policy cannot carry is an
// error too (inexpressible), so the row never shows a rule that is not in force.
func NetworkFromData(v any) (*Network, error) {
	if v == nil {
		return nil, nil
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, fmt.Errorf("network must be an object: {allowInternet, allowOut, denyOut}")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	n := &Network{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(n); err != nil {
		return nil, fmt.Errorf("network: %s (fields: allowInternet, allowOut, denyOut, dnsServers)", strings.TrimPrefix(err.Error(), "json: "))
	}
	if err := n.inexpressible(); err != nil {
		return nil, err
	}
	return n, nil
}

// inexpressible names a rule that BuildEgressPolicy would store and not render. The native path refuses it. The
// SDK path does not ask: it keeps E2B's reading, and parse must go on accepting what a sandbox already stores, or
// its resume would fail. A malformed policy is not this function's business (Validate reports it).
//
//   - a deny beside the allow-list mode: everything outside allowOut is dropped already, and an allowOut that
//     contains the deny wins over it, so the deny would be shown and never in force;
//   - a domain in allowOut beside a deny list on the open internet: a deny has exceptions by address only, so the
//     name would be shown as allowed and dropped whenever it resolves into a denied range.
func (n *Network) inexpressible() error {
	p, err := n.parse()
	switch {
	case err != nil:
		return nil
	case p.allowList && len(p.denyCIDRs) > 0:
		return fmt.Errorf("network: denyOut takes no entry while allowInternet is false: everything outside allowOut is blocked already")
	case !p.allowList && len(p.allowDomains) > 0 && len(p.denyCIDRs) > 0:
		return fmt.Errorf("network: a domain in allowOut cannot be an exception to denyOut; name its addresses, or set allowInternet false")
	}
	return nil
}

// folded is the stored form: allowInternet false becomes "0.0.0.0/0" in denyOut, as the SDK path writes it.
func (n *Network) folded() *Network {
	if n == nil || n.AllowInternet == nil {
		return n
	}
	out := *n
	out.AllowInternet = nil
	if !*n.AllowInternet && !slices.Contains(n.DenyOut, allTraffic) {
		out.DenyOut = append(slices.Clone(n.DenyOut), allTraffic)
	}
	return &out
}

// stored is the text of the sandbox's network annotation.
func (n *Network) stored() string {
	b, _ := json.Marshal(n.folded())
	return string(b)
}

// View is the native API's read of a stored policy: allowInternet false in allow-list mode, and denyOut without the
// "0.0.0.0/0" that stands for it. A native create or SET_NETWORK takes it back unchanged, unless an SDK caller
// stored a rule the native path refuses (inexpressible).
func (n *Network) View() map[string]any {
	n = n.folded()
	if n == nil {
		n = &Network{}
	}
	allow, deny, open := []any{}, []any{}, true
	for _, s := range n.AllowOut {
		allow = append(allow, s)
	}
	for _, s := range n.DenyOut {
		if pr, err := parsePrefix(strings.TrimSpace(s)); err == nil && pr.Bits() == 0 {
			open = false
			continue
		}
		deny = append(deny, s)
	}
	v := map[string]any{"allowInternet": open, "allowOut": allow, "denyOut": deny}
	if n.DNSServers != nil {
		dns := []any{}
		for _, s := range *n.DNSServers {
			dns = append(dns, s)
		}
		v["dnsServers"] = dns
	}
	return v
}

const (
	maxNetworkRules  = 64
	defaultDNSServer = "8.8.8.8"
	allTraffic       = "0.0.0.0/0"
	CNPGroup         = "cilium.io"
	CNPVersion       = "v2"
	CNPPlural        = "ciliumnetworkpolicies"
	LabelSandboxID   = "proxcloud.io/sandbox-id"
)

var domainRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// parsedNetwork splits the rules into what the Cilium policy needs.
type parsedNetwork struct {
	allowCIDRs   []netip.Prefix
	allowDomains []string
	denyCIDRs    []netip.Prefix
	dnsServers   []netip.Addr
	allowList    bool // denyOut contains 0.0.0.0/0
}

func parsePrefix(s string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(s); err == nil {
		if !p.Addr().Is4() {
			return netip.Prefix{}, fmt.Errorf("only IPv4 is supported: %q", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return netip.Prefix{}, fmt.Errorf("not an IPv4 address or CIDR: %q", s)
	}
	return netip.PrefixFrom(a, 32), nil
}

// parse validates the rules. A nil Network is the default: open internet.
func (n *Network) parse() (parsedNetwork, error) {
	var p parsedNetwork
	if n == nil {
		return p, nil
	}
	// The cap counts the stored form, so a policy that was accepted is read back whole on a resume.
	open := n.AllowInternet != nil && *n.AllowInternet
	n = n.folded()
	if len(n.AllowOut)+len(n.DenyOut) > maxNetworkRules {
		return p, fmt.Errorf("network: at most %d allowOut + denyOut rules", maxNetworkRules)
	}
	for _, s := range n.AllowOut {
		s = strings.ToLower(strings.TrimSpace(s))
		if pr, err := parsePrefix(s); err == nil {
			p.allowCIDRs = append(p.allowCIDRs, pr)
			continue
		}
		if !domainRe.MatchString(s) {
			return p, fmt.Errorf("network.allowOut: %q is not a CIDR, IPv4 address or domain", s)
		}
		p.allowDomains = append(p.allowDomains, s)
	}
	for _, s := range n.DenyOut {
		pr, err := parsePrefix(strings.TrimSpace(s))
		if err != nil {
			return p, fmt.Errorf("network.denyOut: %w (domains are not supported for deny rules)", err)
		}
		if pr.Bits() == 0 {
			if open {
				return p, fmt.Errorf("network: allowInternet is true and denyOut holds %s; choose one", allTraffic)
			}
			p.allowList = true
			continue
		}
		p.denyCIDRs = append(p.denyCIDRs, pr)
	}
	dns := []string{defaultDNSServer}
	if n.DNSServers != nil {
		dns = *n.DNSServers
	}
	if len(dns) > 10 {
		return p, fmt.Errorf("network.dnsServers: at most 10 entries")
	}
	for _, s := range dns {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || !a.Is4() {
			return p, fmt.Errorf("network.dnsServers: %q is not an IPv4 address", s)
		}
		p.dnsServers = append(p.dnsServers, a)
	}
	return p, nil
}

// Validate reports a malformed policy (400).
func (n *Network) Validate() error {
	_, err := n.parse()
	return err
}

// AllowsInternet is false when the sandbox runs in allow-list mode with nothing allowed.
func (n *Network) AllowsInternet() bool {
	p, err := n.parse()
	return err != nil || !p.allowList || len(p.allowCIDRs)+len(p.allowDomains) > 0
}

// Restrictive reports whether the rules keep out anything the open internet lets through: the allow-list mode, or a
// deny. A rule set that does not parse counts as restrictive: nothing is taken for open that is not.
func (n *Network) Restrictive() bool {
	p, err := n.parse()
	return err != nil || p.allowList || len(p.denyCIDRs) > 0
}

// AllowList reports whether the rules are the allow-list mode (allowInternet false): what they keep out, they keep
// out by allowing nothing else, so any other allow on the same pods undoes them. A rule set that does not parse counts
// as one.
func (n *Network) AllowList() bool {
	p, err := n.parse()
	return err != nil || p.allowList
}

// Same reports whether n and m are the same rules, compared in one normal form (parse, then normal): nil, {} and
// {"allowInternet":true} are all the open internet, an empty list is no list, an address is its /32, a prefix is
// masked, a name is lower case, order and repeats do not count, and the resolvers count only where an allow list
// names a domain. Rules that do not parse are compared as the native API shows them (View).
func (n *Network) Same(m *Network) bool {
	pn, errN := n.parse()
	pm, errM := m.parse()
	if errN != nil || errM != nil {
		return reflect.DeepEqual(n.View(), m.View())
	}
	pn, pm = pn.normal(), pm.normal()
	return pn.allowList == pm.allowList && slices.Equal(pn.allowCIDRs, pm.allowCIDRs) && slices.Equal(pn.allowDomains, pm.allowDomains) &&
		slices.Equal(pn.denyCIDRs, pm.denyCIDRs) && slices.Equal(pn.dnsServers, pm.dnsServers)
}

// normal is p sorted and without repeats, and without resolvers where nothing uses them: BuildEgressPolicy renders
// them only for an allow list that names a domain.
func (p parsedNetwork) normal() parsedNetwork {
	byAddr := func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	}
	slices.SortFunc(p.allowCIDRs, byAddr)
	slices.SortFunc(p.denyCIDRs, byAddr)
	slices.Sort(p.allowDomains)
	slices.SortFunc(p.dnsServers, netip.Addr.Compare)
	p.allowCIDRs, p.denyCIDRs = slices.Compact(p.allowCIDRs), slices.Compact(p.denyCIDRs)
	p.allowDomains, p.dnsServers = slices.Compact(p.allowDomains), slices.Compact(p.dnsServers)
	if !p.allowList || len(p.allowDomains) == 0 {
		p.dnsServers = nil
	}
	return p
}

// Within reports whether everything n lets out m lets out too, as far as that can be shown from the CIDRs and names
// alone; false when it cannot (the caller then says the rules widen). A domain may resolve into any range, so a name
// is within a set on the open internet only while that set denies nothing.
func (n *Network) Within(m *Network) bool {
	pn, errN := n.parse()
	pm, errM := m.parse()
	if errN != nil || errM != nil {
		return false
	}
	if !pm.allowList { // m: everything but its denies, less the allowed CIDRs inside them
		for _, d := range pm.denyCIDRs {
			if !pn.shuts(d, pm.allowCIDRs) {
				return false
			}
		}
		return true
	}
	if !pn.allowList {
		return false
	}
	for _, a := range pn.allowCIDRs {
		if !slices.ContainsFunc(pm.allowCIDRs, func(b netip.Prefix) bool { return covers(b, a) }) {
			return false
		}
	}
	for _, d := range pn.allowDomains {
		if !slices.ContainsFunc(pm.allowDomains, func(e string) bool { return e == d || namedBy(e, d) }) {
			return false
		}
	}
	if len(pn.allowDomains) > 0 { // n's resolvers, on port 53
		for _, s := range pn.dnsServers {
			if !(len(pm.allowDomains) > 0 && slices.Contains(pm.dnsServers, s)) && !slices.ContainsFunc(pm.allowCIDRs, func(b netip.Prefix) bool { return b.Contains(s) }) {
				return false
			}
		}
	}
	return true
}

// shuts reports whether p lets nothing out into d but what the allowed CIDRs of the other set (allowed) that lie
// inside d let out: those are exceptions of that set's deny d.
func (p parsedNetwork) shuts(d netip.Prefix, allowed []netip.Prefix) bool {
	excepted := func(a netip.Prefix) bool {
		return slices.ContainsFunc(allowed, func(e netip.Prefix) bool { return covers(d, e) && covers(e, a) })
	}
	if p.allowList {
		if len(p.allowDomains) > 0 { // a name may resolve into d
			return false
		}
		return !slices.ContainsFunc(p.allowCIDRs, func(a netip.Prefix) bool { return a.Overlaps(d) && !excepted(a) })
	}
	return slices.ContainsFunc(p.denyCIDRs, func(e netip.Prefix) bool { // a deny over d whose own exceptions stay out of it
		return covers(e, d) && !slices.ContainsFunc(p.allowCIDRs, func(a netip.Prefix) bool { return covers(e, a) && a.Overlaps(d) && !excepted(a) })
	})
}

// covers reports whether the prefix outer holds all of inner.
func covers(outer, inner netip.Prefix) bool {
	return outer.Bits() <= inner.Bits() && outer.Contains(inner.Addr())
}

// namedBy reports whether the pattern "*.<zone>" names the domain d: one label under the zone, as a Cilium pattern
// matches it.
func namedBy(pattern, d string) bool {
	zone, ok := strings.CutPrefix(pattern, "*")
	label, under := strings.CutSuffix(d, zone)
	return ok && under && label != "" && !strings.ContainsAny(label, ".*")
}

// PolicyOwner is the object an egress policy is garbage-collected with: a sandbox's CR, or a function's Deployment.
// It has the policy's id as its name. An empty UID is no owner (the object is not made yet).
type PolicyOwner struct{ APIVersion, Kind, UID string }

// SandboxOwner is the Sandbox CR with uid as the owner of its policy.
func SandboxOwner(uid string) PolicyOwner {
	return PolicyOwner{APIVersion: CRGroup + "/" + CRVersion, Kind: "Sandbox", UID: uid}
}

// BuildEgressPolicy renders the CiliumNetworkPolicy <id>-egress of a sandbox or a function: it selects the pods
// labelled label=id and is owned by owner. Every sandbox has one: the cluster-wide policy only grants DNS and denies
// private ranges, so a sandbox whose policy is missing has no internet at all (fail closed).
func BuildEgressPolicy(ns, id, label string, owner PolicyOwner, n *Network) (map[string]any, error) {
	p, err := n.parse()
	if err != nil {
		return nil, err
	}
	kubeDNS := map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
			"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns",
		}}},
		"toPorts": []any{map[string]any{
			"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}},
			// The DNS proxy is what lets toFQDNs learn which IPs a domain resolved to.
			"rules": map[string]any{"dns": []any{map[string]any{"matchPattern": "*"}}},
		}},
	}
	egress := []any{kubeDNS}
	var deny []any
	if p.allowList {
		if len(p.allowCIDRs) > 0 {
			egress = append(egress, map[string]any{"toCIDRSet": cidrSet(p.allowCIDRs, nil)})
		}
		if len(p.allowDomains) > 0 {
			var fqdns []any
			for _, d := range p.allowDomains {
				if strings.HasPrefix(d, "*.") {
					fqdns = append(fqdns, map[string]any{"matchPattern": d})
				} else {
					fqdns = append(fqdns, map[string]any{"matchName": d})
				}
			}
			egress = append(egress, map[string]any{"toFQDNs": fqdns})
			if len(p.dnsServers) > 0 {
				var dns []netip.Prefix
				for _, a := range p.dnsServers {
					dns = append(dns, netip.PrefixFrom(a, 32))
				}
				// Port 53 alone: the resolvers are there for lookups. Without the ports an allow list that names
				// one domain would also open 8.8.8.8:443.
				egress = append(egress, map[string]any{
					"toCIDRSet": cidrSet(dns, nil),
					"toPorts": []any{map[string]any{"ports": []any{
						map[string]any{"port": "53", "protocol": "UDP"},
						map[string]any{"port": "53", "protocol": "TCP"},
					}}},
				})
			}
		}
	} else {
		egress = append(egress, map[string]any{"toCIDRSet": []any{map[string]any{"cidr": allTraffic}}})
		// "Allowed entries always take precedence over denied entries" (E2B): an allowed CIDR
		// inside a denied one becomes an `except` of that deny.
		for _, d := range p.denyCIDRs {
			var except []netip.Prefix
			for _, a := range p.allowCIDRs {
				if d.Bits() <= a.Bits() && d.Contains(a.Addr()) {
					except = append(except, a)
				}
			}
			deny = append(deny, cidrSet([]netip.Prefix{d}, except)...)
		}
	}
	spec := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{label: id}},
		"egress":           egress,
	}
	if len(deny) > 0 {
		spec["egressDeny"] = []any{map[string]any{"toCIDRSet": deny}}
	}
	meta := map[string]any{
		"name":      id + "-egress",
		"namespace": ns,
		"labels":    map[string]any{LabelManagedBy: ManagedByValue, label: id},
	}
	if owner.UID != "" {
		meta["ownerReferences"] = []any{map[string]any{
			"apiVersion": owner.APIVersion, "kind": owner.Kind, "name": id, "uid": owner.UID,
			"blockOwnerDeletion": false,
		}}
	}
	return map[string]any{
		"apiVersion": CNPGroup + "/" + CNPVersion,
		"kind":       "CiliumNetworkPolicy",
		"metadata":   meta,
		"spec":       spec,
	}, nil
}

func cidrSet(ps []netip.Prefix, except []netip.Prefix) []any {
	out := make([]any, 0, len(ps))
	for _, pr := range ps {
		m := map[string]any{"cidr": pr.String()}
		if len(except) > 0 {
			ex := make([]any, 0, len(except))
			for _, e := range except {
				ex = append(ex, e.String())
			}
			m["except"] = ex
		}
		out = append(out, m)
	}
	return out
}
