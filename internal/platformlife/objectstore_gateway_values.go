package platformlife

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	distref "github.com/distribution/reference"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// validateGateway checks the enabled gateway's settings at save, Check and render. Only a save may keep
// values from an earlier release unchanged. Compare the effective sources: the gateway can inherit a seed edit.
func (s *ObjectStoreSpec) validateGateway(seedSources []string, stored *Spec) error {
	if !s.enabled() {
		return errors.New("platform: the gateway needs object storage enabled")
	}
	var old *ObjectStoreSpec
	if stored != nil && stored.ObjectStore.enabled() {
		old = stored.ObjectStore
	}
	var errs []error
	if (old == nil || old.Host != s.Host) && (len(s.Host) > 253 || !storeGatewayHost.MatchString(s.Host)) {
		errs = append(errs, errors.New("spec.objectStore.host must be s3.<site domain> in lower case, such as s3.example.org"))
	}
	if !s.PathStyle && (old == nil || old.PathStyle) {
		errs = append(errs, errors.New("spec.objectStore.pathStyle must be true"))
	}
	if (old == nil || old.TLSSecretRef != s.TLSSecretRef) && !storeTLSSecretNameOK(s.storeTLSSecretName()) {
		errs = append(errs, errors.New("spec.objectStore.tlsSecretRef must name a separate gateway TLS Secret, not a store root Secret"))
	}
	if why := objectStoreTLSProblem(s); why != "" {
		errs = append(errs, errors.New(why))
	}
	if old == nil || !slices.Equal(s.adminSources(seedSources), old.adminSources(stored.Seed.APISources)) {
		if _, err := storeAdminSources(s, seedSources); err != nil {
			errs = append(errs, err)
		}
	}
	addr, err := netip.ParseAddr(s.GatewayIP)
	if err != nil || !addr.Is4() {
		errs = append(errs, fmt.Errorf("spec.objectStore.gatewayIP %q is not an IPv4 address in the load balancer range", s.GatewayIP))
	} else if (old == nil || old.GatewayIP != s.GatewayIP) && (addr.As4()[0] == 0 || addr.IsLoopback() || addr.As4()[0] >= 224) {
		errs = append(errs, fmt.Errorf("spec.objectStore.gatewayIP %s is not a usable load balancer address", addr))
	}
	return errors.Join(errs...)
}

// storeGatewayAddressProblem checks the pool and the desired and last recorded assignments at preview and render.
func storeGatewayAddressProblem(in *Installation, ip string) error {
	addr, err := netip.ParseAddr(ip)
	prefix, _ := netip.ParsePrefix(in.Spec.Network.Prefix)
	pool, ok := parseRange("", in.Spec.Clusters[0].MetalLBRange, prefix, func(string, ...any) {})
	if err != nil || !ok || !pool.contains(addr) {
		return errors.New("platform: expected a gateway IPv4 address in the workload MetalLB pool")
	}
	if in.Spec.storeGatewayTaken(ip) != "" || in.Status.storeGatewayTaken(ip) != "" {
		return errors.New("platform: the gateway address is already assigned")
	}
	return nil
}

// storeGatewayTaken names the setting that gives ip to ArgoCD or sandbox-proxy, "" when none does.
func (s Spec) storeGatewayTaken(ip string) string {
	switch {
	case s.Access.ArgoCD != nil && s.Access.ArgoCD.Address == ip:
		return "spec.access.argocd.address"
	case s.sandboxMode() != "" && s.Sandbox.ProxyAddress == ip:
		return "spec.sandbox.proxyAddress"
	}
	return ""
}

// storeGatewayTaken names who a run last gave ip to: ArgoCD or sandbox-proxy, "" when neither.
func (st *Status) storeGatewayTaken(ip string) string {
	switch {
	case st.ArgoCDURL == "https://"+ip:
		return "the address the platform's ArgoCD has until an apply moves it"
	case st.Sandbox != nil && st.Sandbox.ProxyAddress == ip:
		return "the address sandbox-proxy has until an apply moves it"
	}
	return ""
}

