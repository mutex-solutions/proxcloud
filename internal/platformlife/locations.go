package platformlife

import (
	"cmp"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// LocationProblems compares a save with the other locations, including installer sites without
// an installation record. Only saves call it: a stored conflict must not stop a run or an upgrade.
func (in *Installation) LocationProblems(old *Installation, all []Installation, rows []externalservice.ExternalService) []string {
	pves := map[string]*externalservice.ExternalService{}
	for i := range rows {
		if rows[i].IsProxmox() {
			pves[rows[i].ID] = &rows[i]
		}
	}
	location := func(id, fallback string) string {
		if es := pves[id]; es != nil {
			display := str(es.Config, "regions", es.PVERegion(), "displayName")
			if display != "" && es.Name != "" && display != es.Name {
				return display + " (" + es.Name + ")"
			}
			return cmp.Or(display, es.Name, fallback, id)
		}
		return fallback
	}
	creating := old == nil
	if creating {
		old = &Installation{}
	}
	mine := installationNames(in)
	before := installationNames(old)
	mine = slices.DeleteFunc(mine, func(n locationName) bool { return slices.Contains(before, n) })
	var problems []string
	check := func(where string, names ...locationName) {
		for _, a := range mine {
			for _, b := range names {
				if a.value != "" && a.kind == b.kind && a.value == b.value {
					problems = append(problems, fmt.Sprintf("%s %q is already in use at location %q", a.field, a.value, where))
				}
			}
		}
	}
	// Tenant and public pools enter the comparison on create. A PUT edits only the installation.
	ours := locationRanges(in, nil)
	if creating {
		ours = append(ours, locationRanges(nil, pves[in.ServiceID])...)
	}
	previous := locationRanges(old, nil)
	alreadyUsed := func(r locationRange) bool {
		return slices.ContainsFunc(previous, func(p locationRange) bool {
			return p.field == r.field && p.contains(r.first) && p.contains(r.last)
		})
	}
	addsNetwork := creating || slices.ContainsFunc(ours, func(r locationRange) bool {
		return r.field == "platform network" && !alreadyUsed(r)
	})
	checkRanges := func(where string, other *Installation, es *externalservice.ExternalService) {
		for _, b := range locationRanges(other, es) {
			for _, a := range ours {
				if !a.overlaps(b.addrRange) {
					continue
				}
				// Only the intersection has to be new.
				if a.first.Less(b.first) {
					a.first = b.first
				}
				if b.last.Less(a.last) {
					a.last = b.last
				}
				if !alreadyUsed(a) {
					problems = append(problems, fmt.Sprintf("the %s overlaps the %s at location %q (%s)", a.field, b.field, where, a.first))
				}
			}
		}
	}
	// A template is local to a node. Either the installation or the provider may list a common API endpoint.
	checkTemplates := func(where string, other *Installation, peer *externalservice.ExternalService) {
		if len(in.Spec.NodeImage.Templates) == 0 {
			return
		}
		matches := func(api string) bool {
			return api != "" && (other != nil && externalservice.SamePVEAddress(api, other.Spec.PVEAPIURL) || peer != nil && peer.PVEAnswersAt(api))
		}
		own := pves[in.ServiceID]
		shared := own != nil && slices.ContainsFunc(own.PVEConfig().Endpoints(), matches)
		if !shared && !matches(in.Spec.PVEAPIURL) {
			return
		}
		var ours, theirs []externalservice.PVETemplate
		if own != nil && peer != nil {
			ours, theirs = own.PVETemplates(), peer.PVETemplates()
		}
		for node, id := range in.Spec.NodeImage.Templates {
			if id == old.Spec.NodeImage.Templates[node] && (shared || matches(old.Spec.PVEAPIURL)) {
				continue
			}
			if other != nil && id == other.Spec.NodeImage.Templates[node] {
				problems = append(problems, fmt.Sprintf("node template %d on %s is used at location %q", id, node, where))
				continue
			}
			// Without an installation the installer catalog itself is the only record of the site's templates.
			for _, t := range ours {
				if t.Node == node && t.VMID == id && slices.ContainsFunc(theirs, func(p externalservice.PVETemplate) bool {
					return p.Node == node && p.Name == t.Name && (other == nil || other.Spec.NodeImage.Templates[node] == p.VMID)
				}) {
					problems = append(problems, fmt.Sprintf("template name %q on %s is used at location %q", t.Name, node, where))
				}
			}
		}
	}
	owners := map[string]string{}
	installed := map[string]bool{}
	for i := range all {
		other := &all[i]
		if other.ID != "" {
			owners[other.ID] = other.ServiceID
		}
		if other.ServiceID == in.ServiceID {
			continue
		}
		where := location(other.ServiceID, other.Name)
		check(where, installationNames(other)...)
		checkRanges(where, other, nil)
		checkTemplates(where, other, pves[other.ServiceID])
		installed[other.ServiceID] = true
	}
	for i := range rows {
		es := &rows[i]
		cfg := es.Config
		owner := cmp.Or(owners[es.OwningInstallation()], str(cfg, externalservice.ProxmoxServiceIDKey),
			es.SandboxProxmoxServiceID(), str(cfg, "cluster", "proxmoxServiceId"))
		if es.IsProxmox() {
			owner = es.ID
		}
		// A row the operator kept at a Remove is not the installation's (OwnsProvider): a registry of the host
		// that is asked for would end the next run with a provider conflict (RegistryHostTaken).
		if in.ID != "" && es.OwningInstallation() == in.ID {
			continue
		}
		where := location(owner, es.Name)
		if es.IsRegistry() {
			host := locationHost(str(cfg, "registry", "host"))
			if owner != in.ServiceID {
				check(where, locationName{kind: "host", value: host})
			} else if host != "" && slices.Contains(mine, locationName{"host", "spec.registry.host", host}) {
				problems = append(problems, fmt.Sprintf("spec.registry.host %q is already in use at location %q", host, where))
			}
		}
		if owner == in.ServiceID {
			continue
		}
		check(where, locationName{kind: "provider", value: es.Name})
		var missingPrefix bool
		if es.IsProxmox() {
			checkRanges(where, nil, es)
			prefix := str(cfg, "installerNetwork", "platformPrefix")
			if prefix != "" || len(installerRanges(es, "platformCidrs")) > 0 || len(installerRanges(es, "loadBalancers")) > 0 {
				check(where, locationName{kind: "cluster", value: "pc-services"}) // services-cluster.yml.j2
				p, _ := netip.ParsePrefix(prefix)
				missingPrefix = !p.Addr().Is4()
			}
			if !installed[owner] {
				checkTemplates(where, nil, es)
			}
		} else if peer := pves[owner]; peer != nil && peer.Config["installerNetwork"] == nil && !installed[owner] && es.PlatformInstallation() == "" {
			// FillLocations also links manual rows. Match the names stage 60 gave the split providers.
			missingPrefix = es.IsKamaji() && es.Name == peer.Name+" Kubernetes" ||
				es.IsDbaas() && es.Name == peer.Name+" Databases" ||
				es.IsSandbox() && es.Name == peer.Name+" Sandboxes"
		}
		if addsNetwork && missingPrefix {
			problems = append(problems, fmt.Sprintf("run installer stage 60 (make upgrade) once at location %q to record its platform subnet before saving a new network", where))
		}
		for _, raw := range []string{es.S3Endpoint(), es.S3WebsiteEndpoint(), es.AdminAPIURL(), str(cfg, "sandbox", "domain"), str(cfg, "sandbox", "templateRegistry")} {
			if raw != "" {
				check(where, locationName{kind: "host", value: locationHost(raw)})
			}
		}
	}
	slices.Sort(problems)
	return slices.Compact(problems)
}

type locationName struct{ kind, field, value string }

func locationHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "//" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

func installationNames(in *Installation) []locationName {
	out := []locationName{{"installation", "installation name", in.Name}}
	for _, c := range in.Spec.Clusters {
		out = append(out, locationName{"cluster", "platform cluster name", cmp.Or(c.Name, DefaultClusterName)})
	}
	provider := func(suffix string) { out = append(out, locationName{"provider", "provider name", in.Name + suffix}) }
	provider(" Kubernetes")
	provider(" Databases")
	if s := in.Spec.ObjectStore; s.enabled() {
		provider(" Object Storage")
		out = append(out, locationName{"host", "spec.objectStore.host", locationHost(s.Host)})
	}
	if r := in.Spec.Registry; r.enabled() {
		provider(" Registry")
		out = append(out, locationName{"host", "spec.registry.host", locationHost(r.Host)})
	}
	if v := in.Spec.Vault; v.enabled() {
		provider(" Vault")
		out = append(out, locationName{"host", "spec.vault.host", locationHost(v.Host)})
	}
	if in.Spec.sandboxMode() != "" {
		provider(" Sandboxes")
		// Functions use the same wildcard and proxy. Neither the portal nor the seed API sources are exclusive.
		out = append(out, locationName{"host", "spec.sandbox.domain", locationHost(in.Spec.Sandbox.Domain)})
	}
	return out
}

type locationRange struct {
	field string
	addrRange
}

func installerRanges(es *externalservice.ExternalService, key string) []string {
	raw := dig(es.Config, "installerNetwork", key)
	out, _ := raw.([]string)
	values, _ := raw.([]any)
	for _, v := range values {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func locationRanges(in *Installation, es *externalservice.ExternalService) (out []locationRange) {
	add := func(field string, values ...string) {
		for _, raw := range values {
			prefixes, _ := pve.IPv4Prefixes([]string{raw})
			if len(prefixes) > 0 {
				out = append(out, locationRange{field, addrRange{prefixes[0].Addr(), lastAddr(prefixes[len(prefixes)-1])}})
			}
		}
	}
	if in != nil {
		add("platform network", in.Spec.Network.Prefix)
		for _, c := range in.Spec.Clusters {
			add("service range", c.MetalLBRange)
		}
	}
	if es == nil {
		return out
	}
	n := es.PVENetworkConfig()
	add("tenant range", n.CIDRPool)
	add("sandbox network", n.SandboxCIDRs...)
	add("platform network", str(es.Config, "installerNetwork", "platformPrefix"))
	add("platform network", installerRanges(es, "platformCidrs")...) // older installers stored only the machines
	add("service range", installerRanges(es, "loadBalancers")...)
	add("service range", installerRanges(es, "ingressAddresses")...)
	add("service range", str(es.Config, "installerNetwork", "ingress"), str(es.Config, "installerNetwork", "sandboxIngress"))
	if sb, ok := es.PVESandboxConfig(); ok {
		add("sandbox network", sb.Nodes...)
		add("service range", sb.LoadBalancers...)
		add("service range", sb.Proxy.Address)
	}
	for _, pn := range n.PublicNetworks {
		spans, _, _ := pn.Pool() // respect the gateway, range limits and exclusions, even on a shared subnet
		for _, s := range spans {
			out = append(out, locationRange{"public range", addrRange{addrOf(s.Lo), addrOf(s.Hi)}})
		}
	}
	return out
}
