package platformlife

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const vaultChart051Digest = "sha256:1be41c85cb390c315f68f617f0eca0e8541111c1a1bb98021c5f1139f4d15d11"

// vaultBOM is this build's BOM, which pins the Vault chart.
func vaultBOM(t *testing.T) *BOM {
	t.Helper()
	b := embedded(t)
	if c := b.Feature(FeatureVault); c == nil || c.Chart.Version != "0.5.2" || !slices.Equal(c.UpgradeFrom, []string{"0.5.0", "0.5.1"}) {
		t.Fatalf("the Vault component: %+v", c)
	}
	return b
}

// withoutVault is this build's BOM as a release before Vault would have it.
func withoutVault(t *testing.T) *BOM {
	t.Helper()
	b := copyBOM(embedded(t))
	b.Components = slices.DeleteFunc(b.Components, func(c Component) bool { return c.Name == FeatureVault })
	return b
}

func vaultInput(t *testing.T) RenderInput {
	t.Helper()
	in := storeRenderInput()
	in.ObjectStore = storeRunInstallation(t).Spec.ObjectStore
	in.Vault = &RenderVault{Host: "vault.az1.example.invalid", Address: "10.200.200.209", SealID: "generation-1", SizeGiB: 16, PortalSources: []string{"192.168.50.13/32"}}
	return in
}

func TestVaultBOMFailClosed(t *testing.T) {
	b := vaultBOM(t)
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Component){
		"no feature": func(c *Component) { c.Feature = "" }, "other name": func(c *Component) { c.Name = "other" },
		"shared namespace": func(c *Component) { c.Namespace = "default" }, "wrong chart": func(c *Component) { c.Chart.Name = "other" },
		"untrusted repo": func(c *Component) { c.Chart.Repo = mirrorRepo }, "pending": func(c *Component) { c.Chart.Digest = pendingDigest },
		"early": func(c *Component) { c.Wave = 3 }, "stateless": func(c *Component) { c.Stateful = false },
		"other group": func(c *Component) { c.Group = GroupDBaaS }, "seed": func(c *Component) { c.Cluster = ClusterSeed },
		"static values": func(c *Component) { c.Values = map[string]any{"enabled": true} },
	} {
		t.Run(name, func(t *testing.T) {
			test := copyBOM(b)
			mutate(test.Feature(FeatureVault))
			if test.Validate() == nil {
				t.Error("unchecked vault component")
			}
		})
	}
	occupied := embedded(t)
	comp(t, occupied, ClusterWorkload, "cert-manager").Namespace = FeatureVault
	if occupied.Validate() == nil {
		t.Error("accepted a foreign vault namespace owner")
	}
	if b.forFeatures(FeatureVault).Validate() == nil {
		t.Error("accepted vault without gateway and stores")
	}
}

func TestVaultApplicationPreview(t *testing.T) {
	b := vaultBOM(t)
	in := vaultInput(t)
	for _, spec := range []Spec{{}, {ObjectStore: in.ObjectStore}} {
		off := b.For(spec)
		if off.Feature(FeatureVault) != nil || !reflect.DeepEqual(off, withoutVault(t).For(spec)) {
			t.Fatal("Vault changed the installed BOM")
		}
	}
	selected := b.forFeatures(FeatureObjectStore, FeatureVault)
	if delta := selected.optionalMiB(GroupSystem, nil) - b.forFeatures(FeatureObjectStore).optionalMiB(GroupSystem, nil); delta != 1280 {
		t.Fatalf("wrong system memory delta: %d", delta)
	}
	for _, bootstrap := range []bool{false, true} {
		in.Vault.Bootstrap = bootstrap
		apps, err := Applications(selected, in)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(apps, func(app map[string]any) bool { return str(app, "spec", "source", "chart") == vaultChart })
		if index < 0 {
			t.Fatal("missing private preview")
		}
		app := apps[index]
		if dig(app, "spec", "syncPolicy", "automated", "prune") != false || str(app, "spec", "destination", "namespace") != "vault" {
			t.Fatal("missing namespace or retention")
		}
		values := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
		if len(values) != 9 || values["privateHost"] != in.Vault.Host || values["address"] != in.Vault.Address || values["bootstrap"] != bootstrap {
			t.Fatal("unexpected private chart settings")
		}
		objects := helmChart(t, helmBin(t), "vault", vaultChart, "vault", values)
		if len(objects) != 8 {
			t.Fatal("incomplete render")
		}
		for _, o := range objects {
			if str(o, "kind") == "Secret" || str(o, "metadata", "namespace") != "vault" {
				t.Fatal("secret or namespace escaped render")
			}
		}
	}
	if _, err := in.Vault.PrivateClient(nil, nil, nil); err == nil {
		t.Fatal("accepted missing private TLS material")
	}
}

