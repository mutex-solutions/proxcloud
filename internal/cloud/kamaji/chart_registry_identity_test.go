package kamaji

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const registryIdentityUser = "cluster.svc-1.pc-c-1"

func registryIdentityTestValues(host string) string {
	return fmt.Sprintf("registryIdentity: {hosts: [%q], audience: registry.proxcloud.io, user: %s}\n", host, registryIdentityUser)
}

func TestChartRegistryIdentity(t *testing.T) {
	const host = "registry.example.org"
	const name = "pc-c-1-registry-identity"
	values := placementValues(ordinaryGroup + fmt.Sprintf(placementGroup, "older", "pve1=9200", 1) + "    kubernetesVersions: {pve1: v1.34.9}\n")
	mustRender := func(values string) string {
		t.Helper()
		out, err := renderCluster(t, values)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, base := range []string{values + "kubernetesVersion: v1.34.9\n", kubeadmTestValues} {
		if mustRender(base) != mustRender(base+registryIdentityTestValues(host)) {
			t.Fatal("registry identity changes the render for an unsupported control plane")
		}
	}
	plain := mustRenderCluster(t, values)
	on := mustRenderCluster(t, values+registryIdentityTestValues(host))
	bootstrap := func(objs []map[string]any, group string) map[string]any {
		return named(t, objs, "KubeadmConfigTemplate", "pc-c-1-"+group+"-pve1-")
	}
	if !reflect.DeepEqual(bootstrap(plain, "older"), bootstrap(on, "older")) {
		t.Fatal("registry identity changes the bootstrap for a Kubernetes 1.34 worker")
	}
	worker := bootstrap(on, "workers")
	if digStr(worker, "metadata", "name") == digStr(bootstrap(plain, "workers"), "metadata", "name") {
		t.Fatal("enabled registry identity leaves the worker template name unchanged")
	}
	arg := map[string]string{}
	for _, item := range dig(worker, "spec", "template", "spec", "joinConfiguration", "nodeRegistration", "kubeletExtraArgs").([]any) {
		a := item.(map[string]any)
		arg[digStr(a, "name")] = digStr(a, "value")
	}
	// A node says for which hosts it was set up: a second registry is not ready on the workers of the first.
	const second = "second.example.org:5443"
	labels := func(worker map[string]any) (out string) {
		for _, item := range dig(worker, "spec", "template", "spec", "joinConfiguration", "nodeRegistration", "kubeletExtraArgs").([]any) {
			if a := item.(map[string]any); digStr(a, "name") == "node-labels" {
				out = "," + digStr(a, "value") + ","
			}
		}
		return out
	}
	both := bootstrap(mustRenderCluster(t, values+strings.Replace(registryIdentityTestValues(host), "]", fmt.Sprintf(", %q]", second), 1)), "workers")
	for _, tc := range []struct {
		worker map[string]any
		host   string
		want   bool
	}{{worker, host, true}, {worker, second, false}, {both, host, true}, {both, second, true}} {
		if got := strings.Contains(labels(tc.worker), ","+RegistryIdentityNodeLabel(tc.host)+"=1,"); got != tc.want {
			t.Fatalf("label of %s = %v, want %v: %s", tc.host, got, tc.want, labels(tc.worker))
		}
	}
	files := dig(worker, "spec", "template", "spec", "files").([]any)
	if len(files) != 2 || digStr(files[0].(map[string]any), "path") != arg["image-credential-provider-config"] ||
		digStr(files[1].(map[string]any), "path") != arg["image-credential-provider-bin-dir"]+"/proxcloud-registry" ||
		digStr(files[0].(map[string]any), "permissions") != "0600" || digStr(files[1].(map[string]any), "permissions") != "0700" {
		t.Fatalf("wrong bootstrap file paths, modes or kubelet flags: %v", arg)
	}
	for _, item := range files {
		file := item.(map[string]any)
		for _, token := range []string{"{{", "{%", "{#"} {
			if strings.Contains(digStr(file, "content"), token) {
				t.Fatalf("%s contains a Jinja marker %q", digStr(file, "path"), token)
			}
		}
	}
	var config map[string]any
	if err := yaml.Unmarshal([]byte(digStr(files[0].(map[string]any), "content")), &config); err != nil {
		t.Fatal(err)
	}
	provider := config["providers"].([]any)[0].(map[string]any)
	if digStr(provider, "tokenAttributes", "cacheType") != "Token" || digStr(provider, "tokenAttributes", "serviceAccountTokenAudience") != "registry.proxcloud.io" ||
		dig(provider, "tokenAttributes", "requireServiceAccount") != true || !reflect.DeepEqual(dig(provider, "matchImages"), []any{host}) ||
		!reflect.DeepEqual(dig(provider, "args"), []any{registryIdentityUser, host}) {
		t.Fatalf("wrong provider configuration: %v", config)
	}
	carrier := find(on, "ConfigMap", name)
	rbac := renderedObjects(t, digStr(carrier, "data", "registry-identity.yaml"))
	role := find(rbac, "ClusterRole", "proxcloud-registry-identity")
	binding := find(rbac, "ClusterRoleBinding", "proxcloud-registry-identity")
	if !reflect.DeepEqual(role["rules"], []any{map[string]any{
		"apiGroups": []any{""}, "resources": []any{"registry.proxcloud.io"}, "verbs": []any{"request-serviceaccounts-token-audience"},
	}}) || !reflect.DeepEqual(binding["subjects"], []any{map[string]any{
		"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": "system:nodes",
	}}) || digStr(binding, "roleRef", "name") != "proxcloud-registry-identity" {
		t.Fatalf("wrong registry identity RBAC: %v %v", role, binding)
	}
	set := find(on, "ClusterResourceSet", "pc-c-1-tenant-config")
	if !strings.Contains(mustJSON(dig(set, "spec", "resources")), mustJSON(map[string]any{"kind": "ConfigMap", "name": name})) {
		t.Fatalf("the resource set does not apply the registry identity RBAC: %v", set)
	}
	if _, err := renderCluster(t, values+registryIdentityTestValues("*.example.org")); err == nil || !strings.Contains(err.Error(), "must be exact") {
		t.Fatalf("a wildcard host should be refused: %v", err)
	}
}

func TestRegistryIdentityPlugin(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	const token = "fake-pod-token"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if r.Method != "GET" || r.URL.Path != "/token" || r.URL.Query().Get("service") != r.Host ||
			!ok || user != registryIdentityUser || password != token {
			t.Error("bad /token request")
			http.Error(w, "bad request", 400)
			return
		}
		switch r.URL.Query().Get("scope") {
		case "repository:project/sub/image:pull":
			fmt.Fprint(w, `{"token":"fake-registry-pass"}`)
		case "repository:project/denied:pull":
			w.WriteHeader(http.StatusForbidden)
		case "repository:project/invalid:pull":
			w.WriteHeader(http.StatusUnauthorized)
		case "repository:project/slow:pull":
			<-r.Context().Done()
		case "repository:project/redirect:pull":
			http.Redirect(w, r, "/another-server", http.StatusTemporaryRedirect)
		default:
			t.Error("wrong repository scope")
			http.Error(w, "bad scope", 400)
		}
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "https://")
	objs := mustRenderCluster(t, placementValues(ordinaryGroup)+registryIdentityTestValues(host))
	worker := named(t, objs, "KubeadmConfigTemplate", "pc-c-1-workers-pve1-")
	files := dig(worker, "spec", "template", "spec", "files").([]any)
	dir := t.TempDir()
	script, ca := filepath.Join(dir, "provider.py"), filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(script, []byte(digStr(files[1].(map[string]any), "content")), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, image, duration string
		allowed               bool
	}{
		{"200", host + "/project/sub/image:test@sha256:0123", "60s", true},
		{"403", host + "/project/denied", "0s", false},
		{"401", host + "/project/invalid", "0s", false},
		{"timeout", host + "/project/slow", "0s", true},
		{"redirect", host + "/project/redirect", "0s", true},
		{"foreign-host", "other.example.org/project/denied", "0s", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-I", script, registryIdentityUser, host)
			cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+ca)
			cmd.Stdin = strings.NewReader(mustJSON(map[string]string{"image": tc.image, "serviceAccountToken": token}))
			out, err := cmd.CombinedOutput()
			var result map[string]any
			if err != nil || json.Unmarshal(out, &result) != nil {
				t.Fatalf("provider returned %q (%v)", out, err)
			}
			auth := map[string]any{}
			if tc.allowed {
				auth[host] = map[string]any{"username": registryIdentityUser, "password": token}
			}
			if result["apiVersion"] != "credentialprovider.kubelet.k8s.io/v1" || result["kind"] != "CredentialProviderResponse" ||
				result["cacheKeyType"] != "Image" || result["cacheDuration"] != tc.duration || !reflect.DeepEqual(result["auth"], auth) {
				t.Fatalf("wrong credential response: %s", out)
			}
		})
	}
}

