package platformlife

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func publicEdgeFixture(t *testing.T) (*SandboxSpec, *OperatorCertificate, string, string) {
	t.Helper()
	sb := withFunctions(sharedSandbox(), portalURL)
	edge := &sandbox.FunctionPublicEdge{Domain: "fn.example.org", Address: netip.MustParseAddr(sb.ProxyAddress).Next().String()}
	sb.Functions.PublicEdge = edge
	// Exercise the runner independently of the release pin. The published chart comparison tests the real pin.
	b := functionsBOM(t)
	if !versionAtLeast(b.Feature(FeatureSandbox).Chart.Version, "0.3.4") {
		b.Feature(FeatureSandbox).Chart.Version = "0.3.4"
	}
	ca := newTestIssuer(t)
	publicRoots = x509.NewCertPool()
	publicRoots.AddCert(ca.cert)
	t.Cleanup(func() { publicRoots = nil })
	now := time.Now()
	seal := func(name string) (*OperatorCertificate, string, string, error) {
		chain, key := ca.issue(t, []string{name}, now.Add(-time.Hour), now.Add(time.Hour), false)
		cert, err := SealCertificate(testCertKeys(t), "pi-0a1b2c3d", CertFunctionsPublic, edge.Domain, chain, key, now)
		return cert, chain, key, err
	}
	if _, _, _, err := seal("x." + edge.Domain); err == nil {
		t.Fatal("one literal host passed as a wildcard")
	}
	cert, chain, key, err := seal("*." + edge.Domain)
	if err != nil {
		t.Fatal(err)
	}
	return sb, cert, chain, key
}

func TestPublicEdgeCheck(t *testing.T) {
	in := validInstallation(t)
	pf := Preflight{Installation: in}
	if pf.publicEdgeCheck(t.Context()) != nil {
		t.Fatal("off installation checked public DNS")
	}
	sb, cert, _, _ := publicEdgeFixture(t)
	in.Spec.Sandbox = sb
	edge := sb.Functions.PublicEdge
	if in.Validate() == nil {
		t.Fatal("only one system node")
	}
	in.Spec.Clusters[0].NodeGroups[0].Count = 2
	if err := in.Validate(); err != nil || len(in.SandboxProblems()) != 0 {
		t.Fatalf("draft: %v %v", err, in.SandboxProblems())
	}
	cur := functionsBOM(t)
	badChart := copyBOM(cur.BOM)
	badChart.Feature(FeatureSandbox).Chart.Digest = ""
	if functionsChartProblem(in.Spec, badChart) == "" {
		t.Fatal("unpinned chart accepted")
	}
	badChart = copyBOM(cur.BOM)
	badChart.Feature(FeatureSandbox).Chart.Version = "0.3.3"
	if functionsChartProblem(in.Spec, badChart) == "" {
		t.Fatal("old chart accepted")
	}
	for _, bad := range []sandbox.FunctionPublicEdge{{Domain: sb.Domain, Address: edge.Address}, {Domain: "sub." + sb.Domain, Address: edge.Address}, {Domain: "example.org", Address: edge.Address}, {Domain: "*.example.org", Address: edge.Address}, {Domain: edge.Domain, Address: sb.ProxyAddress}, {Domain: edge.Domain, Address: "192.0.2.12"}} {
		sb.Functions.PublicEdge = &bad
		if in.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	sb.Functions.PublicEdge = edge
	if c := pf.publicEdgeCheck(t.Context()); c.Status != CheckFail || !strings.Contains(c.Message, CertFunctionsPublic) {
		t.Fatalf("missing certificate: %+v", c)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg).SetReply(q)
		name := q.Question[0].Name
		if label, zone, _ := strings.Cut(name, "."); zone != edge.Domain+"." || len(label) < 16 {
			t.Errorf("bad wildcard probe: %s", name)
		}
		m.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 25)}}
		_ = w.WriteMsg(m)
	})}
	go server.ActivateAndServe()
	t.Cleanup(func() { _ = server.Shutdown() })
	pf.Certificates = map[string]*OperatorCertificate{CertFunctionsPublic: cert}
	pf.PublicDNS = []string{listener.Addr().String()}
	if c := pf.publicEdgeCheck(t.Context()); c.Status != CheckOK {
		t.Fatalf("WAN address differs from VIP: %+v", c)
	}
	pf.ReservedDomains = []string{"service." + edge.Domain}
	if pf.publicEdgeCheck(t.Context()).Status != CheckFail {
		t.Fatal("reserved suffix overlap")
	}
	pf.ReservedDomains = nil

	lost := newLostSite(t) // one of two system nodes is unreachable
	pf.Workload = tlsTestClient(t, lost.wl)
	ref := refOf(cur)
	in.Status.BOM = &ref
	in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared, Functions: &FunctionsStatus{PublicEdge: edge}}
	if c := pf.publicEdgeCheck(t.Context()); c.Status != CheckWarn || !strings.Contains(c.Message, "system nodes") {
		t.Fatalf("cannot apply a replacement system machine: %+v", c)
	}
	pf.PublicDNS = nil
	if c := pf.publicEdgeCheck(t.Context()); c.Status != CheckFail || !strings.Contains(c.Message, "DNS") {
		t.Fatalf("node shortage masked missing DNS: %+v", c)
	}
	pf.PublicDNS = []string{listener.Addr().String()}
	lost.wl.put(seedNS+"sandbox-system/services/"+publicProxy, meta(publicProxy, nil))
	if c := pf.publicEdgeCheck(t.Context()); c.Status != CheckFail || !strings.Contains(c.Message, "Service") {
		t.Fatalf("node shortage masked foreign Service: %+v", c)
	}
}