// Both moves replace only the optional public edge automatically. Only 0.5.0
// also changes the voter templates, and those take effect on a manual restart.
func TestVaultChartMoveRenders(t *testing.T) {
	helm := helmBin(t)
	b := vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault)
	c := *b.Feature(FeatureVault)
	charts := map[string]Chart{
		"0.5.1": {Name: c.Chart.Name, Repo: c.Chart.Repo, Version: "0.5.1", Digest: vaultChart051Digest},
	}
	for _, old := range must(Previous()) {
		if o := old.Feature(FeatureVault); o != nil {
			charts[o.Chart.Version] = o.Chart
		}
	}
	one, three := vaultInput(t), vaultInput(t)
	one.Vault.Native, three.Vault.Native = vaultNativeSpecFixture(), vaultNativeSpecFixture()
	g := &three.Cluster.NodeGroups[0]
	g.Nodes, g.Count = []string{"pve1", "pve2", "pve3"}, 3
	three.Vault.Replicas, three.Vault.HAStage = 3, vaultStageThree
	for _, from := range c.UpgradeFrom {
		old, ok := charts[from]
		if !ok {
			t.Fatalf("no kept BOM pins Vault chart %s", from)
		}
		for voters, in := range map[int]RenderInput{1: one, 3: three} {
			values, err := vaultChartValues(b, c, in)
			if err != nil {
				t.Fatal(err)
			}
			was, is := byKindName(t, helm, pinnedChart(t, old), c.Name, c.Namespace, values), byKindName(t, helm, pinnedChart(t, c.Chart), c.Name, c.Namespace, values)
			recorded, _ := nativeFixture(t)
			recorded.Spec.Vault.Host, recorded.Status.Vault.Workload.Host = in.Vault.Host, in.Vault.Host
			edge := "bao-" + in.ID + "-native"
			for version, objects := range map[string]map[string]map[string]any{from: was, c.Chart.Version: is} {
				recorded.Status.Components[0].Version = version
				cfg, ok := nativeConfig(recorded)
				name := nativeConfigName(edge, cfg)
				cm := objects["ConfigMap/"+name]
				if !ok || str(cm, "data", "haproxy.cfg") != cfg || cm["immutable"] != true ||
					!strings.Contains(cfg, "maxconn 256") || strings.Contains(cfg, "reject if { sc_conn_cur(0) gt 64 }") != (version == c.Chart.Version) {
					t.Fatalf("wrong workload edge configuration for chart %s", version)
				}
				volumes, _ := podSpec(objects["Deployment/"+edge])["volumes"].([]any)
				i := slices.IndexFunc(volumes, func(v any) bool { return dig(v, "name") == "config" })
				if i < 0 || dig(volumes[i], "configMap", "name") != name {
					t.Fatalf("workload edge of chart %s does not mount its new configuration", version)
				}
				// Account for the replaced immutable ConfigMap and the single mount changed by it.
				delete(objects, "ConfigMap/"+name)
				delete(volumes[i].(map[string]any), "configMap")
			}
			sets := 0
			for _, name := range differing(was, is) {
				switch {
				case strings.HasPrefix(name, "StatefulSet/"):
					sets++
					if str(is[name], "spec", "updateStrategy", "type") != "OnDelete" {
						t.Errorf("%s restarts by itself", name)
					}
					for _, o := range []map[string]any{was[name], is[name]} {
						dig(o, "spec", "template", "metadata", "annotations").(map[string]any)["checksum/config"] = ""
					}
					if !sameJSON(was[name], is[name]) {
						t.Errorf("%s to %s, %s changes in more than the checksum of its configuration", from, c.Chart.Version, name)
					}
				case from == "0.5.0" && strings.HasPrefix(name, "ConfigMap/") && dig(is[name], "data", "server.json") != nil:
				default:
					t.Errorf("%s to %s with %d voters changes %s", from, c.Chart.Version, voters, name)
				}
			}
			wantSets := 0
			if from == "0.5.0" {
				wantSets = voters
			}
			if sets != wantSets || len(was) != len(is) {
				t.Errorf("%s to %s: %d voters change, want %d (%d and %d objects)", from, c.Chart.Version, sets, wantSets, len(was), len(is))
			}
		}
	}
}

