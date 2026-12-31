package kamaji

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "rewrite the chart goldens in testdata/")

// goldenHelm is the Helm the goldens are made with: run -update with it. The go-test job of .github/workflows/test.yml
// pins the same (test_release_policy.py holds them equal), because another Helm may format the same render otherwise.
const goldenHelm = "v3.21.4"

// helmTemplate renders the cluster chart with one values document, as ArgoCD does for an Application.
func helmTemplate(t *testing.T, release, namespace, values string) string {
	t.Helper()
	return helmTemplateChart(t, "../../../deploy/charts/proxmox-kamaji-cluster", release, namespace, values)
}

func helmTemplateChart(t *testing.T, chart, release, namespace, values string) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required in CI, or this test proves nothing")
		}
		t.Skip("helm not installed")
	}
	f := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(helm, "template", release, chart, "-n", namespace, "-f", f).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return string(out)
}

// The chart's whole output for fixed values documents. A chart change that moves a render shows up as a diff of these
// files to review; `go test ./internal/cloud/kamaji -run TestChartGolden -update` rewrites them. The tenant cases are
// the chart's own defaults, alone and with the two tenant templates the defaults leave out (the services-side CSI
// controller, the Gateway API carriers of Gateway Fabric), so a change of the portal's values (BuildValues) does not
// touch them; the kubeadm case is the platform's own cluster (controlPlane.kind kubeadm, kubeadmTestValues).
func TestChartGolden(t *testing.T) {
	for _, c := range []struct{ name, release, namespace, values string }{
		{"tenant", "pc-c-abcd1234", "pc-p1", "{}\n"},
		{"tenant-csi-gateway", "pc-c-abcd1234", "pc-p1", "proxmox:\n  csi:\n    gateway:\n      secretName: " +
			CSIGatewaySecretName("pc-c-abcd1234") + "\n      kubeconfigSecretName: " + AdminKubeconfigSecretName("pc-c-abcd1234") + "\n"},
		{"tenant-gateway-fabric", "pc-c-abcd1234", "pc-p1", "addons:\n  nginxGatewayFabric: {enabled: true}\n"},
		// The load balancer controller (0.1.17) in default mode, with Gateway Fabric, whose Service class stays as it is,
		// and in class-only mode, where MetalLB's values are those of the tenant case.
		{"tenant-lb-default", "pc-c-abcd1234", "pc-p1", lbGoldenValues(true) + "addons:\n  nginxGatewayFabric: {enabled: true}\n"},
		{"tenant-lb-class-only", "pc-c-abcd1234", "pc-p1", lbGoldenValues(false)},
		// A bound physical worker: the VM-only selectors, the admission policies and its address at the API. The other
		// cases carry none of it.
		{"tenant-metal-worker", "pc-c-abcd1234", "pc-p1", metalGoldenValues},
		{"kubeadm", "pc-platform", "pc-platform", kubeadmTestValues},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := elideGatewayAPIFiles(t, helmTemplate(t, c.release, c.namespace, c.values))
			golden := filepath.Join("testdata", "chart-"+c.name+".golden.yaml")
			if *updateGolden {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden (run with -update to create): %v", err)
			}
			if got != string(want) {
				t.Errorf("render differs from %s (review, then -update with helm %s):\n%s", golden, goldenHelm, got)
			}
		})
	}
}

// The same machine bound again after a detach: only the data of the ConfigMap decides whether Cluster API applies it again.
func TestMetalAdmissionChangesWithTheBinding(t *testing.T) {
	data := func(values string) string {
		_, rest, ok := strings.Cut(helmTemplate(t, "pc-c-abcd1234", "pc-p1", values), "\n  metal-worker.yaml: |\n")
		text, _, end := strings.Cut(rest, "\n---\n# Source")
		if !ok || !end {
			t.Fatal("no admission policies in the render")
		}
		return text
	}
	first, second := data(metalGoldenValues), data(strings.Replace(metalGoldenValues, "intent1", "intent2", 1))
	if first == second || strings.Replace(first, "intent1", "intent2", 1) != second {
		t.Fatal("the text of a second binding is not new, or more than its intent changed")
	}
}

const metalGoldenValues = `metalWorker: {intent: intent1, nodeName: metal-0123456789abcdef01234567, cidr: 10.100.0.9/32}
kamajiControlPlane: {network: {loadBalancerSourceRanges: [198.51.100.0/24]}}
proxmox: {rwx: {server: nfs.example.com, share: /rwx, storageClassName: rwx}}
`

// lbGoldenValues is the loadBalancer block the portal writes for cluster pc-c-abcd1234 (LBValues), as YAML.
func lbGoldenValues(def bool) string {
	b, _ := json.Marshal(LBValues("pc-c-abcd1234",
		LBController{Image: "ghcr.io/mutex-solutions/proxcloud-api:v0.11.0", GatewayURL: "https://192.0.2.7:8444", Default: def}))
	return "loadBalancer: " + string(b) + "\n" // JSON is YAML
}

// elideGatewayAPIFiles puts a digest marker in place of each encoded upstream Gateway API file.
// Goldens keep the carrier shape and content hashes without inlining the large schema payloads.
func elideGatewayAPIFiles(t *testing.T, out string) string {
	t.Helper()
	files, err := filepath.Glob("../../../deploy/charts/proxmox-kamaji-cluster/files/gateway-api/v1.6.3/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("gateway-api files: %v", err)
	}
	markers := make(map[string]bool, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		body := base64.StdEncoding.EncodeToString(b)
		marker := fmt.Sprintf(`  gateway-api.yaml: "<%s sha256:%x>"`, filepath.Base(f), sha256.Sum256(b))
		markers[marker] = true
		out = strings.ReplaceAll(out, `  gateway-api.yaml: "`+body+`"`, marker)
	}
	// Fail before comparison or -update if Helm changes the payload line's formatting.
	for line := range strings.SplitSeq(out, "\n") {
		key, _, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && strings.Trim(strings.TrimSpace(key), `"'`) == "gateway-api.yaml" && !markers[line] {
			t.Fatal("unelided Gateway API payload; do not regenerate goldens with inline schema data")
		}
	}
	return out
}
