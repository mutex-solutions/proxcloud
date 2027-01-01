package platformlife

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/publicsuffix"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	publicProxy   = "sandbox-public-proxy"
	publicWakeKey = "PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN"
)

func (s Spec) PublicEdge() *sandbox.FunctionPublicEdge {
	if f := s.functions(); f != nil {
		return f.PublicEdge
	}
	return nil
}

func (in *Installation) BuiltPublicEdge() *sandbox.FunctionPublicEdge {
	if st := in.Status.Sandbox; st != nil && st.Functions != nil {
		return st.Functions.PublicEdge
	}
	return nil
}

func (s Spec) validatePublicEdge(bad func(string, ...any), c ClusterSpec, pool addrRange, poolOK bool) {
	if s.sandboxMode() != SandboxShared || s.PublicEdge() == nil {
		bad("spec.sandbox.functions.publicEdge requires enabled functions with shared placement")
		return
	}
	edge := s.PublicEdge()
	if !slices.ContainsFunc(c.NodeGroups, func(g NodeGroup) bool { return g.Name == GroupSystem && g.floor() >= 2 }) {
		bad("spec.sandbox.functions.publicEdge requires at least two system machines at minimum size")
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(edge.Domain); err != nil || len(edge.Domain) > 200 || !domainRE.MatchString(edge.Domain) || strings.Contains("."+edge.Domain, ".xn--") {
		bad("spec.sandbox.functions.publicEdge.domain must be a dedicated lowercase ASCII DNS zone, without *.")
	}
	reserved := []string{s.Sandbox.Domain, locationHost(s.functions().PortalURL)}
	ip, _ := netip.ParseAddr(edge.Address)
	taken := s.registryAddressTaken(edge.Address) != ""
	if st := s.ObjectStore; st.enabled() {
		reserved = append(reserved, st.Host)
	}
	if r := s.Registry; r.enabled() {
		taken = taken || edge.Address == r.Address
		reserved = append(reserved, r.Host)
	}
	if v := s.Vault; v.enabled() {
		taken = taken || edge.Address == v.Address
		reserved = append(reserved, v.Host)
		if n := v.Native; n != nil {
			taken = taken || edge.Address == n.PublicAddress || edge.Address == n.PortalAddress
			reserved = append(reserved, n.PortalHost)
		}
	}
	if !vaultIPv4(ip) || !poolOK || !pool.contains(ip) || taken {
		bad("spec.sandbox.functions.publicEdge.address needs a free IPv4 address in the cluster's metallbRange")
	}
	if why := s.PublicEdgeOverlap(reserved); why != "" {
		bad("%s", why)
	}
}

// ReservedPublicDomains includes drafts at other locations and services outside managed installations.
func (in *Installation) ReservedPublicDomains(all []Installation, rows []externalservice.ExternalService) []string {
	var zones []string
	for i := range all {
		if all[i].ID == in.ID {
			continue
		}
		for _, n := range installationNames(&all[i]) {
			if n.kind == "host" {
				zones = append(zones, n.value)
			}
		}
		if e := all[i].Spec.PublicEdge(); e != nil {
			zones = append(zones, e.Domain)
		}
	}
	for i := range rows {
		es := &rows[i]
		switch {
		case es.IsHostedDNS():
			zone, _, _, _ := es.SiteZone()
			zones = append(zones, zone)
		case es.IsSandbox():
			zones = append(zones, str(es.Config, "sandbox", "domain"))
			if in.ID == "" || es.OwningInstallation() != in.ID {
				zones = append(zones, str(es.Config, "sandbox", "functions", "publicEdge", "domain"))
			}
		case es.IsRegistry():
			zones = append(zones, str(es.Config, "registry", "host"))
		case es.IsObjectStore():
			zones = append(zones, locationHost(es.S3Endpoint()), locationHost(es.S3WebsiteEndpoint()))
		}
	}
	return zones
}

func (s Spec) PublicEdgeOverlap(reserved []string) string {
	if edge := s.PublicEdge(); edge != nil {
		for _, zone := range reserved {
			zone = strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(zone)), "."), "*.")
			if zone != "" && (strings.HasSuffix("."+edge.Domain, "."+zone) || strings.HasSuffix("."+zone, "."+edge.Domain)) {
				return "spec.sandbox.functions.publicEdge.domain overlaps a reserved service name or DNS zone. Use a dedicated zone"
			}
		}
	}
	return ""
}