// A platform on the BOM of 0.20.0-rc.1 moves to a release with this build's pins. Only one with a Vault has its row, which
// says how its voters get the chart.
func TestVaultMoveFromTheLastCandidate(t *testing.T) {
	cur := Embedded{SHA256: "this-release", BOM: copyBOM(embedded(t))}
	cur.Release = "0.20.0-rc.2"
	overrideCurrent(t, cur)
	for _, tc := range []struct {
		voters         int
		impact, effect string
	}{
		{},
		{1, "until its pod is deleted by hand", "about a minute"},
		{3, "Restart the voters", "one at a time"},
	} {
		in := vaultSpecFixture(t)
		in.Status.BOM = &BOMRef{Release: "0.20.0-rc.1", SHA256: previousSHA256["0.20.0-rc.1"]}
		in.Status.Vault = &VaultStatus{}
		if in.Spec.Vault.Replicas = tc.voters; tc.voters == 0 { // asked for in the settings, and never installed
			in.Status.Vault = nil
		}
		_, up, err := move(in, cur.SHA256)
		if err != nil || !up.Allowed || hasMachines(up.Changes) || up.Confirm != "upgrade "+in.Name+" to 0.20.0-rc.2" {
			t.Fatalf("%d voters: %+v, %v", tc.voters, up, err)
		}
		var rows []string
		for _, c := range up.Changes {
			rows = append(rows, c.Name)
		}
		want := []string{"release", "tenantCharts.database", "capi", "capi-tenant", "platform"}
		i := slices.IndexFunc(up.Effects, func(e Effect) bool { return e.Service == "Vault" })
		if tc.voters == 0 {
			if !slices.Equal(rows, want) || i >= 0 {
				t.Errorf("without Vault: rows %q, effects %+v", rows, up.Effects)
			}
			continue
		}
		if !slices.Equal(rows, append(want, FeatureVault)) || i < 0 {
			t.Fatalf("%d voters: rows %q, effects %+v", tc.voters, rows, up.Effects)
		}
		if row := up.Changes[len(want)]; row.From != "0.5.0" || row.To != "0.5.2" || row.Class != ClassChart || !strings.Contains(row.Impact, tc.impact) {
			t.Errorf("%d voters: %+v", tc.voters, row)
		}
		if e := up.Effects[i]; !e.Interrupts || !strings.Contains(e.What, tc.effect) {
			t.Errorf("%d voters: %+v", tc.voters, e)
		}
	}
}

func TestVaultMoveFrom051(t *testing.T) {
	to := vaultBOM(t)
	from := copyBOM(to)
	chart := &from.Feature(FeatureVault).Chart
	chart.Version, chart.Digest = "0.5.1", vaultChart051Digest
	in, _ := nativeFixture(t)
	for _, enrolled := range []bool{true, false} {
		if !enrolled {
			in.Status.Vault.Native = VaultNativeRecord{}
		}
		rows := in.featureRows(Classify(from, to), to)
		if len(rows) != 1 || rows[0].Class != ClassChart || rows[0].Blocking != "" ||
			!strings.Contains(rows[0].Impact, "The voters and private edge do not restart") || strings.Contains(rows[0].Impact, "new bundle") != enrolled {
			t.Fatalf("enrolled edge %t: unexpected plan %+v", enrolled, rows)
		}
		if i := slices.IndexFunc(in.effects(rows), func(e Effect) bool { return e.Service == "Vault" && e.Interrupts == enrolled }); i < 0 {
			t.Errorf("enrolled edge %t: unexpected effects %+v", enrolled, in.effects(rows))
		}
	}
}