// validateStoreGatewayTaken refuses a gateway address of ArgoCD's or sandbox-proxy's: MetalLB gives an address once. On a
// save (stored is set) an address that is new to the store block must also be free of what a run recorded. A clash
// v0.16.0 stored does not stop a save of other settings, since the block itself cannot be edited; Check names it.
func (in *Installation) validateStoreGatewayTaken(bad func(string, ...any), stored *Spec) {
	st := in.Spec.ObjectStore
	if !st.enabled() {
		return
	}
	kept := stored != nil && stored.ObjectStore.enabled() && stored.ObjectStore.GatewayIP == st.GatewayIP
	taken := in.Spec.storeGatewayTaken(st.GatewayIP)
	switch {
	case taken != "" && kept && stored.storeGatewayTaken(st.GatewayIP) == taken:
		return
	case taken == "" && stored != nil && !kept:
		taken = in.Status.storeGatewayTaken(st.GatewayIP)
	}
	if taken != "" {
		bad("spec.objectStore.gatewayIP %s is already %s: the store gateway needs an address of its own in the load balancer range", st.GatewayIP, taken)
	}
}

// storeGatewayHolders names the LoadBalancer Services of the platform cluster that have the store gateway's address, or
// ask MetalLB for it, and are not the gateway chart's own two. leaving are those this apply takes the address from
// before it creates the claims: ArgoCD at another address or at none in the settings (the claims' wave), sandbox-proxy
// with sandboxes switched off (stage cluster).
func (in *Installation) storeGatewayHolders(svcs []map[string]any, gatewayNS string) (staying, leaving []string) {
	ip := in.Spec.ObjectStore.GatewayIP
	for _, s := range svcs {
		ns, name := str(s, "metadata", "namespace"), str(s, "metadata", "name")
		if str(s, "spec", "type") != "LoadBalancer" || !serviceHolds(s, ip) {
			continue
		}
		if ns == gatewayNS && (name == "gateway-"+servicesGateway || name == "gateway-"+servicesGateway+"-admin") {
			if dig(s, "status", "loadBalancer", "ingress") != nil {
				return nil, nil // the gateway has it: who else asks for it waits in vain
			}
			continue
		}
		if (ns == argoNamespace && name == argoServer || ns == sandboxNamespace && name == "sandbox-proxy" && in.Spec.sandboxMode() == "") && in.Spec.storeGatewayTaken(ip) == "" {
			leaving = append(leaving, ns+"/"+name)
		} else {
			staying = append(staying, ns+"/"+name)
		}
	}
	return staying, leaving
}

// storeGatewayHeld is what the Check row and the run say of the Services that stand in the way.
func storeGatewayHeld(ip string, holders []string) string {
	return fmt.Sprintf("spec.objectStore.gatewayIP %s is taken: Service %s of the platform cluster has it, so the store gateway would get no address. "+
		"Free the address (move or delete that Service), then apply again.", ip, strings.Join(holders, ", "))
}

// storeAdminSources returns the CIDRs allowed to reach the store admin ports (AdminSources, or the seed's API
// sources when empty). The gateway chart accepts prefix lengths from /8 through /32.
func storeAdminSources(store *ObjectStoreSpec, seedSources []string) ([]string, error) {
	src := store.adminSources(seedSources)
	if len(src) == 0 || len(src) > maxAPISources {
		return nil, fmt.Errorf("spec.objectStore.adminSources: one to %d CIDRs", maxAPISources)
	}
	if err := cloud.StrictCIDRs(src, nil); err != nil {
		return nil, fmt.Errorf("spec.objectStore.adminSources: %v", err)
	}
	for _, c := range src {
		if p, err := netip.ParsePrefix(c); err != nil || !p.Addr().Is4() || p.Bits() < 8 {
			return nil, fmt.Errorf("spec.objectStore.adminSources %q must be an IPv4 CIDR with a prefix from /8 through /32", c)
		}
	}
	return src, nil
}

// ObjectStoreSourceProblems names every adminSources CIDR that overlaps the tenant pool, a sandbox network or a
// public network (the same rule as SiteProblems for spec.seed.apiSources): a tenant must never reach the admin ports.
func (in *Installation) ObjectStoreSourceProblems(site Site) []string {
	s := in.Spec.ObjectStore
	if !s.enabled() {
		return nil
	}
	src := s.adminSources(in.Spec.Seed.APISources)
	tenant := map[string][]string{"cidrPool": {site.CIDRPool}, "sandboxCidrs": site.Sandbox, "public networks": site.Public}
	var out []string
	for _, what := range []string{"cidrPool", "sandboxCidrs", "public networks"} {
		for _, c := range tenant[what] {
			p, err := netip.ParsePrefix(strings.TrimSpace(c))
			if err != nil {
				continue
			}
			for _, raw := range src {
				if a, err := netip.ParsePrefix(raw); err == nil && a.Overlaps(p) {
					out = append(out, fmt.Sprintf("spec.objectStore.adminSources %s overlaps %s %s: tenants must not reach the store admin ports", a, what, p))
				}
			}
		}
	}
	return out
}

