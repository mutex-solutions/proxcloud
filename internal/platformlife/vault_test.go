package platformlife

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The product BOM stays untouched. Simulate a future digest-pinned chart to
// exercise the existing application renderer and the local chart together.
func vaultBOM(t *testing.T) *BOM {
	t.Helper()
	b := embedded(t)
	b.Components = append(b.Components, Component{
		Name: FeatureVault, Feature: FeatureVault, Namespace: FeatureVault, Cluster: ClusterWorkload, Wave: 4,
		Install: InstallApplication, Group: GroupSystem, Stateful: true,
		Chart: Chart{Repo: ownRepo + "charts", Name: vaultChart, Version: "0.1.0", Digest: "sha256:" + strings.Repeat("1", 64)},
	})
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
		if off.Feature(FeatureVault) != nil || !reflect.DeepEqual(off, embedded(t).For(spec)) {
			t.Fatal("Vault changed the installed BOM")
		}
	}
	selected := b.forFeatures(FeatureObjectStore, FeatureVault)
	if delta := selected.optionalMiB(GroupSystem) - b.forFeatures(FeatureObjectStore).optionalMiB(GroupSystem); delta != 1280 {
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