func TestVaultPreviewRefusals(t *testing.T) {
	b := vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault)
	for name, mutate := range map[string]func(*RenderInput){
		"off": func(in *RenderInput) { in.Vault = nil }, "store off": func(in *RenderInput) { in.ObjectStore = nil },
		"empty internal":   func(in *RenderInput) { in.ObjectStore.InternalCapacityGiB = 0 },
		"bad installed ID": func(in *RenderInput) { in.ID = "../other" }, "missing generation": func(in *RenderInput) { in.Vault.SealID = "" },
		"URL not host": func(in *RenderInput) { in.Vault.Host = "https://vault.test" }, "not a network": func(in *RenderInput) { in.NetworkPrefix = "::/0" },
		"unavailable address": func(in *RenderInput) { in.Vault.Address = "192.0.2.2" }, "shared IP": func(in *RenderInput) { in.Vault.Address = in.ObjectStore.GatewayIP },
		"shared host": func(in *RenderInput) { in.Vault.Host = in.ObjectStore.Host }, "registry IP": func(in *RenderInput) {
			in.Registry = &RenderRegistry{RegistryStatus: RegistryStatus{Address: in.Vault.Address}}
		},
		"admin subnet": func(in *RenderInput) { in.Vault.PortalSources = in.SeedAPISources }, "missing source": func(in *RenderInput) { in.Vault.PortalSources = nil },
		"outside fence": func(in *RenderInput) { in.Vault.PortalSources = []string{"192.168.1.25/32"} },
		"no room":       func(in *RenderInput) { in.Cluster.NodeGroups[0].MemoryMiB = 1024 },
	} {
		t.Run(name, func(t *testing.T) {
			in := vaultInput(t)
			mutate(&in)
			if _, err := componentPart(b, *b.Feature(FeatureVault), in); err == nil {
				t.Fatal("unsafe preview accepted")
			}
		})
	}
}

func vaultNativeSpecFixture() *VaultNativeSpec {
	return &VaultNativeSpec{
		PublicAddress: "10.200.200.212", PortalAddress: "192.0.2.25", PortalHost: "portal.example.invalid",
		PublicCertificateSecret: "vault-public-cert", EdgeClientTrustSecret: "vault-edge-trust", TLSSecret: "vault-edge-tls-1",
	}
}

