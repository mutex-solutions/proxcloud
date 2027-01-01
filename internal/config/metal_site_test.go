package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const metalSiteJSON = `{
 "site": "default", "serviceId": "pve-1",
 "wire": {"bridge": "vmbr9", "mtu": 1450, "portTemplate": "debian-13", "portStorage": "local-lvm"},
 "engine": {"url": "https://ironic.example:6386", "caFile": "/etc/metal/ca.crt", "username": "portal", "passwordFile": "/etc/metal/password"},
 "rental": {
  "service": {"bridge": "vmbr8", "cidr": "192.0.2.0/24", "gateway": "192.0.2.1", "agentFirst": "192.0.2.20", "agentLast": "192.0.2.60",
   "allow": ["192.0.2.10:6385", "192.0.2.11:8443"], "conductorCidr": "192.0.2.10/32"},
  "dns": ["192.0.2.53"],
  "images": [{"slug": "debian-13", "name": "Debian 13", "source": "file:///artifacts/os-images/debian-13.qcow2", "sha256": "` + sha + `", "format": "qcow2"}],
  "classes": [{"slug": "m1", "name": "Small", "vcpus": 16, "ramMb": 65536, "diskGb": 960}]
 }
}`

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func loadSite(t *testing.T, doc string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "site.json")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXCLOUD_CONFIG_FILE", p+".absent")
	t.Setenv("PROXCLOUD_METAL_A_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_SITE_FILE", p)
	return Load()
}

func TestMetalSiteFile(t *testing.T) {
	c, err := loadSite(t, metalSiteJSON)
	if err != nil || c.MetalSite == nil || c.MetalIronicSite != "default" || len(c.MetalSite.Rental.Service.Allow) != 2 || c.MetalSite.Rental.Images[0].GPU {
		t.Fatalf("complete file: %+v %v", c, err)
	}
	var wire map[string]any
	if err := json.Unmarshal([]byte(metalSiteJSON), &wire); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXCLOUD_METAL_ORDER_ENABLED", "true")
	if c, err := loadSite(t, metalSiteJSON); err != nil || !c.MetalOrderEnabled {
		t.Fatalf("orders: %v", err)
	}
	if c, err := loadSite(t, strings.Replace(metalSiteJSON, `"dns": [`, `"isoBaseURL": "http://192.0.2.10:3000", "dns": [`, 1)); err != nil || c.MetalSite.Rental.ISOBaseURL != "http://192.0.2.10:3000" {
		t.Fatalf("ISO address: %v", err)
	}
	delete(wire, "engine")
	delete(wire, "rental")
	b, _ := json.Marshal(wire)
	if _, err := loadSite(t, string(b)); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METAL_ORDER_ENABLED") {
		t.Fatalf("orders without a rental site: %v", err)
	}
	t.Setenv("PROXCLOUD_METAL_ORDER_ENABLED", "")
	if c, err := loadSite(t, string(b)); err != nil || c.MetalSite.Engine != nil || c.MetalIronicSite != "" {
		t.Fatalf("wire alone: %+v %v", c, err)
	}
	c, err = loadSite(t, strings.Replace(metalSiteJSON, `"format": "qcow2"`, `"format": "qcow2", "gpu": true`, 1))
	if err != nil || !c.MetalSite.Rental.Images[0].GPU {
		t.Fatalf("an image for machines with cards: %v", err)
	}
}

// Every leaf of the file, removed one at a time, is named by the refusal.
func TestMetalSiteNamesEachMissingField(t *testing.T) {
	var fields int
	var walk func(node any, at string)
	var root any
	if err := json.Unmarshal([]byte(metalSiteJSON), &root); err != nil {
		t.Fatal(err)
	}
	walk = func(node any, at string) {
		switch v := node.(type) {
		case []any:
			if m, ok := v[0].(map[string]any); ok {
				walk(m, at+"[0]")
			}
		case map[string]any:
			for k, old := range v {
				name := strings.TrimPrefix(at+"."+k, ".")
				if k != "engine" && k != "rental" { // optional as a whole
					delete(v, k)
					b, _ := json.Marshal(root)
					if _, err := loadSite(t, string(b)); err == nil || !strings.Contains(err.Error(), name) {
						t.Errorf("without %s: %v", name, err)
					}
					fields++
					v[k] = old
				}
				walk(old, name)
			}
		}
	}
	walk(root, "")
	if fields < 30 {
		t.Fatalf("only %d fields tried", fields)
	}
}

