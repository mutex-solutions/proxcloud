package apps

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
)

func TestHeadscaleBundle(t *testing.T) {
	catalog, err := Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := catalog["vpn-headscale"].Manifest
	if m.Stability != "preview" || len(m.Roles) != 1 || m.CloudNameField() != "hostname" {
		t.Fatal("expected one preview appliance with one A record")
	}
	r := m.Roles[0]
	ports := []Opening{{"any", "tcp", 443}, {"any", "udp", 3478}, {"any", "udp", 41641}}
	if !r.Public || !r.Certificate || r.Name != "server" || r.Image != "debian-13" || r.Size != (Size{2, 2048, 20}) || !slices.Equal(r.Allow, ports) {
		t.Fatal("unexpected server, certificate or public ports")
	}
	in := map[string]any{"hostname": "vpn.example.org", "networks": []any{"network-a"}, "adminEmail": "owner@example.org", "clientSecret": "CANARY"}
	values, secrets, problems := m.CheckForm(in, nil)
	if len(problems) != 0 || values["signIn"] != "none" || values["expiryDays"] != float64(90) || values["who"] != nil || len(secrets) != 0 {
		t.Fatal("default sign-in must not use provider fields")
	}
	in["signIn"], in["clientId"], in["people"] = "google", "client", "member@example.org"
	values, secrets, problems = m.CheckForm(in, nil)
	if len(problems) != 0 || values["who"] != "list" || secrets["clientSecret"] != "CANARY" {
		t.Fatal("missing provider settings")
	}
	generated, err := m.Generate(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	files, once := m.SecretFiles("server", secrets, generated)
	if len(files) != 5 || len(once) != 0 || files["clientSecret"] != "CANARY" {
		t.Fatal("expected five private files")
	}
	f := Facts{Values: values, Generated: generated, Prepared: map[string]string{"FORM_NETWORKS": "192.0.2.0/24"}}
	env, err := m.Env("server", f)
	if err != nil {
		t.Fatal(err)
	}
	links, logins, notes := m.Finish(f)
	if len(links) != 2 || links[0].URL != "https://vpn.example.org/admin" || links[1].URL != "https://vpn.example.org/connect" ||
		!slices.Equal(logins, []Login{{"Administrator", "owner@example.org", "adminPassword"}}) {
		t.Fatal("only the generated administrator login should be offered")
	}
	public, _ := json.Marshal([]any{links, logins, notes, values})
	for _, key := range []string{"clientSecret", "adminPassword", "headscaleSecret", "headplaneSecret", "cookieSecret"} {
		if files[key] == "" || strings.Contains(env+string(public), files[key]) {
			t.Fatal("missing or exposed secret file: " + key)
		}
	}
}

func TestHeadscaleStack(t *testing.T) {
	var stack struct {
		Services map[string]struct {
			Image, Privileged                string
			Volumes, Ports, Devices, Command []string
			Logging                          map[string]string
			NetworkMode                      string `yaml:"network_mode"`
		}
	}
	data, err := appfiles.FS.ReadFile("vpn-headscale/server/compose.yaml")
	if err != nil || yaml.Unmarshal(data, &stack) != nil || len(stack.Services) != 5 {
		t.Fatal("expected five containers")
	}
	ports := map[string][]string{
		"caddy": {"${ROLE_SERVER_PUBLIC_IP:?}:443:443/tcp"}, "headscale": {"${ROLE_SERVER_PUBLIC_IP:?}:3478:3478/udp"},
		"router": {"${ROLE_SERVER_PUBLIC_IP:?}:41641:41641/udp"}, "dex": nil, "headplane": nil,
	}
	pin := regexp.MustCompile(`^[a-z0-9./-]+@sha256:[0-9a-f]{64}$`)
	for name, want := range ports {
		s := stack.Services[name]
		if !pin.MatchString(s.Image) || s.NetworkMode != "" || s.Privileged != "" || s.Logging["driver"] != "none" || !slices.Equal(s.Ports, want) {
			t.Fatalf("%s: check image pin, ports, isolation and logging", name)
		}
		for _, mount := range s.Volumes {
			if !strings.HasPrefix(mount, "${VPN_DIR:?}/") && !(name == "router" && mount == "/run/proxcloud-app/enroll:/run/enroll:ro") {
				t.Fatal("unexpected host mount on " + name)
			}
		}
	}
	router := stack.Services["router"]
	if !slices.Equal(router.Devices, []string{"/dev/net/tun:/dev/net/tun"}) || !strings.Contains(strings.Join(router.Command, " "), "tailscaled --no-logs-no-support --tun=tailscale0 --port=41641") {
		t.Fatal("expected a kernel router listening on the published direct port")
	}
}