func TestVaultNativeApplication(t *testing.T) {
	b := vaultBOM(t).forFeatures(FeatureObjectStore, FeatureVault)
	in := vaultInput(t)
	in.Vault.Native = vaultNativeSpecFixture()
	if got := b.optionalMiB(GroupSystem, in.Vault.Native) - b.optionalMiB(GroupSystem, nil); got != 128 {
		t.Fatalf("wrong native placement reserve: %d MiB", got)
	}
	for _, tc := range []struct {
		name       string
		mutate     func(*RenderInput)
		wantNative bool
	}{
		{"one voter", func(*RenderInput) {}, true},
		{"browser console", func(in *RenderInput) { in.Vault.UI = true }, true},
		{"bootstrap", func(in *RenderInput) { in.Vault.Bootstrap = true }, false},
		{"store VIP", func(in *RenderInput) { in.Vault.Native.PublicAddress = in.ObjectStore.GatewayIP }, false},
		{"portal VIP reused", func(in *RenderInput) { in.Vault.Native.PortalAddress = in.Vault.Native.PublicAddress }, false},
		{"outside pool", func(in *RenderInput) { in.Vault.Native.PublicAddress = "192.0.2.80" }, false},
		{"no TLS Secret", func(in *RenderInput) { in.Vault.Native.TLSSecret = "" }, false},
		{"no edge trust", func(in *RenderInput) { in.Vault.Native.EdgeClientTrustSecret = "" }, false},
		{"no room", func(in *RenderInput) { in.Cluster.NodeGroups[0].MemoryMiB = 1407 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := vaultInput(t)
			in.Vault.Native, in.Vault.SignInOrigin = vaultNativeSpecFixture(), "https://id.example.invalid:8443"
			tc.mutate(&in)
			values, err := vaultChartValues(b, *b.Feature(FeatureVault), in)
			if (err == nil) != tc.wantNative {
				t.Fatalf("unexpected render result: %v", err)
			}
			if !tc.wantNative {
				return
			}
			n := in.Vault.Native
			want := map[string]any{"enabled": true, "publicAddress": n.PublicAddress, "portalAddress": n.PortalAddress, "portalHost": n.PortalHost, "tlsSecret": n.TLSSecret, "signInOrigin": "https://id.example.invalid:8443"}
			if !reflect.DeepEqual(values["native"], want) {
				t.Fatalf("unexpected native chart values: %v", values["native"])
			}
			recorded, _ := nativeFixture(t)
			recorded.Spec.Vault.Host, recorded.Status.Vault.Workload.Host = in.Vault.Host, in.Vault.Host
			recorded.Status.Vault.Native.UI = in.Vault.UI
			liveConfig, ok := nativeConfig(recorded)
			if !ok || !strings.HasSuffix(liveConfig, "\n") || strings.HasSuffix(liveConfig, "\n\n") {
				t.Fatal("live verification must expect a single trailing newline")
			}
			if (values["ui"] != nil) != in.Vault.UI || strings.Contains(liveConfig, "str(ui)") != in.Vault.UI {
				t.Fatal("the browser console is not where it was asked for")
			}
			objects := helmChart(t, helmBin(t), "vault", vaultChart, "vault", values)
			name := "bao-" + in.ID + "-native"
			var services, configs int
			for _, o := range objects {
				switch {
				case str(o, "kind") == "Service" && str(o, "metadata", "name") == name:
					services++
					if got := str(o, "metadata", "annotations", "metallb.io/loadBalancerIPs"); got != n.PublicAddress {
						t.Fatalf("native VIP = %q", got)
					}
				case str(o, "kind") == "ConfigMap" && strings.HasPrefix(str(o, "metadata", "name"), name+"-"):
					configs++
					if str(o, "data", "haproxy.cfg") != liveConfig || str(o, "metadata", "name") != nativeConfigName(name, liveConfig) {
						t.Fatal("rendered ConfigMap and live verification disagree")
					}
				}
			}
			if services != 1 || configs != 1 {
				t.Fatalf("expected one native Service and ConfigMap, got %d and %d", services, configs)
			}
		})
	}
}

func TestVaultSignIn(t *testing.T) {
	for issuer, want := range map[string]string{
		"https://id.example.org/realms/customers": "https://id.example.org", "https://id.example.org:8443/realms/customers": "https://id.example.org:8443", "https://192.0.2.8/realms/x": "https://192.0.2.8",
		"http://id.example.org/realms/customers": "", "https://*.example.org/realms/x": "", "https://user@id.example.org/realms/x": "", "https://id.example.org/?x=1": "", "https://[2001:db8::1]/realms/x": "", "": "",
	} {
		s, origin, err := VaultSignIn(issuer, "secret", "")
		if origin != want || (err == nil) != (want != "") || err == nil && (s.Issuer != issuer || s.ClientSecret != "secret") {
			t.Errorf("%q: %q %v", issuer, origin, err)
		}
	}
	cert, key := rc2Certificate(t, "id.example.org", time.Now())
	if s, _, err := VaultSignIn("https://id.example.org", "secret", cert); err != nil || s.CA != cert {
		t.Error("CA refused", err)
	}
	if _, _, err := VaultSignIn("https://id.example.org", "secret", cert+key); err == nil {
		t.Error("a private key would reach the voters")
	}
}