func publicWildcardProblem(names []string, zone string) string {
	if slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, "*."+zone) }) {
		return ""
	}
	return "The public proxy certificate must include *." + zone + " as a subject alternative name"
}

func publicCertProblem(cert *OperatorCertificate, domain string) string {
	if cert == nil {
		return "Upload a trusted wildcard certificate for *." + domain + " with PUT …/certificates/functions-public"
	}
	if why := cert.Unfit(time.Now()); why != "" {
		return why
	}
	return publicWildcardProblem(cert.DNSNames, domain)
}

// Ask for an actual wildcard expansion. A site behind NAT advertises its WAN address, not the VIP.
func wildcardAddress(ctx context.Context, resolvers []string, domain string) bool {
	name := strings.ToLower(rand.Text()) + "." + domain + "."
	for _, resolver := range resolvers {
		answers, err := powerdns.Query(ctx, resolver, name, dnsmessage.TypeA)
		if err != nil {
			continue
		}
		for _, rr := range answers {
			a, ok := rr.Body.(*dnsmessage.AResource)
			if ok && rr.Header.Class == dnsmessage.ClassINET && strings.EqualFold(rr.Header.Name.String(), name) {
				ip := netip.AddrFrom4(a.A)
				if vaultIPv4(ip) && !ip.IsPrivate() {
					return true
				}
			}
		}
	}
	return false
}

func (p Preflight) publicEdgeCheck(ctx context.Context) *Check {
	s := p.Installation.Spec
	edge := s.PublicEdge()
	if edge == nil {
		return nil
	}
	c := &Check{ID: "functions-public", Status: CheckFail}
	if c.Message = s.PublicEdgeOverlap(p.ReservedDomains); c.Message != "" {
		return c
	}
	if c.Message = publicCertProblem(p.Certificates[CertFunctionsPublic], edge.Domain); c.Message != "" {
		return c
	}
	if p.Workload != nil {
		if c.Status, c.Message = publicProxyPlacement(ctx, p.Workload); c.Status == CheckFail {
			return c
		}
	} else if p.Installation.Installed() {
		c.Message = "Cannot check the public proxy's placement and address without the platform cluster."
		return c
	}
	if !wildcardAddress(ctx, p.PublicDNS, edge.Domain) {
		c.Status, c.Message = CheckFail, "Publish a DNS-only wildcard A record for *."+edge.Domain+" pointing to the Internet address."
	} else if c.Status != CheckWarn {
		c.Status, c.Message = CheckOK, "The wildcard certificate and public DNS are ready. Test TCP 443 from outside the site after Apply."
	}
	return c
}

func publicProxyOwns(obj map[string]any, kind string) bool {
	return str(obj, "metadata", "namespace") == sandboxNamespace && str(obj, "metadata", "name") == publicProxy &&
		str(obj, "metadata", "annotations", "argocd.argoproj.io/tracking-id") == ClusterName+"-"+FeatureSandbox+":"+kind+":"+sandboxNamespace+"/"+publicProxy
}

// Apply can add or replace system machines, so a shortage only warns in Check.
// publicEdgeSynced waits for CheckOK once the waves are in.
func publicProxyPlacement(ctx context.Context, wl *kamajik8s.Client) (status, message string) {
	d, err := wl.GetCR(ctx, "apps", "v1", "deployments", sandboxNamespace, publicProxy)
	if err != nil || d != nil && !publicProxyOwns(d, "apps/Deployment") {
		return CheckFail, "Cannot establish ownership of the public proxy Deployment."
	}
	svc, err := wl.GetService(ctx, sandboxNamespace, publicProxy)
	if err != nil || svc != nil && !publicProxyOwns(svc, "/Service") {
		return CheckFail, "Cannot establish ownership of the public proxy Service."
	}
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return CheckFail, "Cannot check the public proxy's system nodes."
	}
	eligible := 0
	for _, n := range nodes {
		if freshSystemNode([]map[string]any{n}) {
			eligible++
		}
	}
	if eligible < 2 {
		return CheckWarn, "Apply waits for two Ready, schedulable system nodes for the public proxy."
	}
	return CheckOK, ""
}

