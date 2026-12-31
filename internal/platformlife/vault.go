package platformlife

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	FeatureVault = "vault"
	vaultChart   = "proxcloud-vault"
	// Worst-case requests per eligible machine in both topologies: one
	// voter and one edge may share it; same-role HA pods must spread.
	vaultMemberMiB = 1024
	vaultEdgeMiB   = 256
	vaultNativeMiB = 128
	// CPU requests of the chart; the native edge asks for as much as the private one.
	vaultMemberMilliCPU = 500
	vaultEdgeMilliCPU   = 100
)

// RenderVault is the non-secret render input of a private installation.
// Bootstrap is an explicit first-install instruction, not inferred
// from missing state, a new pod or an empty volume.
type RenderVault struct {
	Host, Address, SealID string
	SizeGiB               int
	DataSlot              int
	PortalSources         []string
	TLS                   *StoreTLS
	Bootstrap             bool
	Replicas              int // 0/1: single voter; 3: with HAStage
	HAStage               string
	Native                *VaultNativeSpec
	// SignInOrigin is where the voters reach the issuer of the portal's
	// customers, https://host[:port]. Empty without sign-in at the native edge.
	SignInOrigin string
	// UI serves the browser console of OpenBao, VaultNativeRecord.UI.
	UI bool
}

// VaultSignIn checks the operator's OIDC client and names the origin that the
// voters' network policy opens for its issuer. ca is empty for an issuer with a
// publicly trusted certificate.
func VaultSignIn(issuer, secret, ca string) (vault.SignIn, string, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !registryPortalRE.MatchString(u.Scheme+"://"+u.Host) {
		return vault.SignIn{}, "", errors.New("vault: sign-in needs a customer issuer at https:// with a lower-case DNS name or an IPv4 address")
	}
	certs, ok := certificatesPEM(ca)
	if ca != "" && !ok {
		return vault.SignIn{}, "", errors.New("vault: the CA file of the customer issuer must hold PEM certificates and nothing else")
	}
	return vault.SignIn{Issuer: issuer, ClientSecret: secret, CA: certs}, u.Scheme + "://" + u.Host, nil
}

// vaultPlacement checks desired capacity, not live schedulability or storage
// independence. Count is the floor, not an autoscaler's possible maximum.
func vaultPlacement(replicas, count, memory int, nodes []string) bool {
	if memory < vaultMemberMiB+vaultEdgeMiB || count < 1 {
		return false
	}
	switch replicas {
	case 0, 1:
		return true
	case 3:
		hosts := map[string]bool{}
		for _, host := range nodes[:min(count, len(nodes))] {
			if host != "" {
				hosts[host] = true
			}
		}
		return len(hosts) >= 3
	default:
		return false
	}
}

func (b *BOM) validateVaultComponent(c Component) error {
	if c.Name != FeatureVault || c.Namespace != FeatureVault || c.Feature != FeatureVault || c.Cluster != ClusterWorkload ||
		c.Wave != 4 || c.Group != GroupSystem || !c.Stateful || c.Install != InstallApplication || len(c.Values) != 0 {
		return errors.New("vault requires a stateful wave 4 system workload application with matching feature and namespace, without static values")
	}
	if c.Chart.Name != vaultChart || c.Chart.Repo != ownRepo+"charts" || !sha256Digest.MatchString(c.Chart.Digest) || movingZero.MatchString(c.Chart.Version) {
		return errors.New("vault requires the digest-pinned proxcloud-vault chart from our chart repository")
	}
	for _, name := range []string{"cilium", "cert-manager", "proxmox-csi", "metallb", platformComponent, servicesGateway} {
		if !slices.ContainsFunc(b.Components, func(prior Component) bool {
			return prior.Cluster == ClusterWorkload && prior.Name == name && prior.Wave < c.Wave
		}) {
			return fmt.Errorf("vault must follow workload/%s", name)
		}
	}
	return nil
}