func TestRegistryIdentityValues(t *testing.T) {
	api := newFakeAPI()
	cfg := testCfg()
	spec := testSpec()
	svc := NewWithAPI(api, cfg, "svc-1")
	typeValues := func() any {
		return dig(api.apps["argocd/"+spec.ID], "spec", "source", "helm", "valuesObject", "registryIdentity")
	}
	hosts := []string{"north.example.org", "south.example.org"}
	lookupErr := errors.New("registry lookup failed")
	var cause error
	reads := 0
	lookup := func(context.Context) ([]string, error) { reads++; return hosts, cause }
	svc.RegistryHosts = lookup
	if _, err := svc.CreateCluster(t.Context(), spec, ClusterSecrets{}); err != nil || reads != 0 || typeValues() != nil {
		t.Fatalf("old chart: reads=%d, identity=%v, err=%v", reads, typeValues(), err)
	}
	if err := svc.SetChartVersion(t.Context(), spec.ID, RegistryIdentityChartVersion); err != nil {
		t.Fatal(err)
	}
	want := mustJSON(map[string]any{"hosts": hosts, "audience": "registry.proxcloud.io", "user": "cluster.svc-1." + spec.ID})
	if got := mustJSON(typeValues()); got != want {
		t.Fatalf("re-pin: identity=%s, want %s", got, want)
	}
	lastGood := mustJSON(api.apps["argocd/"+spec.ID])
	cause = lookupErr
	if err := svc.SetChartVersion(t.Context(), spec.ID, "0.3.6"); !errors.Is(err, lookupErr) || mustJSON(api.apps["argocd/"+spec.ID]) != lastGood {
		t.Fatalf("failed lookup must leave the application unchanged: %v", err)
	}
	cause = nil
	hosts = nil
	before := reads
	if err := svc.SetChartVersion(t.Context(), spec.ID, RegistryIdentityChartVersion); err != nil || reads != before || mustJSON(typeValues()) != want {
		t.Fatalf("same chart must keep registry identity: reads=%d (was %d), identity=%v, err=%v", reads, before, typeValues(), err)
	}
	if err := svc.SetChartVersion(t.Context(), spec.ID, "0.3.6"); err != nil || typeValues() != nil {
		t.Fatalf("new chart with no registry: identity=%v, err=%v", typeValues(), err)
	}
}