// Withdraw under the provider's admission lock, before Argo CD can change the edge. A draft alone owns nothing.
func (x *acq) withdrawPublicEdge(ctx context.Context, remove bool) error {
	built := x.in.BuiltPublicEdge()
	if built == nil || !remove && reflect.DeepEqual(built, x.in.Spec.PublicEdge()) {
		return nil
	}
	id := sandboxProviderID(x.in)
	if x.r.SandboxSite == nil || id == "" {
		return permanent(CodeSandboxRefused, "Cannot check public function access and domains.")
	}
	return x.write(ctx, true, func(_ *Run, in *Installation, _ *Secrets) { in.Status.Sandbox.Functions.PublicEdge = nil }, func(tc context.Context) error {
		return sandboxSiteErr(x.r.SandboxSite(tc, x.in, &SandboxSite{FunctionProviderID: id}))
	})
}

func (x *acq) publicWakeToken(ctx context.Context, token string) error {
	id := sandboxProviderID(x.in)
	if id == "" && token == "" {
		return nil
	}
	if id == "" || x.r.FunctionPublicWakeToken == nil {
		return permanent(CodeSandboxRefused, "The public wake token needs the installation's sandbox provider.")
	}
	if err := x.r.FunctionPublicWakeToken(ctx, x.in, id, token); err != nil {
		if errors.Is(err, externalservice.ErrNotFound) {
			return err
		}
		return permanent(CodeSandboxRefused, "Could not store the public wake token. Check the sandbox provider and turn public access off before adding a new edge.")
	}
	return nil
}

func (x *acq) preparePublicEdge(ctx context.Context, wl *kamajik8s.Client) error {
	edge := x.in.Spec.PublicEdge()
	if edge == nil || sandboxProviderID(x.in) == "" {
		return nil
	}
	cert := x.sec.CertificateOf(CertFunctionsPublic)
	if why := publicCertProblem(cert, edge.Domain); why != "" {
		return permanent(CodeSandboxRefused, "%s", why)
	}
	chain, key, err := cert.Open(x.r.CertificateKeys, x.in.ID, CertFunctionsPublic)
	if err != nil {
		return permanent(CodeSandboxRefused, "Cannot open the public wildcard certificate. Upload it again.")
	}
	x.hide(key)
	// No wait for nodes here: on a new cluster they become Ready only with the CNI's wave, which comes after this.
	if status, why := publicProxyPlacement(ctx, wl); status == CheckFail {
		return waiting(CodeComponentUnhealthy, "%s", why)
	}
	if problems := (Preflight{Installation: x.in, Workload: wl}).proxyAddressTaken(ctx); len(problems) > 0 {
		return permanent(CodeSandboxRefused, "%s", problems[0])
	}
	if err := x.ensureWake(ctx, true); err != nil {
		return err
	}
	wake := x.sec.FunctionPublicWake
	if err := x.publicWakeToken(ctx, wake.Token); err != nil {
		if errors.Is(err, externalservice.ErrNotFound) {
			// A deleted provider is recreated from the private chart's identity after sync.
			return x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) { in.Status.Providers.Sandbox = "" })
		}
		return err
	}
	if err := x.publicSecret(ctx, wl, function.DomainSnapshotSecret, nil, false); err != nil {
		return err
	}
	if err := x.publicSecret(ctx, wl, publicProxy+"-tls", map[string][]byte{"tls.crt": []byte(chain), "tls.key": []byte(key)}, false); err != nil {
		return err
	}
	return x.publicSecret(ctx, wl, publicProxy+"-wake", map[string][]byte{publicWakeKey: []byte(wake.Token)}, false)
}

