package platformlife

import (
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestInstallationLocationProblems(t *testing.T) {
	type doc = map[string]any
	pool := func(r string, exclude ...string) doc {
		return doc{"publicNetworks": []any{doc{"id": "wan", "cidr": "203.0.113.0/24", "ranges": []any{r}, "exclude": anyList(exclude)}}}
	}
	for _, tc := range []struct {
		name string
		peer Spec
		row  doc
		want string
	}{
		{"installation", Spec{}, nil, "installation name"},
		{"cluster", Spec{Clusters: []ClusterSpec{{Name: "east-cluster"}}}, nil, "cluster name"},
		{"S3", Spec{ObjectStore: &ObjectStoreSpec{Enabled: true, Host: "s3.east.test"}}, nil, "spec.objectStore.host"},
		{"registry", Spec{Registry: &RegistrySpec{Enabled: true, Host: "images.east.test"}}, nil, "spec.registry.host"},
		{"function domain", Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Domain: "apps.east.test", Functions: &SandboxFunctions{Enabled: true}}}, nil, "spec.sandbox.domain"},
		{"host across kinds", Spec{Registry: &RegistrySpec{Enabled: true, Host: "s3.east.test"}}, nil, "spec.objectStore.host"},
		{"disabled", Spec{Registry: &RegistrySpec{Host: "s3.east.test"}, Sandbox: &SandboxSpec{Placement: SandboxOff, Domain: "apps.east.test"}}, nil, ""},
		{"prefix", Spec{Network: Network{Prefix: "192.0.2.128/25"}}, nil, "platform network"},
		{"service endpoint", Spec{Clusters: []ClusterSpec{{Name: "west", MetalLBRange: "192.0.2.70-192.0.2.85"}}}, nil, "service range"},
		{"shared caller", Spec{Seed: SeedSpec{APISources: []string{"198.51.100.0/24"}}}, nil, ""},
		{"tenant pools", Spec{}, doc{"network": doc{"cidrPool": "10.11.2.0/24"}}, "tenant range"},
		{"tenant vs platform", Spec{}, doc{"network": doc{"cidrPool": "192.0.2.0/24"}}, "platform network"},
		{"public pools", Spec{}, doc{"network": pool("203.0.113.20-203.0.113.25")}, "public range"},
		{"public exclusion", Spec{}, doc{"network": pool("203.0.113.20-203.0.113.25", "203.0.113.20")}, ""},
		{"adjacent public", Spec{}, doc{"network": pool("203.0.113.21-203.0.113.30")}, ""},
		{"installer subnet", Spec{}, doc{"installerNetwork": doc{"platformPrefix": "192.0.2.0/23", "platformCidrs": []any{"192.0.3.10/32"}}}, "platform network"},
		{"installer nodes", Spec{}, doc{"installerNetwork": doc{"platformCidrs": []any{"192.0.2.10/32"}}}, "overlaps the platform network"},
		{"installer missing prefix", Spec{}, doc{"installerNetwork": doc{"platformCidrs": []any{"192.0.3.10/32"}, "loadBalancers": []any{"192.0.3.50-192.0.3.60"}}}, "stage 60"},
		{"installer refreshed", Spec{}, doc{"installerNetwork": doc{"platformPrefix": "192.0.3.0/24", "platformCidrs": []any{"192.0.3.10/32"}}}, ""},
		{"installer all in one", Spec{}, doc{"installerNetwork": doc{"platformCidrs": []any{}, "loadBalancers": []any{}, "ingress": "192.0.3.5"}}, ""},
		{"installer portal", Spec{}, doc{"installerNetwork": doc{"platformPrefix": "198.51.100.0/24", "ingress": "192.0.2.15"}}, "service range"},
		{"installer portal VIP", Spec{}, doc{"installerNetwork": doc{"ingress": "192.0.3.5", "ingressAddresses": []any{"192.0.3.5", "192.0.2.60"}}}, "the service range overlaps the service range"},
		{"installer entry", Spec{}, doc{"installerNetwork": doc{"sandboxIngress": "203.0.113.15"}}, "public range"},
		{"installer cluster", Spec{Clusters: []ClusterSpec{{Name: "west"}}}, doc{"installerNetwork": doc{"platformCidrs": []any{"198.51.100.10/32"}}}, "cluster name"},
		{"installer services", Spec{}, doc{"installerNetwork": doc{"loadBalancers": []any{"203.0.113.20-203.0.113.40"}}}, "public range"},
		{"installer sandbox", Spec{}, doc{"sandbox": doc{"pool": "workers", "nodes": []any{"192.0.2.20-192.0.2.25"}}}, "platform network"},
		{"same template different clusters", Spec{PVEAPIURL: "https://west.test", NodeImage: NodeImage{Mode: ImageTemplates, Templates: map[string]int{"node": 901}}}, nil, ""},
		{"shared template", Spec{PVEAPIURL: "https://east.test/api2/json", NodeImage: NodeImage{Mode: ImageTemplates, Templates: map[string]int{"node": 901}}}, nil, "template"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Installation{Name: "east", ServiceID: "a", Spec: Spec{
				Network: Network{Prefix: "192.0.2.0/24"}, Seed: SeedSpec{APISources: []string{"198.51.100.0/24"}},
				Clusters:    []ClusterSpec{{Name: "east-cluster", MetalLBRange: "192.0.2.50-192.0.2.70"}},
				ObjectStore: &ObjectStoreSpec{Enabled: true, Host: "s3.east.test"}, Registry: &RegistrySpec{Enabled: true, Host: "images.east.test"},
				Sandbox:   &SandboxSpec{Placement: SandboxShared, Domain: "apps.east.test"},
				PVEAPIURL: "https://east.test", NodeImage: NodeImage{Mode: ImageTemplates, Templates: map[string]int{"node": 901}},
			}}
			west := Installation{ID: "pi-peer", ServiceID: "b", Name: "west", Spec: tc.peer}
			if tc.name == "installation" {
				west.Name = in.Name
			}
			if tc.name == "installer cluster" {
				in.Spec.Clusters[0].Name = "pc-services"
			}
			net := pool("203.0.113.10-203.0.113.20")
			net["cidrPool"] = "10.11.0.0/16"
			if tc.row == nil {
				tc.row = doc{}
			}
			tc.row["provider"] = "proxmox"
			providers := []externalservice.ExternalService{{ID: "a", Name: "East", Config: doc{"provider": "proxmox", "network": net}}, {ID: "b", Name: "West", Config: tc.row}}
			all := []Installation{west}
			problems := strings.Join(in.LocationProblems(nil, all, providers), "; ")
			if tc.want == "" && problems != "" || tc.want != "" && (!strings.Contains(problems, tc.want) || !strings.Contains(problems, "West")) {
				t.Errorf("got %q, want %q", problems, tc.want)
			}
			if got := in.LocationProblems(&in, all, providers); len(got) != 0 {
				t.Errorf("old conflict blocks an upgrade: %v", got)
			}
		})
	}
}