var (
	vaultInstallationID = regexp.MustCompile(`^pi-[0-9a-f]{8}$`)
	vaultSealID         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	vaultHost           = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	vaultSecretName     = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)*[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

func vaultIPv4(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && ip.As4()[0] != 0 && ip.As4()[0] < 224
}

func (n *VaultNativeSpec) memoryMiB() int {
	if n != nil {
		return vaultNativeMiB
	}
	return 0
}

func (n *VaultNativeSpec) values(signInOrigin string) map[string]any {
	return map[string]any{"enabled": true, "publicAddress": n.PublicAddress, "portalAddress": n.PortalAddress, "portalHost": n.PortalHost, "tlsSecret": n.TLSSecret, "signInOrigin": signInOrigin}
}

func (n *VaultNativeSpec) endpoints(id, host, private string) (netip.Addr, bool) {
	public, _ := netip.ParseAddr(n.PublicAddress)
	portal, _ := netip.ParseAddr(n.PortalAddress)
	if !vaultIPv4(public) || !vaultIPv4(portal) || public == portal || n.PublicAddress == private || n.PortalAddress == private ||
		len(n.PortalHost) > 253 || !vaultHost.MatchString(n.PortalHost) || n.PortalHost == host {
		return netip.Addr{}, false
	}
	refs := []string{n.TLSSecret, n.PublicCertificateSecret, n.EdgeClientTrustSecret}
	for i, ref := range refs {
		if len(ref) > 253 || !vaultSecretName.MatchString(ref) || slices.Contains(refs[:i], ref) {
			return netip.Addr{}, false
		}
	}
	// Neither the source certificate nor the output bundle may use a private
	// workload identity. Keep the bundle exclusions in native.yaml in sync.
	for _, name := range []string{n.PublicCertificateSecret, n.TLSSecret} {
		suffix, ok := strings.CutPrefix(name, "bao-"+id)
		if !ok {
			continue
		}
		switch suffix {
		case "-tls", "-edge-tls", "-bootstrap", "-ha-tls", "-ha-edge-tls", "-ha-bootstrap", "-peer-1-ha-tls", "-peer-2-ha-tls":
			return netip.Addr{}, false
		}
		if strings.HasPrefix(suffix, "-seal-") || strings.HasPrefix(suffix, "-ha-seal-") {
			return netip.Addr{}, false
		}
	}
	return public, true
}

// privateEndpoint is the single source for chart and client addressing.
func (v *RenderVault) privateEndpoint() (netip.Addr, error) {
	if v == nil || len(v.Host) > 253 || !vaultHost.MatchString(v.Host) {
		return netip.Addr{}, errors.New("platform: missing or invalid vault host")
	}
	ip, _ := netip.ParseAddr(v.Address)
	if !vaultIPv4(ip) {
		return netip.Addr{}, errors.New("platform: vault requires a usable IPv4 address")
	}
	return ip, nil
}

// PrivateClient takes the portal's client identity separately, never as part
// of Helm values. Do not use a caller-provided endpoint or trust bundle.
func (v *RenderVault) PrivateClient(ca, cert, key []byte) (*vault.Client, error) {
	ip, err := v.privateEndpoint()
	if err != nil {
		return nil, err
	}
	return vault.New(v.Host, ip, ca, cert, key)
}

func vaultChartValues(b *BOM, c Component, in RenderInput) (map[string]any, error) {
	v := in.Vault
	ip, err := v.privateEndpoint()
	if err != nil {
		return nil, err
	}
	if err := b.validateVaultComponent(c); err != nil {
		return nil, err
	}
	if _, err := b.storeGateway(); err != nil {
		return nil, err
	}
	if !in.ObjectStore.enabled() || in.ObjectStore.InternalCapacityGiB <= 0 {
		return nil, errors.New("platform: vault requires managed internal object storage")
	}
	if !vaultInstallationID.MatchString(in.ID) || !vaultSealID.MatchString(v.SealID) || v.DataSlot < 0 || v.SizeGiB < 16 || v.SizeGiB > 4096 {
		return nil, errors.New("platform: invalid vault installation, seal generation or disk size")
	}
	prefix, err := netip.ParsePrefix(in.NetworkPrefix)
	if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
		return nil, errors.New("platform: vault requires a valid IPv4 platform network")
	}
	pool, ok := parseRange("", in.Cluster.MetalLBRange, prefix, func(string, ...any) {})
	taken := func(addr string) bool {
		return addr == in.ObjectStore.GatewayIP || in.Registry != nil && in.Registry.Address == addr ||
			in.ArgoCD != nil && in.ArgoCD.Address == addr || in.Sandbox != nil && in.Sandbox.ProxyAddress == addr
	}
	if !ok || !pool.contains(ip) || taken(v.Address) || v.Host == in.ObjectStore.Host || in.Registry != nil && in.Registry.Host == v.Host {
		return nil, errors.New("platform: vault needs a dedicated host and address from the workload MetalLB pool")
	}
	admin, err := storeAdminSources(in.ObjectStore, in.SeedAPISources)
	if err != nil || !vaultSourcesOK(v.PortalSources, admin, pool) {
		return nil, errors.New("platform: vault needs restricted portal sources")
	}
	if !slices.ContainsFunc(in.Cluster.NodeGroups, func(g RenderNodeGroup) bool {
		return g.Name == GroupSystem && vaultPlacement(v.Replicas, g.Count, g.MemoryMiB-v.Native.memoryMiB(), g.Nodes)
	}) {
		return nil, errors.New("platform: insufficient system placement for the selected vault topology")
	}
	values := map[string]any{
		"enabled": true, "installationID": in.ID, "sealID": v.SealID, "storageClass": "std", "sizeGiB": v.SizeGiB,
		"bootstrap": v.Bootstrap, "privateHost": v.Host, "address": ip.String(), "portalSources": slices.Clone(v.PortalSources),
	}
	if why := vaultTLSProblem(v.TLS); why != "" {
		return nil, errors.New(why)
	}
	if !v.Bootstrap && v.TLS != nil && v.TLS.Mode == StoreTLSACMEDnsCF {
		values["acmeEmail"] = v.TLS.acmeEmail()
	}
	if v.DataSlot > 0 {
		values["dataSlot"] = v.DataSlot
	}
	if v.Replicas == 3 {
		if v.HAStage != "seed" && v.HAStage != "join-one" && v.HAStage != "complete" || v.Bootstrap && v.HAStage != "seed" {
			return nil, errors.New("platform: invalid stage or bootstrap for three voters")
		}
		values["replicas"], values["haStage"] = 3, v.HAStage
	} else if v.HAStage != "" {
		return nil, errors.New("platform: single voter has no HA stage")
	}
	if v.UI {
		values["ui"] = map[string]any{"enabled": true}
	}
	if n := v.Native; n != nil {
		if v.Bootstrap || v.Replicas == 3 && v.HAStage != "complete" {
			return nil, errors.New("platform: vault native edge needs a completed topology after bootstrap")
		}
		if public, ok := n.endpoints(in.ID, v.Host, v.Address); !ok || !pool.contains(public) || taken(n.PublicAddress) || taken(n.PortalAddress) {
			return nil, errors.New("platform: invalid or occupied vault native endpoints or TLS references")
		}
		values["native"] = n.values(v.SignInOrigin)
	}
	return values, nil
}

func vaultSourcesOK(sources, admin []string, pool addrRange) bool {
	if len(sources) == 0 || len(sources) > 32 {
		return false
	}
	seen := map[netip.Addr]bool{}
	for _, raw := range sources {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Bits() != 32 || !vaultIPv4(p.Addr()) || seen[p.Addr()] || pool.contains(p.Addr()) ||
			!slices.ContainsFunc(admin, func(s string) bool { a, _ := netip.ParsePrefix(s); return a.Contains(p.Addr()) }) {
			return false
		}
		seen[p.Addr()] = true
	}
	return true
}