// A registry, or a second one, that comes after a cluster on the provider's chart: the row offers the update, and only
// the update that names it writes the hosts, at the same chart.
func TestRegistryIdentityOfferedOnTheSameChart(t *testing.T) {
	api, cfg, spec := newFakeAPI(), testCfg(), testSpec()
	cfg.ChartVersion = RegistryIdentityChartVersion
	svc := NewWithAPI(api, cfg, "svc-1")
	var hosts []string
	var cause error
	reads := 0
	svc.RegistryHosts = func(context.Context) ([]string, error) { reads++; return hosts, cause }
	old := testSpec()
	old.ID, old.Version = "pc-c-old", "1.34.9"
	for _, s := range []ClusterSpec{spec, old} {
		cfg.Defaults.Versions[s.Version] = "pve1=9210"
		if _, err := svc.CreateCluster(t.Context(), s, ClusterSecrets{}); err != nil {
			t.Fatal(err)
		}
	}
	source := func() map[string]any {
		return dig(api.apps["argocd/"+spec.ID], "spec", "source").(map[string]any)
	}
	identity := func() any { return dig(source(), "helm", "valuesObject", "registryIdentity") }
	offered := func() []string {
		t.Helper()
		before := reads
		rows, err := svc.SyncProvider("r1", spec.ProjectID).List(t.Context())
		if err != nil || len(rows) != 2 || reads != before+1 {
			t.Fatalf("sync: %d rows, registry reads=%d (was %d), err=%v", len(rows), reads, before, err)
		}
		var ids []string
		for _, r := range rows {
			if v, said := r.Data["cluster"].(map[string]any)["registry_identity_update"]; said {
				if v != true {
					t.Fatalf("offer = %v", v)
				}
				ids = append(ids, r.ExternalID)
			}
		}
		return ids
	}
	pin := cfg.ChartVersion
	apply := func(registryIdentity bool) {
		t.Helper()
		if err := svc.ApplyPlatformUpdate(t.Context(), spec.ID, &pin, registryIdentity); err != nil {
			t.Fatal(err)
		}
		if got := digStr(source(), "targetRevision"); got != pin {
			t.Fatalf("chart = %s, want %s", got, pin)
		}
	}

	if got := offered(); got != nil {
		t.Fatalf("offered without a registry: %v", got)
	}
	for _, hosts = range [][]string{{"north.example.org"}, {"north.example.org", "south.example.org"}} {
		// The cluster below Kubernetes 1.35 is not offered it: its workers would stay as they are.
		if got := offered(); !slices.Equal(got, []string{spec.ID}) {
			t.Fatalf("offered with %v: %v", hosts, got)
		}
		before := mustJSON(api.apps["argocd/"+spec.ID])
		apply(false)
		if after := mustJSON(api.apps["argocd/"+spec.ID]); after != before {
			t.Fatalf("an update that did not name the registry changed the cluster:\n%s\n%s", before, after)
		}
		apply(true)
		want := mustJSON(map[string]any{"hosts": hosts, "audience": "registry.proxcloud.io", "user": "cluster.svc-1." + spec.ID})
		if got := mustJSON(identity()); got != want {
			t.Fatalf("identity=%s, want %s", got, want)
		}
		if got := offered(); got != nil {
			t.Fatalf("still offered after the update: %v", got)
		}
	}

	// Neither a failed read nor a site without a registry offers anything or takes what the cluster has.
	last := mustJSON(identity())
	cause = errors.New("registry lookup failed")
	if got := offered(); got != nil {
		t.Fatalf("offered after a failed read: %v", got)
	}
	if err := svc.ApplyPlatformUpdate(t.Context(), spec.ID, &pin, true); !errors.Is(err, cause) || mustJSON(identity()) != last {
		t.Fatalf("update after a failed read: identity=%v, err=%v", identity(), err)
	}
	hosts, cause = nil, nil
	apply(true)
	if got := offered(); got != nil || mustJSON(identity()) != last {
		t.Fatalf("without a registry: offered %v, identity=%v", got, identity())
	}
}

