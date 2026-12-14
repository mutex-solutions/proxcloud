package platformlife

import (
	"os/exec"
	"strings"
	"testing"
)

// Exercise the unpublished chart in the regular Go chart-render suite as well
// as its standalone Python tests. No BOM pin, cluster or registry is needed.
func TestServicesGatewayNamespaces(t *testing.T) {
	helm := helmBin(t)
	const chart = "../../deploy/charts/proxcloud-services-gateway"
	render := func(namespace string, args ...string) ([]byte, error) {
		cmd := []string{"template", "edge", chart, "--namespace", namespace}
		return exec.Command(helm, append(cmd, args...)...).CombinedOutput()
	}
	if out, err := render("default"); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("the disabled gateway rendered resources: %v\n%s", err, out)
	}
	args := []string{"--set", "enabled=true", "--set-string", "address=192.0.2.10,tlsSecretName=edge-tls,s3.hostname=s3.example.invalid",
		"--set-string", "image=registry.invalid/library/haproxy@sha256:" + strings.Repeat("a", 64)}
	// A gateway and the paired stores cannot own one another's namespaces.
	// Keep the backend service and port fixed and never infer either store
	// from the Helm release namespace.
	for _, tc := range []struct{ gateway, tenant, internal string }{
		{"edge", "", ""}, {"edge", "tenant", "tenant"}, {"edge", "edge", "private"}, {"edge", "tenant", "edge"},
		{"kube-system", "tenant", "private"}, {"edge", "default", "private"}, {"edge", "tenant", "openshift"},
	} {
		set := "s3.tenantNamespace=" + tc.tenant + ",s3.internalNamespace=" + tc.internal
		out, err := render(tc.gateway, append(args, "--set-string", set)...)
		if err == nil || !strings.Contains(strings.ToLower(string(out)), "namespace") {
			t.Fatalf("expected namespace refusal for %+v: %v\n%s", tc, err, out)
		}
	}
	out, err := render("edge", append(args, "--set-string", "s3.tenantNamespace=tenant-store,s3.internalNamespace=private-store")...)
	if err != nil || strings.Contains(string(out), "private-store") {
		t.Fatalf("expected only the tenant store in rendered resources: %v\n%s", err, out)
	}
	objects := yamlObjects(t, out)
	var servers []string
	for _, o := range objects {
		if str(o, "metadata", "namespace") != "edge" {
			t.Fatal("a gateway resource was placed outside the gateway namespace")
		}
		for line := range strings.Lines(str(o, "data", "haproxy.cfg")) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "server ") {
				servers = append(servers, line)
			}
		}
	}
	if len(objects) != 4 || len(servers) != 1 || servers[0] != "server objectstore objectstore.tenant-store.svc.cluster.local:9000 check" {
		t.Fatalf("unexpected gateway resources or upstream: %d, %v", len(objects), servers)
	}
}