// publicEdgePlatform stands before stage cluster with a public edge in the settings and two system machines.
func publicEdgePlatform(t *testing.T) (p *platform, edge *sandbox.FunctionPublicEdge, chain, key string) {
	t.Helper()
	sb, cert, chain, key := publicEdgeFixture(t)
	p = sandboxPlatform(t, RunApply, sb)
	p.functions()
	p.r.CertificateKeys = testCertKeys(t)
	p.mutate(func(_ *Run, in *Installation, sec *Secrets) {
		in.group(GroupSystem).Count = 2
		sec.Certificates = map[string]*OperatorCertificate{CertFunctionsPublic: cert}
	})
	p.upTo(stageSeedPlatform)
	p.size(p.seed, ClusterName, GroupSystem, "pve1", 2, 2)
	m := meta("system-second", map[string]any{"cluster.x-k8s.io/cluster-name": ClusterName})
	m["spec"], m["status"] = map[string]any{"infrastructureRef": map[string]any{"name": "system-second"}}, map[string]any{"phase": "Running"}
	p.seed.put(capiNS+"machines/system-second", m)
	n := meta("system-second", map[string]any{GroupLabel: GroupSystem})
	n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	p.wl.put("/api/v1/nodes/system-second", n)
	return p, sb.Functions.PublicEdge, chain, key
}

// Remove keeps the provider's id in the record, so installing again has it before the new cluster has a CNI.
func TestInstallPublicEdgeAgainAfterRemove(t *testing.T) {
	p, _, _, _ := publicEdgePlatform(t)
	p.r.FunctionPublicWakeToken = func(context.Context, *Installation, string, string) error { return nil }
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Status.Providers, in.Status.Sandbox = &ProviderIDs{Sandbox: "svc-sandbox"}, nil
	})
	ready := func(status string) {
		for path, n := range p.wl.objs {
			if strings.HasPrefix(path, "/api/v1/nodes/") {
				n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status}}}
			}
		}
	}
	ready("False")
	p.seed.unsynced["pc-platform-cilium"] = true
	if end, s := p.until(12), p.stage(stageWorkloadPlatform); end != "defer:waiting_workload_platform" || !strings.HasSuffix(s.Progress, "wave 0") || p.seed.obj(appsPath+"pc-platform-cilium") == nil {
		t.Fatalf("the CNI waits for nodes that wait for the CNI: %s %+v", end, s)
	}
	delete(p.seed.unsynced, "pc-platform-cilium")
	ready("True")
	if end, s := p.until(12), p.stage(stageRegister); !strings.HasPrefix(end, "defer:") || !strings.Contains(s.Message, "both replicas") {
		t.Fatalf("after the CNI: %s %+v %+v", end, p.stage(stageWorkloadPlatform), s)
	}
}