func TestInstallationNewConflictOnly(t *testing.T) {
	west := Installation{Name: "west", ServiceID: "b", Spec: Spec{Network: Network{Prefix: "192.0.2.0/24"},
		Sandbox: &SandboxSpec{Placement: SandboxShared, Domain: "apps.test"}}}
	old := Installation{Name: "east", ServiceID: "a", Spec: Spec{Network: Network{Prefix: "192.0.2.0/25"},
		Sandbox: &SandboxSpec{Placement: SandboxShared, Domain: "apps.test"}}}
	legacy := []externalservice.ExternalService{{ID: "c", Name: "Legacy", Config: map[string]any{
		"provider": "proxmox", "installerNetwork": map[string]any{"platformCidrs": []string{"192.0.3.10/32"}},
	}}}
	next := old
	next.Spec.Network.Prefix = "192.0.2.64/26"
	if got := next.LocationProblems(&old, []Installation{west}, legacy); len(got) != 0 {
		t.Fatalf("smaller overlap: %v", got)
	}
	next.Spec.Network.Prefix = "192.0.2.0/24"
	if got := next.LocationProblems(&old, nil, legacy); len(got) != 1 || !strings.Contains(got[0], "stage 60") {
		t.Fatalf("new addresses need the legacy site's full prefix: %v", got)
	}
	next.Spec.Registry = &RegistrySpec{Enabled: true, Host: "apps.test"}
	if got := next.LocationProblems(&old, []Installation{west}, nil); len(got) != 2 || !strings.Contains(strings.Join(got, " "), "spec.registry.host") {
		t.Fatalf("want wider range and newly enabled registry, not unchanged domain: %v", got)
	}
}