// storePagesChart is the first gateway chart with s3.pagesWithoutCookies.
const storePagesChart = "0.4.0"

// StorePagesProblems is why the installation's BOM cannot serve pages from buckets without cookies as the settings ask,
// or nil. The record alone cannot say it: the save and the Check's spec row both ask here, as for AutoscaleProblems.
func (in *Installation) StorePagesProblems() []string {
	s := in.Spec.ObjectStore
	if !s.enabled() || !s.PagesWithoutCookies {
		return nil
	}
	return in.storeGatewayFeatureProblems("pagesWithoutCookies", storePagesChart)
}

func (in *Installation) StoreMeterHeaderProblems() []string {
	s := in.Spec.ObjectStore
	if !s.enabled() || !s.MeterEventHeader {
		return nil
	}
	return in.storeGatewayFeatureProblems("meterEventHeader", "0.5.4")
}

func (in *Installation) storeGatewayFeatureProblems(field, minimum string) []string {
	bom, err := bomOf(in)
	if err != nil {
		return nil
	}
	has := "no gateway chart"
	for _, c := range bom.Components {
		if c.Cluster == ClusterWorkload && c.Name == servicesGateway {
			if versionAtLeast(c.Chart.Version, minimum) {
				return nil
			}
			has = "gateway chart " + c.Chart.Version
		}
	}
	return []string{fmt.Sprintf("spec.objectStore.%s: the platform's BOM (release %s) names %s, and this needs gateway chart %s or newer. "+
		"Leave it off, upgrade the platform to a release that has it, then turn it on", field, bom.Release, has, minimum)}
}

var (
	// The enabled gateway chart requires at least two DNS labels after s3.
	storeGatewayHost = regexp.MustCompile(`^s3(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?){2,}$`)
	storeTLSName     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	// Restrict the parsed OCI name to the subset accepted by the gateway chart.
	storeGatewayImage = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}$`)
)

func gatewayImagePinned(image string) bool {
	if !storeGatewayImage.MatchString(image) {
		return false
	}
	ref, err := distref.ParseNamed(image)
	if err != nil {
		return false
	}
	if _, port, hasPort := strings.Cut(distref.Domain(ref), ":"); hasPort {
		value, err := strconv.ParseUint(port, 10, 16)
		return err == nil && value > 0
	}
	return true
}

// storeGatewayValues previews overrides for the gateway chart's defaults. The
// image comes from release metadata, never the installation form. Helm supplies
// the disabled default and the request limits. There is no activation path here.
// An address in range is not a reservation, nor proof the live address is free.
func storeGatewayValues(b *BOM, in *Installation, siteDomain, image string) (namespace string, values map[string]any, err error) {
	route, err := b.storeGateway()
	if err != nil {
		return "", nil, err
	}
	if in == nil || in.Spec.ObjectStore == nil || !in.Spec.ObjectStore.Enabled || len(in.Spec.Clusters) != 1 {
		return "", nil, errors.New("platform: gateway needs object storage on one workload cluster")
	}
	if in.Validate() != nil {
		return "", nil, errors.New("platform: invalid installation for the gateway preview")
	}
	s := in.Spec.ObjectStore
	domain := strings.TrimSuffix(strings.TrimSpace(siteDomain), ".")
	if s.Host != "s3."+domain {
		return "", nil, errors.New("platform: expected path-style S3 at the site hostname")
	}
	if !gatewayImagePinned(image) {
		return "", nil, errors.New("platform: the gateway image must be pinned by digest")
	}
	// Validate checked the network prefix and pool. Check both the desired
	// and last recorded assignments: a new spec need not have been applied.
	if err := storeGatewayAddressProblem(in, s.GatewayIP); err != nil {
		return "", nil, err
	}
	return route.Namespace, map[string]any{
		"image": image, "address": s.GatewayIP, "tlsSecretName": s.storeTLSSecretName(), "tls": storeGatewayTLSValues(s),
		"s3": storeGatewayS3Values(s, route, s.adminSources(in.Spec.Seed.APISources)),
	}, nil
}