// The operator deleted the provider and the next Apply stops before it is registered again. The edge went with the
// provider, so Remove has nothing to ask.
func TestPublicEdgeEndsWithItsProvider(t *testing.T) {
	p, edge, _, _ := publicEdgePlatform(t)
	p.r.FunctionPublicWakeToken = func(context.Context, *Installation, string, string) error { return externalservice.ErrNotFound }
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Status.Providers = &ProviderIDs{Sandbox: "svc-sandbox"}
		in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared, Functions: &FunctionsStatus{PublicEdge: edge}}
	})
	p.seed.unsynced["pc-platform-cilium"] = true
	if end := p.until(12); end != "defer:waiting_workload_platform" {
		t.Fatalf("apply: %s %+v", end, p.stage(stageWorkloadPlatform))
	}
	_, in, _ := p.state.snapshot()
	if sandboxProviderID(in) != "" || in.BuiltPublicEdge() != nil {
		t.Fatalf("provider %q, edge %+v", sandboxProviderID(in), in.BuiltPublicEdge())
	}
	if in.Status.Sandbox == nil || in.Status.Sandbox.Functions == nil || in.Status.Sandbox.Functions.TokenVersion == "" {
		t.Fatalf("the rest of the functions' record went too: %+v", in.Status.Sandbox)
	}
}

// An earlier release forgot the provider's id and kept the edge. Remove of a lost platform asks the portal whether the edge
// went with the provider, and goes on.
func TestRemoveWithAnEdgeWithoutProvider(t *testing.T) {
	for _, refused := range []bool{false, true} {
		p := removal(t)
		p.only(StageRemoveCluster)
		p.mutate(func(r *Run, in *Installation, _ *Secrets) {
			r.Confirmed = true
			in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared, Functions: &FunctionsStatus{PublicEdge: &sandbox.FunctionPublicEdge{Domain: "fn.example.net", Address: "192.0.2.10"}}}
		})
		delete(p.pve.vms, 120)
		want := "complete"
		if refused {
			p.siteErr, want = ErrProviderConflict, "fail:"+CodeSandboxRefused
		}
		if end := p.until(8); end != want {
			t.Fatalf("refused %t: end %s: %+v", refused, end, p.stage(StageRemoveCluster))
		}
		_, in, _ := p.state.snapshot()
		if refused {
			if p.disabled != 0 || len(p.pve.writes) != 0 {
				t.Fatal("went on without the portal's answer")
			}
		} else if s := p.sites[0]; in.BuiltPublicEdge() != nil || !s.FunctionProviderGone || s.FunctionProviderID != "" {
			t.Fatalf("edge %+v, asked %+v", in.BuiltPublicEdge(), s)
		}
	}
}