// A registry that a Remove left to the operator keeps the marker and is not the installation's (OwnsProvider): its host
// cannot be asked for again, under whatever name the row has since. A save that leaves the host alone passes, as with any
// conflict that is stored already, and so does the installation's own row.
func TestInstallationKeptRegistryHost(t *testing.T) {
	type doc = map[string]any
	old := Installation{ID: "pi-1", Name: "east", ServiceID: "a"}
	next := old
	next.Spec.Registry = &RegistrySpec{Enabled: true, Host: "registry.test"}
	for _, tc := range []struct {
		name   string
		config doc
		block  bool
	}{
		{"kept", doc{ProviderMarker: "pi-1", ProviderReplaced: true}, true},
		{"kept at this site", doc{ProviderMarker: "pi-1", ProviderReplaced: true, "proxmoxServiceId": "a"}, true},
		{"own", doc{ProviderMarker: "pi-1"}, false},
		{"by hand", doc{}, true},
	} {
		tc.config["provider"], tc.config["registry"] = "registry", doc{"host": "registry.test"}
		rows := []externalservice.ExternalService{{ID: "a", Config: doc{"provider": "proxmox"}}, {ID: "b", Name: "West", Config: doc{"provider": "proxmox"}},
			{ID: "reg", Name: "Renamed", Status: "DISABLED", Config: tc.config}}
		got := next.LocationProblems(&old, []Installation{old}, rows)
		if tc.block != (len(got) == 1 && strings.Contains(got[0], "spec.registry.host") && strings.Contains(got[0], "Renamed")) {
			t.Errorf("%s: %v, want block %t", tc.name, got, tc.block)
		}
		if got := next.LocationProblems(&next, []Installation{next}, rows); len(got) != 0 {
			t.Errorf("%s blocked an unchanged host: %v", tc.name, got)
		}
		raw := []map[string]any{{"name": "Renamed", "status": "DISABLED", "config": tc.config}}
		if taken := RegistryHostTaken(raw, "pi-1", "registry.test") != ""; taken != tc.block {
			t.Errorf("%s: a site of one Proxmox provider says %t, want %t", tc.name, taken, tc.block)
		}
	}
}

func TestInstallationRegistryHostScope(t *testing.T) {
	type doc = map[string]any
	old := Installation{ID: "pi-east", ServiceID: "east", Name: "East"}
	next := old
	next.Spec.Sandbox = &SandboxSpec{Placement: SandboxShared, Domain: "apps.test"}
	cfg := doc{"provider": "registry", "registry": doc{"host": "apps.test"}, "proxmoxServiceId": "east"}
	rows := []externalservice.ExternalService{{Name: "Images", Config: cfg}}
	if got := next.LocationProblems(&old, nil, rows); len(got) != 0 {
		t.Errorf("the local registry does not reserve the sandbox wildcard: %v", got)
	}
	next.Spec.Sandbox = nil
	next.Spec.Registry = &RegistrySpec{Enabled: true, Host: "apps.test"}
	cfg["provider"] = "dbaas"
	if got := next.LocationProblems(&old, nil, rows); len(got) != 0 {
		t.Errorf("a leftover registry block does not reserve the host: %v", got)
	}
}

func TestInstallationLegacySplitSite(t *testing.T) {
	type doc = map[string]any
	in := Installation{Name: "east", ServiceID: "a", Spec: Spec{Network: Network{Prefix: "192.0.2.0/24"}}}
	link := doc{"proxmoxServiceId": "b"}
	for _, tc := range []struct {
		name   string
		config doc
		block  bool
	}{
		{"West Kubernetes", doc{"provider": "kamaji", "cluster": link}, true},
		{"West Databases", doc{"provider": "dbaas", "proxmoxServiceId": "b"}, true},
		{"West Sandboxes", doc{"provider": "sandbox", "sandbox": link}, true},
		{"Manual Kubernetes", doc{"provider": "kamaji", "cluster": link}, false},
		{"Manual Databases", doc{"provider": "dbaas", "proxmoxServiceId": "b"}, false},
		{"Manual Sandboxes", doc{"provider": "sandbox", "sandbox": link}, false},
		{"West Kubernetes", doc{"provider": "kamaji", "cluster": link, ProviderMarker: "pi-west"}, false},
		{"West Kubernetes", doc{"provider": "kamaji", "cluster": doc{"proxmoxServiceId": "a"}}, false},
		{"West Kubernetes", doc{"provider": "kamaji"}, false},
		{"West Kubernetes", doc{"provider": "rustfs", "proxmoxServiceId": "b"}, false},
	} {
		rows := []externalservice.ExternalService{{ID: "a", Config: doc{"provider": "proxmox"}},
			{ID: "b", Name: "West", Config: doc{"provider": "proxmox"}}, {Name: tc.name, Config: tc.config}}
		got := in.LocationProblems(nil, nil, rows)
		if (len(got) > 0) != tc.block {
			t.Errorf("%v: got %v, want block %t", tc.config, got, tc.block)
		}
		if got := in.LocationProblems(&in, nil, rows); len(got) != 0 {
			t.Errorf("%v blocked an unchanged network: %v", tc.config, got)
		}
	}
}