func TestRegistryIdentitySourceChartAndControllerImageUpdate(t *testing.T) {
	chart, err := os.ReadFile(filepath.Join(clusterChart, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(chart, &metadata); err != nil {
		t.Fatal(err)
	}

	const oldImage, newImage = "portal.example.org/api:old", "portal.example.org/api:new"
	api, cfg, spec := newFakeAPI(), testCfg(), testSpec()
	cfg.ChartVersion, cfg.LBControllerImage = metadata.Version, newImage
	cfg.Defaults.Versions[spec.Version] = "pve1=9210"
	spec.ID = "pc-c-1"
	spec.Infra.LoadBalancer = &LBController{Image: oldImage, GatewayURL: "https://192.0.2.7:8444"}
	svc := NewWithAPI(api, cfg, "svc-1")
	hosts := []string{"north.example.org"}
	reads := 0
	svc.RegistryHosts = func(context.Context) ([]string, error) { reads++; return hosts, nil }
	if _, err := svc.CreateCluster(t.Context(), spec, ClusterSecrets{}); err != nil || reads != 1 {
		t.Fatalf("create on source chart %s: registry reads=%d, err=%v", metadata.Version, reads, err)
	}
	render := func() string {
		t.Helper()
		values := dig(api.apps["argocd/"+spec.ID], "spec", "source", "helm", "valuesObject")
		out, err := renderCluster(t, mustJSON(values))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := render()
	worker := named(t, renderedObjects(t, before), "KubeadmConfigTemplate", "pc-c-1-workers-pve1-")
	files, _ := dig(worker, "spec", "template", "spec", "files").([]any)
	if len(files) != 2 || !strings.Contains(digStr(files[0].(map[string]any), "content"), hosts[0]) ||
		!strings.Contains(digStr(files[1].(map[string]any), "path"), "/proxcloud-registry") {
		t.Fatalf("source chart %s did not install the configured provider: %v", metadata.Version, files)
	}

	hosts = []string{"south.example.org"}
	if err := svc.SetChartVersion(t.Context(), spec.ID, metadata.Version); err != nil || reads != 1 {
		t.Fatalf("same-version controller update: registry reads=%d, err=%v", reads, err)
	}
	after := render()
	if name := digStr(worker, "metadata", "name"); find(renderedObjects(t, after), "KubeadmConfigTemplate", name) == nil {
		t.Fatalf("controller update replaced worker bootstrap %s", name)
	}
	if strings.Count(before, oldImage) != 1 || strings.Replace(before, oldImage, newImage, 1) != after {
		t.Fatal("controller update did not change exactly one image and nothing else")
	}
}