// Only create the snapshot. Its contents and resourceVersion belong to the domain publisher.
// Never include an API error for a Secret in a stage message, even on a rejected write.
func (x *acq) publicSecret(ctx context.Context, wl *kamajik8s.Client, name string, files map[string][]byte, remove bool) error {
	kind := "Opaque"
	if name == publicProxy+"-tls" {
		kind = "kubernetes.io/tls"
	}
	failed := waiting(CodeWorkloadUnreachable, "Could not reconcile Secret %s/%s. Check access and retry.", sandboxNamespace, name)
	obj, err := wl.GetCore(ctx, "secrets", sandboxNamespace, name)
	if err != nil {
		return failed
	}
	data := secretData(files)
	if obj == nil {
		if remove {
			return nil
		}
		obj = object("v1", "Secret", sandboxNamespace, name)
		obj["metadata"].(map[string]any)["labels"] = map[string]any{"installation": x.in.ID, "app.kubernetes.io/managed-by": ManagedBy}
		obj["type"], obj["data"] = kind, data
		if err := wl.CreateCore(ctx, "secrets", obj); err == nil {
			return nil
		} else if !kamajik8s.Conflict(err) {
			return failed
		}
		obj, err = wl.GetCore(ctx, "secrets", sandboxNamespace, name)
		if err != nil || obj == nil {
			return failed
		}
	}
	labels := dig(obj, "metadata", "labels")
	if dig(labels, "installation") != x.in.ID || dig(labels, "app.kubernetes.io/managed-by") != ManagedBy || obj["type"] != kind {
		if remove {
			return nil
		} // Another installation's Secret is not ours to delete.
		return permanent(CodeSandboxRefused, "Secret %s/%s does not belong to this installation. It was not changed.", sandboxNamespace, name)
	}
	if deleting(obj) {
		return failed
	}
	if remove {
		err = wl.DeleteCoreRevision(ctx, "secrets", sandboxNamespace, name, str(obj, "metadata", "resourceVersion"))
	} else if name != function.DomainSnapshotSecret && !reflect.DeepEqual(obj["data"], data) {
		obj["data"] = data
		err = wl.ReplaceCore(ctx, "secrets", obj)
	}
	if err != nil {
		return failed
	}
	return nil
}

func (x *acq) publicEdgeSynced(ctx context.Context, wl *kamajik8s.Client) error {
	if x.in.Spec.PublicEdge() != nil {
		if sandboxProviderID(x.in) != "" {
			if status, why := publicProxyPlacement(ctx, wl); status != CheckOK {
				return waiting(CodeComponentUnhealthy, "%s", why)
			}
			return nil
		}
		// A first install has no provider until the private chart creates its two identities.
		// Register it disabled, then render the public pods only once their bearer is stored.
		id, err := x.registerSandbox(ctx, wl)
		if err != nil {
			return err
		}
		if err := x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) {
			if in.Status.Providers == nil {
				in.Status.Providers = &ProviderIDs{}
			}
			in.Status.Providers.Sandbox = id
		}); err != nil {
			return err
		}
		return waiting(CodeComponentUnhealthy, "The sandbox provider is registered. The public proxy can now start.")
	}
	if x.sec.FunctionPublicWake == nil {
		return nil
	}
	d, err := wl.GetCR(ctx, "apps", "v1", "deployments", sandboxNamespace, publicProxy)
	if err != nil || publicProxyOwns(d, "apps/Deployment") {
		return waiting(CodeComponentUnhealthy, "Waiting for the public proxy Deployment to be removed.")
	}
	svc, err := wl.GetService(ctx, sandboxNamespace, publicProxy)
	if err != nil || publicProxyOwns(svc, "/Service") {
		return waiting(CodeComponentUnhealthy, "Waiting for the public proxy Service to be removed.")
	}
	if err := x.check(ctx); err != nil {
		return err
	}
	for _, name := range []string{publicProxy + "-wake", publicProxy + "-tls", function.DomainSnapshotSecret} {
		if err := x.publicSecret(ctx, wl, name, nil, true); err != nil {
			return err
		}
	}
	if err := x.publicWakeToken(ctx, ""); err != nil {
		return err
	}
	return x.save(ctx, func(_ *Run, _ *Installation, sec *Secrets) {
		sec.FunctionPublicWake = nil
		delete(sec.Certificates, CertFunctionsPublic)
	})
}