func TestMetalSiteRefuses(t *testing.T) {
	for _, tc := range [][3]string{
		{`"site": "default"`, `"site": "default", "sites": "x"`, "sites"},
		{`https://ironic`, `http://ironic`, "engine.url"},
		{`"bridge": "vmbr8"`, `"bridge": "vmbr9"`, "rental.service.bridge"},
		{`"gateway": "192.0.2.1"`, `"gateway": "192.0.2.30"`, "rental.service.gateway"},
		{`os-images/debian-13.qcow2`, `os-images/../ipa/x`, "rental.images[0].source"},
		{`"bridge": "vmbr9"`, `"bridge": "vmbr9; reboot"`, "wire.bridge"},
		{`"cidr": "192.0.2.0/24"`, `"cidr": "192.0.2.0"`, "rental.service.cidr"},
		{`192.0.2.11:8443`, `192.0.2.11`, "rental.service.allow"},
		{`"mtu": 1450`, `"mtu": "1450"`, "mtu"},
		{`"engine": {`, `"engine": null, "x": {`, "x"},
		{`"slug": "debian-13"`, `"slug": "iso"`, "rental.images[0].slug"},
		{`"dns": [`, `"isoBaseURL": "ftp://192.0.2.10", "dns": [`, "rental.isoBaseURL"},
		{`"dns": [`, `"isoBaseURL": "http://192.0.2.10/api", "dns": [`, "rental.isoBaseURL"},
	} {
		if _, err := loadSite(t, strings.Replace(metalSiteJSON, tc[0], tc[1], 1)); err == nil || !strings.Contains(err.Error(), tc[2]) {
			t.Errorf("%s: %v", tc[1], err)
		}
	}
	if _, err := loadSite(t, metalSiteJSON+"{}"); err == nil {
		t.Error("second document accepted")
	}
	t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", "default")
	t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", "/gateway")
	if _, err := loadSite(t, metalSiteJSON); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET") {
		t.Errorf("site file and socket together: %v", err)
	}
	t.Setenv("PROXCLOUD_METAL_SITE_FILE", "")
	if c, err := Load(); err != nil || c.MetalSite != nil || c.MetalIronicGateway != "/gateway" {
		t.Errorf("old socket settings: %v", err)
	}
}

func TestMetalSiteClassGPUs(t *testing.T) {
	for gpu, want := range map[string]string{
		`"gpuModel": "h100", "gpuCount": 8`:                                            "",
		`"gpuModel": "h100", "gpuCount": 8, "gpuProfile": "p", "gpuProfileVersion": 1`: "",
		`"gpuModel": "h100"`:                                        "gpuCount",
		`"gpuCount": 8`:                                             "gpuCount",
		`"gpuModel": "h100", "gpuCount": 65`:                        "gpuCount",
		`"gpuModel": "a:1", "gpuCount": 8`:                          "gpuModel",
		`"gpuModel": "h100", "gpuCount": 8, "gpuProfile": "p"`:      "gpuProfileVersion",
		`"gpuModel": "h100", "gpuCount": 8, "gpuProfileVersion": 1`: "gpuProfileVersion",
		`"gpuProfile": "p", "gpuProfileVersion": 1`:                 "gpuProfile",
	} {
		c, err := loadSite(t, strings.Replace(metalSiteJSON, `"diskGb": 960`, `"diskGb": 960, `+gpu, 1))
		if want == "" && (err != nil || c.MetalSite.Rental.Classes[0].GPUCount != 8) || want != "" && (err == nil || !strings.Contains(err.Error(), "rental.classes[0]."+want+" must be")) {
			t.Errorf("%s: %v, want %q", gpu, err, want)
		}
	}
}

const metalHostsJSON = `"hosts": {
  "iso": "/media/proxmox.iso", "isoSHA256": "` + sha + `", "baseURL": "http://198.51.100.10:3000",
  "cidr": "198.51.100.0/24", "gateway": "198.51.100.1", "dns": "192.0.2.53", "domain": "pve.example", "filesystem": "zfs",
  "sshKeys": ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f ops@example"],
  "mailto": "ops@example.com", "country": "de", "keyboard": "en-us", "timezone": "Europe/Berlin", "testTarget": "192.0.2.80:443"
 }`

