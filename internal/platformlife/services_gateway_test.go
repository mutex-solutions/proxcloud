package platformlife

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Exercise the gateway chart in the regular Go chart-render suite as well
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
	args := []string{"--set", "enabled=true", "--set-string", "address=192.0.2.10,tlsSecretName=edge-tls,s3.hostname=s3.example.invalid,s3.adminSources={192.168.50.0/24}",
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
	if err != nil {
		t.Fatalf("render with the store namespaces: %v\n%s", err, out)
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
	if len(objects) != 9 || len(servers) != 6 || servers[0] != "server objectstore objectstore-svc.tenant-store.svc.cluster.local:9000 check" ||
		servers[5] != "server objectstore-internal objectstore-internal-svc.private-store.svc.cluster.local:9000 check" {
		t.Fatalf("unexpected gateway resources or upstream: %d, %v", len(objects), servers)
	}
}

// The chart's schema and defaults accept exactly what storeGatewayValues
// returns (image, address, tlsSecretName, s3 without limits or enabled) and
// the default image is a valid pinned reference. An activation adds enabled.
func TestServicesGatewayPreviewValues(t *testing.T) {
	helm := helmBin(t)
	const chart = "../../deploy/charts/proxcloud-services-gateway"
	raw, err := os.ReadFile(chart + "/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Enabled bool   `yaml:"enabled"`
		Image   string `yaml:"image"`
		S3      struct {
			MaxBodyBytes      int `yaml:"maxBodyBytes"`
			RequestsPerSecond int `yaml:"requestsPerSecond"`
		} `yaml:"s3"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if values.Enabled || !gatewayImagePinned(values.Image) || values.S3.MaxBodyBytes != 64<<20 || values.S3.RequestsPerSecond != 100 {
		t.Fatalf("gateway defaults %+v do not pin a digest image with the preview limits", values)
	}
	image := "registry.invalid/platform/gateway@sha256:" + strings.Repeat("a", 64)
	preview := []string{"--set-string", "image=" + image + ",address=192.0.2.10,tlsSecretName=edge.tls," +
		"s3.hostname=s3.example.invalid,s3.tenantNamespace=store-green,s3.internalNamespace=store-blue,s3.adminSources={192.168.50.0/24}"}
	// What the preview returns renders nothing until activation sets enabled.
	if out, err := exec.Command(helm, append([]string{"template", "platform-edge", chart, "--namespace", "platform-edge"}, preview...)...).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("preview values alone rendered resources: %v\n%s", err, out)
	}
	out, err := exec.Command(helm, append([]string{"template", "platform-edge", chart, "--namespace", "platform-edge",
		"--set", "enabled=true"}, preview...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("preview values with enabled refused: %v\n%s", err, out)
	}
	cfg := ""
	for _, o := range yamlObjects(t, out) {
		if str(o, "kind") == "ConfigMap" {
			cfg = str(o, "data", "haproxy.cfg")
		}
	}
	if !strings.Contains(cfg, "req.hdr_val(content-length) gt 67108864") || !strings.Contains(cfg, "sc_http_req_rate(0) gt 100") {
		t.Fatalf("chart defaults did not fill the preview's request limits:\n%s", cfg)
	}
	// The pinned default image is used when the preview's image is not overridden.
	out, err = exec.Command(helm, "template", "platform-edge", chart, "--namespace", "platform-edge", "--set", "enabled=true",
		"--set-string", "address=192.0.2.10,tlsSecretName=edge.tls,s3.hostname=s3.example.invalid,s3.tenantNamespace=store-green,s3.internalNamespace=store-blue,s3.adminSources={192.168.50.0/24}").CombinedOutput()
	if err != nil || !strings.Contains(string(out), values.Image) {
		t.Fatalf("pinned default image not rendered: %v\n%s", err, out)
	}
}

// The check behind upgradeFrom of services-gateway (docs/ci-release.md, "What a release checks about its BOM pairs").
// From the chart of every previous BOM and of this one to the chart in the tree, with the values a run writes, the
// Deployment changes in its image and the ConfigMap checksum that rolls its pods, and from a chart before 0.3.3 in
// how a pod stops (a preStop sleep and the grace period), and nothing else: the Services with the site's address,
// the certificates and the issuers stay as they are. A BOM that pins the version in the tree changes nothing.
// The run gives the chart no image: each version brings its own, so the pods are replaced by a row of the plan and never
// because the portal was updated.
func TestServicesGatewayMoveChangesOnlyTheConfig(t *testing.T) {
	helm := helmBin(t)
	b, in, ri := storeRunFixture(t), storeRunInstallation(t), storeRenderInput()
	ri.ObjectStore = in.Spec.ObjectStore
	c := *comp(t, b, ClusterWorkload, servicesGateway)
	values, err := gatewayChartValues(b, c, ri)
	if err != nil {
		t.Fatal(err)
	}
	const local = "../../deploy/charts/proxcloud-services-gateway"
	tree, err := os.ReadFile(local + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	boms, err := Previous()
	if err != nil {
		t.Fatal(err)
	}
	cur, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	// The development pin of #1184 is in upgradeFrom but no release kept it.
	v032 := c
	v032.Chart.Version, v032.Chart.Digest = "0.3.2", "sha256:dc13786b8bf35b7b7094a1d37e97a812399a727211dad8ac5d643b1e02e1764f"
	sources := append(slices.Clone(boms), cur, Embedded{BOM: &BOM{Components: []Component{v032}}})
	pods := map[string]string{} // chart version to the pod template, including the configuration checksum
	for _, old := range sources {
		for _, o := range old.Components {
			if o.Name != servicesGateway || pods[o.Chart.Version] != "" {
				continue
			}
			was, is := byKindName(t, helm, pinnedChart(t, o.Chart), c.Name, c.Namespace, values), byKindName(t, helm, local, c.Name, c.Namespace, values)
			config, deployment := "ConfigMap/gateway-"+c.Name, "Deployment/gateway-"+c.Name
			pods[o.Chart.Version] = jsonOf(dig(was[deployment], "spec", "template"))
			want := []string{config, deployment}
			if strings.Contains(string(tree), "\nversion: "+o.Chart.Version+"\n") {
				want = nil
			}
			if diff := differing(was, is); !slices.Equal(diff, want) || len(is) != len(was) {
				t.Fatalf("chart %s to the tree changes %v, want %v (%d and %d objects)", o.Chart.Version, diff, want, len(was), len(is))
			}
			if want == nil {
				continue
			}
			var images []string // of the old chart's containers, then of the tree's
			for _, objs := range []map[string]map[string]any{was, is} {
				a := dig(objs[deployment], "spec", "template", "metadata", "annotations").(map[string]any)
				if len(a) != 1 || a["checksum/config"] == nil {
					t.Fatalf("pod annotations %v", a)
				}
				spec := dig(objs[deployment], "spec", "template", "spec").(map[string]any)
				a["checksum/config"] = ""
				if !versionAtLeast(o.Chart.Version, "0.3.3") {
					delete(spec, "terminationGracePeriodSeconds")
					delete(spec["containers"].([]any)[0].(map[string]any), "lifecycle")
				}
				for _, list := range []string{"initContainers", "containers"} {
					containers, _ := spec[list].([]any)
					for _, c := range containers {
						images = append(images, str(c.(map[string]any), "image"))
						delete(c.(map[string]any), "image")
					}
				}
			}
			wantImages := 2
			if versionAtLeast(o.Chart.Version, "0.5.2") { // Later ones change the configuration, not the image.
				wantImages = 1
			}
			if images = slices.Compact(images); len(images) != wantImages || slices.ContainsFunc(images, func(image string) bool { return !gatewayImagePinned(image) }) {
				t.Fatalf("chart %s to the tree: images %v, want %d distinct pinned images", o.Chart.Version, images, wantImages)
			}
			if !sameJSON(was[deployment], is[deployment]) {
				t.Errorf("chart %s to the tree changes the Deployment in more than its image, checksum/config and, before 0.3.3, how a pod stops", o.Chart.Version)
			}
		}
	}
	for _, target := range sources {
		for _, o := range target.Components {
			if o.Name != servicesGateway {
				continue
			}
			for _, from := range o.UpgradeFrom {
				to := o.Chart.Version
				if pods[from] == "" || pods[to] == "" || rollsGateway(PlanChange{From: from, To: to}) != (pods[from] != pods[to]) {
					t.Errorf("gateway %s to %s: missing chart or planned rollout differs from the published pod templates", from, to)
				}
			}
		}
	}
}

// The chart takes the value a run sends for pagesWithoutCookies from storePagesChart on. The pinned chart before it refuses
// the key, so the settings are refused with a BOM that names one, and a store without the field is never held up.
func TestServicesGatewayPagesWithoutCookies(t *testing.T) {
	helm := helmBin(t)
	b, in, ri := storeRunFixture(t), storeRunInstallation(t), storeRenderInput()
	in.Spec.ObjectStore.PagesWithoutCookies = true
	ri.ObjectStore = in.Spec.ObjectStore
	c := *comp(t, b, ClusterWorkload, servicesGateway)
	values, err := gatewayChartValues(b, c, ri)
	if err != nil {
		t.Fatal(err)
	}
	const local = "../../deploy/charts/proxcloud-services-gateway"
	raw, err := os.ReadFile(local + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil || !versionAtLeast(meta.Version, storePagesChart) {
		t.Fatalf("the chart in the tree is %q, before %s: %v", meta.Version, storePagesChart, err)
	}
	cfg := str(byKindName(t, helm, local, c.Name, c.Namespace, values)["ConfigMap/gateway-"+c.Name], "data", "haproxy.cfg")
	if strings.Count(cfg, "http-response set-header Content-Security-Policy") != 1 {
		t.Fatalf("the header is not in the gateway's config:\n%s", cfg)
	}

	for _, version := range []string{"0.3.3", storePagesChart, ""} { // "": a release before the gateway
		refused := version != storePagesChart
		cur := withCurrentBOM(t, func(b *BOM) {
			if comp(t, b, ClusterWorkload, servicesGateway).Chart.Version = version; version == "" {
				b.Components = slices.DeleteFunc(b.Components, func(c Component) bool { return c.Name == servicesGateway })
			}
		})
		names := "names gateway chart 0.3.3, "
		if version == "" {
			names = "names no gateway chart, "
		}
		ref := refOf(cur)
		for _, installed := range []*BOMRef{nil, &ref} {
			in.Status.BOM, in.Spec.ObjectStore.PagesWithoutCookies = installed, true
			p := in.StorePagesProblems()
			if (len(p) != 0) != refused || refused && (!strings.HasPrefix(p[0], "spec.objectStore.pagesWithoutCookies: ") || !strings.Contains(p[0], names)) {
				t.Errorf("chart %s: %q", version, p)
			}
			in.Spec.ObjectStore.PagesWithoutCookies = false
			if p := in.StorePagesProblems(); p != nil {
				t.Errorf("chart %s, nothing asked for: %q", version, p)
			}
		}
	}
}

func TestS3MeterHeaderGate(t *testing.T) {
	in := storeRunInstallation(t)
	s := in.Spec.ObjectStore
	for _, ver := range []string{"0.5.3", "0.5.4"} {
		cur := withCurrentBOM(t, func(b *BOM) { comp(t, b, ClusterWorkload, servicesGateway).Chart.Version = ver })
		ref := refOf(cur)
		in.Status.BOM = &ref
		for _, on := range []bool{false, true} {
			s.MeterEventHeader = on
			v := storeGatewayS3Values(s, storeGatewayRoute{}, nil)
			if _, present := v["meterEventHeader"]; present != on {
				t.Fatal("header value presence", v)
			}
			if refused := len(in.StoreMeterHeaderProblems()) != 0; refused != (on && ver == "0.5.3") {
				t.Fatalf("version %s on=%t refusal=%t", ver, on, refused)
			}
			other := s.clone()
			other.MeterEventHeader = !on
			if !s.sameStores(other) {
				t.Fatal("header opt-in must not change store identity")
			}
		}
	}
}

func TestS3MeterHeaderTenantOnly(t *testing.T) {
	helm := helmBin(t)
	b, in, ri := storeRunFixture(t), storeRunInstallation(t), storeRenderInput()
	ri.ObjectStore = in.Spec.ObjectStore
	c := *comp(t, b, ClusterWorkload, servicesGateway)
	for _, on := range []bool{false, true} {
		ri.ObjectStore.MeterEventHeader = on
		values, err := gatewayChartValues(b, c, ri)
		if err != nil {
			t.Fatal(err)
		}
		cfg := str(byKindName(t, helm, "../../deploy/charts/proxcloud-services-gateway", c.Name, c.Namespace, values)["ConfigMap/gateway-"+c.Name], "data", "haproxy.cfg")
		tenant, others, _ := strings.Cut(cfg, "backend tenant_s3")
		name := "X-ProxCloud-S3-Event-Id"
		if strings.Contains(others, name) || strings.Contains(tenant, "http-after-response del-header "+name) != on || strings.Contains(tenant, "http-after-response set-header "+name+" %[var(txn.meter_id)] if { var(txn.meter_id) -m found } { status 200:299 }") != on {
			t.Fatalf("invalid header config (on=%t)", on)
		}
	}
}

// A gateway move is a row of the plan only where object storage runs, and the row says what the move cuts.
func TestServicesGatewayMoveInThePlan(t *testing.T) {
	old, ok := Lookup(previousSHA256["0.16.1"])
	if !ok {
		t.Fatal("this build does not embed the 0.16.1 BOM")
	}
	cur := copyBOM(embedded(t))
	c := comp(t, cur, ClusterWorkload, servicesGateway)
	if c.Chart.Version != "0.5.5" || !slices.Equal(c.UpgradeFrom, []string{"0.3.1", "0.3.2", "0.3.3", "0.4.0", "0.4.2", "0.5.1", "0.5.2", "0.5.4"}) {
		t.Fatalf("the BOM pins gateway chart %s, upgradeFrom %v", c.Chart.Version, c.UpgradeFrom)
	}
	row := func(in *Installation) *PlanChange {
		for _, r := range in.featureRows(Classify(old.BOM, cur), cur) {
			if r.Name == servicesGateway {
				return &r
			}
		}
		return nil
	}
	if r := row(validInstallation(t)); r != nil {
		t.Errorf("a row for a gateway that does not run: %+v", r)
	}
	in := storeRunInstallation(t)
	if r := row(in); r != nil {
		t.Errorf("a row for a gateway that this apply is the first to install: %+v", r)
	}
	storesInstalled(in)
	if r := row(in); r == nil || r.Class != ClassChart || r.Blocking != "" || !strings.Contains(r.Impact, "30 seconds") || !strings.Contains(r.Impact, "new requests can fail") {
		t.Errorf("the move with object storage: %+v", r)
	}
	c.UpgradeFrom = nil
	if r := row(validInstallation(t)); r == nil || r.Blocking == "" {
		t.Errorf("a move the release did not check is not refused: %+v", r)
	}
}

// A platform on the BOM of 0.20.0-rc.1 moves to a release with this build's pins. Only one with object storage has the
// gateway's row, and row and effects both say that the two pods are replaced one after the other.
func TestServicesGatewayMoveFromTheLastCandidate(t *testing.T) {
	cur := Embedded{SHA256: "this-release", BOM: copyBOM(embedded(t))}
	cur.Release = "0.20.0-rc.2"
	overrideCurrent(t, cur)
	for _, stores := range []bool{false, true} {
		in := validInstallation(t)
		if stores {
			in = storeRunInstallation(t)
			storesInstalled(in)
		}
		in.Status.BOM = &BOMRef{Release: "0.20.0-rc.1", SHA256: previousSHA256["0.20.0-rc.1"]}
		_, up, err := move(in, cur.SHA256)
		if err != nil || !up.Allowed || hasMachines(up.Changes) {
			t.Fatalf("object storage %t: %+v, %v", stores, up, err)
		}
		i := slices.IndexFunc(up.Changes, func(c PlanChange) bool { return c.Name == servicesGateway })
		e := slices.IndexFunc(up.Effects, func(e Effect) bool { return e.Service == "Object storage" })
		if (i >= 0) != stores || (e >= 0) != stores {
			t.Fatalf("object storage %t: row %d, effect %d", stores, i, e)
		}
		if !stores {
			continue
		}
		const roll = "replaced one after the other"
		if row := up.Changes[i]; row.From != "0.5.4" || row.To != "0.5.5" || row.Class != ClassChart || !strings.Contains(row.Impact, roll) || !strings.Contains(row.Impact, "295 seconds") {
			t.Errorf("%+v", row)
		}
		if got := up.Effects[e]; !got.Interrupts || !strings.Contains(got.What, roll) {
			t.Errorf("%+v", got)
		}
	}
}

// A run that continues to 0.18.0 still takes storePagesChart: from 0.3.3 it renders the same, so the plan keeps the
// version row and announces no gateway interruption. From the versions before it the pods are replaced.
func TestServicesGatewayMoveThatRendersTheSame(t *testing.T) {
	kept, ok := Lookup(previousSHA256["0.18.0"])
	if !ok {
		t.Fatal("this build does not embed the 0.18.0 BOM")
	}
	old, cur, in := copyBOM(kept.BOM), kept.BOM, storeRunInstallation(t)
	storesInstalled(in)
	c := comp(t, cur, ClusterWorkload, servicesGateway)
	if c.Chart.Version != storePagesChart || !slices.Equal(c.UpgradeFrom, []string{"0.3.1", "0.3.2", "0.3.3"}) {
		t.Fatalf("the BOM pins gateway chart %s, upgradeFrom %v", c.Chart.Version, c.UpgradeFrom)
	}
	for _, from := range c.UpgradeFrom {
		comp(t, old, ClusterWorkload, servicesGateway).Chart = Chart{Repo: c.Chart.Repo, Name: c.Chart.Name, Version: from, Digest: "sha256:" + strings.Repeat("f", 64)}
		rows, rolls := in.featureRows(Classify(old, cur), cur), from != "0.3.3"
		if len(rows) != 1 || rows[0].From != from || rows[0].To != storePagesChart || rows[0].Class != ClassChart || rows[0].Blocking != "" ||
			strings.Contains(rows[0].Impact, "30 seconds") != rolls || strings.Contains(rows[0].Impact, "no pod is replaced") == rolls {
			t.Errorf("from %s: %+v", from, rows)
		}
		if e := in.effects(rows); slices.ContainsFunc(e, func(e Effect) bool { return e.Service == "Object storage" && e.Interrupts }) != rolls {
			t.Errorf("from %s customers are told: %+v", from, e)
		}
	}
}