func publicProxyReady(d map[string]any, edge *sandbox.FunctionPublicEdge, version string) bool {
	if !publicProxyOwns(d, "apps/Deployment") || deleting(d) || intAt(d, "metadata", "generation") < 1 || dig(d, "metadata", "generation") != dig(d, "status", "observedGeneration") ||
		intAt(d, "spec", "replicas") != 2 || str(d, "spec", "template", "metadata", "annotations", "proxcloud.io/function-wake-token-version") != version {
		return false
	}
	for _, field := range []string{"replicas", "readyReplicas", "updatedReplicas", "availableReplicas"} {
		if intAt(d, "status", field) != 2 {
			return false
		}
	}
	containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	// Argo CD synced the installation's pinned chart, which can predate this portal build.
	image, _ := dig(containers[0], "image").(string)
	if !validWorkerImage(image, "proxcloud-sandbox-proxy") {
		return false
	}
	env, _ := dig(containers[0], "env").([]any)
	return slices.ContainsFunc(env, func(v any) bool { return dig(v, "name") == "FUNCTION_PUBLIC_DOMAIN" && dig(v, "value") == edge.Domain })
}

var probePublicProxy = func(ctx context.Context, address, domain, fingerprint string) bool {
	ctx, cancel := context.WithTimeout(ctx, portalDialTimeout)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: publicRoots, ServerName: "check." + domain}}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	defer conn.Close()
	leaf := conn.(*tls.Conn).ConnectionState().PeerCertificates[0]
	return fmt.Sprintf("%x", sha256.Sum256(leaf.Raw)) == fingerprint && publicWildcardProblem(leaf.DNSNames, domain) == ""
}

func (x *acq) publishPublicEdge(ctx context.Context, wl *kamajik8s.Client, id, portal string) error {
	edge := x.in.Spec.PublicEdge()
	if edge == nil || sandboxProviderID(x.in) == "" {
		return nil
	}
	wake, cert := x.sec.FunctionPublicWake, x.sec.CertificateOf(CertFunctionsPublic)
	if wake == nil || cert == nil || id != sandboxProviderID(x.in) || x.r.SandboxSite == nil {
		return permanent(CodeSandboxRefused, "The public proxy's provider or credentials changed. Apply again.")
	}
	d, err := wl.GetCR(ctx, "apps", "v1", "deployments", sandboxNamespace, publicProxy)
	if err != nil || !publicProxyReady(d, edge, wake.Version) {
		return waiting(CodeComponentUnhealthy, "Waiting for both replicas of the pinned public proxy Deployment to be Ready.")
	}
	svc, err := wl.GetService(ctx, sandboxNamespace, publicProxy)
	ingress, _ := dig(svc, "status", "loadBalancer", "ingress").([]any)
	if err != nil || !publicProxyOwns(svc, "/Service") || deleting(svc) || !slices.ContainsFunc(ingress, func(v any) bool { return dig(v, "ip") == edge.Address }) || !probePublicProxy(ctx, net.JoinHostPort(edge.Address, "443"), edge.Domain, cert.Fingerprint) {
		return waiting(CodeComponentUnhealthy, "Waiting for the public proxy VIP to serve the uploaded wildcard certificate over trusted TLS.")
	}
	return x.write(ctx, true, func(_ *Run, in *Installation, _ *Secrets) { in.Status.Sandbox.Functions.PublicEdge = edge }, func(tc context.Context) error {
		return sandboxSiteErr(x.r.SandboxSite(tc, x.in, &SandboxSite{FunctionProviderID: id, PublicEdge: edge, Kubeconfig: portal}))
	})
}