func TestApplyPublicEdge(t *testing.T) {
	p, edge, chain, key := publicEdgePlatform(t)
	const secrets = seedNS + "sandbox-system/secrets/"
	const deployment = "/apis/apps/v1/namespaces/sandbox-system/deployments/" + publicProxy
	const svc = seedNS + "sandbox-system/services/" + publicProxy
	var token string
	p.r.FunctionPublicWakeToken = func(_ context.Context, _ *Installation, id, value string) error {
		if id != "svc-sandbox" {
			t.Fatal("wrong public token provider")
		}
		token = value
		return nil
	}
	metadata := func(kind string) map[string]any {
		return map[string]any{"name": publicProxy, "namespace": sandboxNamespace, "generation": 2, "annotations": map[string]any{"argocd.argoproj.io/tracking-id": "pc-platform-sandbox:" + kind + ":sandbox-system/" + publicProxy}}
	}
	p.wl.put(svc, map[string]any{"metadata": metadata("/Service"), "status": map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": edge.Address}}}}})
	// The installed chart pins its own image, independent of this portal build's chart defaults.
	const tag = ownRepo + "proxcloud-sandbox-proxy:dev-0123456"
	pin := tag + "@sha256:" + strings.Repeat("a", 64)
	deploy := func(version string, ready int, image string) {
		container := map[string]any{"image": image, "env": []any{map[string]any{"name": "FUNCTION_PUBLIC_DOMAIN", "value": edge.Domain}}}
		p.wl.put(deployment, map[string]any{"metadata": metadata("apps/Deployment"), "spec": map[string]any{"replicas": 2, "template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{"proxcloud.io/function-wake-token-version": version}}, "spec": map[string]any{"containers": []any{container}}}},
			"status": map[string]any{"replicas": 2, "readyReplicas": ready, "updatedReplicas": 2, "availableReplicas": 2, "observedGeneration": 2}})
	}
	run, _, _ := p.state.snapshot()
	deploy(run.ID, 1, pin)
	if end := p.until(12); !strings.HasPrefix(end, "defer:") || !strings.Contains(p.stage(stageRegister).Message, "both replicas") {
		t.Fatalf("one pod: %s %s %s", end, p.stage(stageWorkloadPlatform).Message, p.stage(stageRegister).Message)
	}
	_, in, sec := p.state.snapshot()
	if in.BuiltPublicEdge() != nil || token == "" || sec.FunctionPublicWake.Token != token || sec.FunctionWake.Token == token {
		t.Fatal("premature publication or wrong bearer")
	}
	if str(p.wl.obj(secrets+publicProxy+"-wake"), "data", publicWakeKey) != b64(token) || str(p.wl.obj(secrets+publicProxy+"-tls"), "data", "tls.key") != b64(key) {
		t.Fatal("public credentials not installed")
	}
	app := p.seed.obj(sandboxApp)
	if str(app, "spec", "source", "helm", "valuesObject", "functions", "publicEdge", "tokenVersion") != run.ID {
		t.Fatal("missing public values")
	}
	raw, _ := json.Marshal(app)
	if strings.Contains(string(raw), token) || strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("public credentials in Application")
	}
	enc := textcrypt.New("test-key")
	if (&Store{}).seal(*sec, enc.Encrypt).FunctionPublicWake.Token == token {
		t.Fatal("unsealed bearer")
	}
	p.leaks(t, token, "PRIVATE KEY")
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	pair, err := tls.X509KeyPair([]byte(chain), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	server.StartTLS()
	t.Cleanup(server.Close)
	probe := probePublicProxy
	t.Cleanup(func() { probePublicProxy = probe })
	probePublicProxy = func(ctx context.Context, address, domain, fingerprint string) bool {
		return address == edge.Address+":443" && probe(ctx, server.Listener.Addr().String(), domain, fingerprint)
	}
	deploy(run.ID, 2, tag)
	if end := p.once(); !strings.HasPrefix(end, "defer:") || !strings.Contains(p.stage(stageRegister).Message, "both replicas") {
		t.Fatalf("unpinned proxy: %s %s", end, p.stage(stageRegister).Message)
	}
	deploy(run.ID, 2, pin)
	apply := func() {
		t.Helper()
		if end := p.until(24); end != "complete" {
			t.Fatalf("apply: %s %s %s", end, p.stage(stageWorkloadPlatform).Message, p.stage(stageRegister).Message)
		}
	}
	apply()
	_, in, sec = p.state.snapshot()
	if in.BuiltPublicEdge() == nil || *in.BuiltPublicEdge() != *edge || p.sites[len(p.sites)-1].PublicEdge == nil {
		t.Fatal("ready proxy not published")
	}
	first := token
	snapshot := p.wl.obj(secrets + function.DomainSnapshotSecret)
	snapshot["data"] = map[string]any{function.DomainSnapshotKey: b64("retained")}
	p.newApply("repeat")
	n := p.wl.objs["/api/v1/nodes/system-second"]
	n["spec"] = map[string]any{"unschedulable": true}
	if end := p.until(12); !strings.HasPrefix(end, "defer:") || !strings.Contains(p.stage(stageWorkloadPlatform).Message, "system nodes") {
		t.Fatalf("one schedulable node: %s %s", end, p.stage(stageWorkloadPlatform).Message)
	}
	delete(n, "spec")
	apply()
	_, _, again := p.state.snapshot()
	if token != first || *again.FunctionWake != *sec.FunctionWake || again.SandboxTLSKey != sec.SandboxTLSKey {
		t.Fatal("replay changed credentials")
	}
	p.newApply("rotate")
	p.mutate(func(r *Run, _ *Installation, _ *Secrets) { r.RotateFunctionWake = true })
	deploy("rotate", 2, pin)
	apply()
	if token == first || str(p.wl.obj(secrets+function.DomainSnapshotSecret), "data", function.DomainSnapshotKey) != b64("retained") {
		t.Fatal("rotation reused token or reset snapshot")
	}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Sandbox.Functions.PublicEdge = nil })
	p.newApply("off")
	p.wl.drop(deployment)
	p.wl.drop(svc)
	apply()
	_, in, sec = p.state.snapshot()
	if token != "" || in.BuiltPublicEdge() != nil || sec.FunctionPublicWake != nil || sec.FunctionWake == nil || p.wl.obj(secrets+function.DomainSnapshotSecret) != nil || p.wl.obj(secrets+publicProxy+"-tls") != nil || p.wl.obj(secrets+publicProxy+"-wake") != nil {
		t.Fatal("edge cleanup incomplete")
	}
}