// withHosts puts the hosts section into the file. Without wire it has no rental either.
func withHosts(t *testing.T, hosts string, leaveOut ...string) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(strings.Replace(metalSiteJSON, `"wire":`, hosts+`, "wire":`, 1)), &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range leaveOut {
		delete(doc, k)
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

func TestMetalSiteHosts(t *testing.T) {
	for _, leaveOut := range [][]string{nil, {"rental"}, {"rental", "wire"}} {
		c, err := loadSite(t, withHosts(t, metalHostsJSON, leaveOut...))
		if err != nil || c.MetalSite.Hosts == nil || c.MetalSite.Hosts.TestTarget != "192.0.2.80:443" || c.MetalIronicSite != "default" {
			t.Errorf("without %v: %v", leaveOut, err)
		}
	}
	for field, doc := range map[string]string{
		"wire.bridge": withHosts(t, metalHostsJSON, "wire"), // rental needs it
		"wire.mtu":    strings.Replace(withHosts(t, metalHostsJSON, "rental", "wire"), `{`, `{"wire": {"bridge": "vmbr9"},`, 1),
		"engine":      withHosts(t, metalHostsJSON, "rental", "wire", "engine"),
	} {
		if _, err := loadSite(t, doc); err == nil || !strings.Contains(err.Error(), field+" must be") {
			t.Errorf("%s: %v", field, err)
		}
	}
	// A section that says nothing is not one that was left out.
	for _, wire := range []string{`{}`, `{"mtu": 0}`, `{"bridge": ""}`, `{"bridge": "", "mtu": 0, "portTemplate": "", "portStorage": ""}`} {
		file := strings.Replace(withHosts(t, metalHostsJSON, "rental", "wire"), `{`, `{"wire": `+wire+`,`, 1)
		if _, err := loadSite(t, file); err == nil || !strings.Contains(err.Error(), "wire.bridge must be") {
			t.Errorf("wire %s: %v", wire, err)
		}
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal([]byte("{"+metalHostsJSON+"}"), &doc); err != nil {
		t.Fatal(err)
	}
	key := doc["hosts"]["sshKeys"].([]any)[0].(string)
	many := make([]string, 21)
	for i := range many {
		many[i] = key
	}
	for field, wrong := range map[string][]any{
		"iso":        {"media/proxmox.iso"},
		"isoSHA256":  {strings.ToUpper(sha), "abc"},
		"baseURL":    {"ftp://198.51.100.10", "http://198.51.100.10/", "http://user@198.51.100.10"},
		"cidr":       {"198.51.100.1/24", "2001:db8::/64", "198.51.100.0"},
		"gateway":    {"192.0.2.1"},
		"dns":        {"resolver.example", "fe80::1%eth0"},
		"domain":     {"PVE.example", "pve..example", "-pve.example", "pve.example.", strings.Repeat("a.", 95) + "a"},
		"filesystem": {"btrfs"},
		"sshKeys":    {[]string{}, many, []string{key, "ssh-ed25519 nonsense"}, []string{`command="id" ` + key}, []string{key + "\n" + key}, []string{"# note\n" + key}},
		"mailto":     {"ops", "Ops <ops@example.com>"},
		"country":    {"DE", "deu"},
		"keyboard":   {"English"},
		"timezone":   {"Europe/Berlin\nx", "/etc/passwd"},
		"testTarget": {"192.0.2.80", "192.0.2.80:0", "198.51.100.80:443", "[2001:db8::1]:443", "target.example:443"},
	} {
		good := doc["hosts"][field]
		if good == nil {
			t.Fatalf("no field %s", field)
		}
		for _, v := range append(wrong, nil) { // nil: the field is missing
			if doc["hosts"][field] = v; v == nil {
				delete(doc["hosts"], field)
			}
			b, _ := json.Marshal(doc["hosts"])
			if _, err := loadSite(t, withHosts(t, `"hosts": `+string(b))); err == nil || !strings.Contains(err.Error(), "hosts."+field+" must be") {
				t.Errorf("%s %q: %v", field, v, err)
			}
		}
		doc["hosts"][field] = good
	}
	if n := len(doc["hosts"]); n != 14 {
		t.Errorf("%d fields, 14 tried", n)
	}
	if _, err := loadSite(t, withHosts(t, strings.Replace(metalHostsJSON, `"iso":`, `"isos": 1, "iso":`, 1))); err == nil || !strings.Contains(err.Error(), "isos") {
		t.Errorf("unknown field: %v", err)
	}
}