func TestInstallationTemplateNameScope(t *testing.T) {
	type doc = map[string]any
	catalog := func(node string, id int, url string) doc {
		return doc{"provider": "proxmox", "apiUrls": []any{url}, "templates": doc{"worker": doc{"vmid": id, "node": node, "name": "worker-image"}}}
	}
	in := Installation{Name: "east", ServiceID: "a", Spec: Spec{PVEAPIURL: "https://shared.test", NodeImage: NodeImage{Mode: ImageTemplates, Templates: map[string]int{"node": 901}}}}
	for _, tc := range []struct {
		node, api, installationAPI string
		pin                        int
		want                       string
	}{
		{"node", "https://east.test/api2/json", "", 0, "worker-image"},
		{"node", "https://west.test", "", 0, ""},
		{"another", "https://east.test", "", 0, ""},
		{"node", "https://west.test", "https://shared.test/api2/json", 902, "worker-image"},
		{"another", "https://west.test", "https://shared.test", 902, ""},
		{"node", "https://west.test", "https://shared.test", 903, ""}, // the catalog's 902 is not selected
		{"node", "https://east.test", "https://other.test", 902, "worker-image"},
		{"node", "https://east.test", "https://other.test", 901, "node template 901"},
	} {
		providers := []externalservice.ExternalService{{ID: "a", Config: catalog("node", 901, "https://east.test")},
			{ID: "b", Name: "West", Config: catalog(tc.node, 902, tc.api)}}
		var all []Installation
		if tc.pin != 0 {
			all = []Installation{{Name: "west", ServiceID: "b", Spec: Spec{PVEAPIURL: tc.installationAPI,
				NodeImage: NodeImage{Mode: ImageTemplates, Templates: map[string]int{tc.node: tc.pin}}}}}
		}
		got := strings.Join(in.LocationProblems(nil, all, providers), "; ")
		if tc.want == "" && got != "" || tc.want != "" && (!strings.Contains(got, tc.want) || !strings.Contains(got, "West")) {
			t.Errorf("%+v: %s", tc, got)
		}
		if got := in.LocationProblems(&in, all, providers); len(got) != 0 {
			t.Errorf("stored template: %v", got)
		}
	}
}

func TestInstallationAgainstProviderRows(t *testing.T) {
	type doc = map[string]any
	in := Installation{ID: "pi-east", ServiceID: "a", Name: "east", Spec: Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Domain: "apps.east.test"},
		Registry: &RegistrySpec{Enabled: true, Host: "images.east.test"}}}
	for _, tc := range []struct {
		name string
		row  doc
		want string
	}{
		{"east Kubernetes", doc{"provider": "kamaji", "cluster": doc{"proxmoxServiceId": "b"}}, "West"},
		{"Other Kubernetes", doc{"provider": "kamaji", "cluster": doc{"proxmoxServiceId": "b"}}, ""}, // West has an installation record.
		{"east Databases", doc{"provider": "dbaas", "proxmoxServiceId": "b"}, "West"},
		{"east Sandboxes", doc{"provider": "sandbox", "sandbox": doc{"proxmoxServiceId": "b"}}, "West"},
		{"Store", doc{"provider": "ceph-s3", "s3Endpoint": "https://APPS.east.test.:9443/path", "proxmoxServiceId": "b"}, "West"},
		{"Website", doc{"provider": "ceph-s3", "s3Endpoint": "https://s3.west.test", "s3WebsiteEndpoint": "https://IMAGES.east.test./", "proxmoxServiceId": "b"}, "West"},
		{"Unassigned", doc{"provider": "rustfs", "s3Endpoint": "https://apps.east.test"}, "Unassigned"},
		{"Renamed", doc{"provider": "sandbox", "sandbox": doc{"proxmoxServiceId": "b", "domain": "Apps.East.Test."}}, "West"},
		{"Builder", doc{"provider": "sandbox", "sandbox": doc{"proxmoxServiceId": "b", "templateRegistry": "apps.east.test:443/t"}}, "West"},
		{"Images", doc{"provider": "registry", ProviderMarker: "pi-west", "registry": doc{"host": "apps.east.test"}}, "West"},
		{"Own", doc{"provider": "sandbox", ProviderMarker: in.ID, "sandbox": doc{"domain": "apps.east.test"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := []externalservice.ExternalService{{ID: "b", Name: "West", Config: doc{"provider": "proxmox"}}, {Name: tc.name, Config: tc.row, Status: "DISABLED"}}
			all := []Installation{{ID: "pi-west", Name: "west", ServiceID: "b"}}
			got := strings.Join(in.LocationProblems(nil, all, providers), "; ")
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
