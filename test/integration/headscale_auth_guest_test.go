//go:build integration && guest

package integration

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"golang.org/x/crypto/bcrypt"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
)

const (
	hsHost = "vpn.example.org"
	hsIDP  = "id.example.com"
	hsDir  = "/opt/proxcloud-app/current/server/"
)

var hsSecrets = map[string]string{"adminPassword": "CANARY-admin-password", "headscaleSecret": "CANARY-headscale",
	"headplaneSecret": "CANARY-headplane", "cookieSecret": "CANARY-cookie-0123456789012345678901234567", "clientSecret": "CANARY-client"}

// headscaleSetup is a Debian guest where vpn-auth writes the settings of the stack, with the packages of the app.
// subnet stands in for the appliance's own, 198.18.0.
func headscaleSetup(t *testing.T, ctx context.Context, subnet string) *guestAgent {
	t.Helper()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: appGuestImage(t), Cmd: lbInit("systemd-sysv", "procps", "iproute2"),
			Privileged: true, Tmpfs: map[string]string{"/run": "", "/run/lock": ""},
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	g := &guestAgent{t: t, c: c}
	g.booted(ctx)
	g.run(ctx, `apt-get install -y -qq nftables python3 python3-bcrypt >/dev/null 2>&1
mkdir -p `+hsDir+` /etc/proxcloud-app/secrets /var/lib/proxcloud-vpn/config/dex /var/lib/proxcloud-vpn/config/headscale /var/lib/proxcloud-vpn/config/headplane
echo nameserver 192.0.2.53 > /etc/resolv.conf`)
	script := hsReplacer(subnet).Replace(hsFile(t, "vpn-auth"))
	hsPut(t, ctx, g, hsDir+"vpn-auth", script)
	hsPut(t, ctx, g, "/var/lib/proxcloud-vpn/config/headscale/base.json", hsBase(t))
	return g
}

// hsReplacer moves a script's addresses to subnet, and leaves the range that holds them.
func hsReplacer(subnet string, more ...string) *strings.Replacer {
	return strings.NewReplacer(append([]string{"198.18.0.0/15", "198.18.0.0/15", "198.18.0.", subnet}, more...)...)
}

func hsFile(t *testing.T, name string) string {
	t.Helper()
	data, err := appfiles.FS.ReadFile("vpn-headscale/server/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// hsBase is the base.json that apply writes.
func hsBase(t *testing.T) string {
	t.Helper()
	_, rest, ok := strings.Cut(hsFile(t, "apply"), "jq -n --arg url \"https://$FORM_HOSTNAME\" '")
	filter, _, end := strings.Cut(rest, "' >")
	if !ok || !end {
		t.Fatal("apply has no base settings")
	}
	out, err := exec.Command("jq", "-n", "--arg", "url", "https://"+hsHost, filter).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func hsPut(t *testing.T, ctx context.Context, g *guestAgent, path, content string) {
	t.Helper()
	if err := g.c.CopyToContainer(ctx, []byte(content), path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// hsEnv renders the environment as the portal does, from a form that it accepts.
func hsEnv(t *testing.T, form map[string]any, public string, networks ...string) string {
	t.Helper()
	catalog, err := apps.Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := &catalog["vpn-headscale"].Manifest
	in := map[string]any{"hostname": hsHost, "networks": []any{"n"}, "adminEmail": "Owner@example.org", "clientId": "vpn", "clientSecret": hsSecrets["clientSecret"],
		"people": "alice@example.org,bob@example.org", "tenant": "0f0e0d0c-0b0a-4908-8706-050403020100", "issuer": "https://" + hsIDP}
	maps.Copy(in, form)
	values, _, problems := m.CheckForm(in, nil)
	if len(problems) != 0 {
		t.Fatalf("%+v", problems)
	}
	env, err := m.Env("server", apps.Facts{Values: values, Reason: "install", Prepared: map[string]string{"FORM_NETWORKS": strings.Join(networks, " ")},
		Roles: map[string]apps.RoleFacts{"server": {PrivateIP: "10.1.0.4", PrivateGateway: "10.1.0.1", PublicIP: public}}})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// configure runs vpn-auth config. It says nothing, whatever happens.
func hsConfigure(t *testing.T, ctx context.Context, g *guestAgent, env string, secrets map[string]string) bool {
	t.Helper()
	hsPut(t, ctx, g, "/etc/proxcloud-app/env", env)
	for name, s := range secrets {
		hsPut(t, ctx, g, "/etc/proxcloud-app/secrets/"+name, s)
	}
	code, out, stderr := g.sh(ctx, "config", "sh", "-c", "set -a; . /etc/proxcloud-app/env; exec python3 "+hsDir+"vpn-auth config")
	if out+stderr != "" {
		t.Fatalf("vpn-auth is not silent: %d bytes", len(out+stderr))
	}
	return code == 0
}

// Dex asks the addresses a provider's own documents name. In its place a name space on the bridge tries the Internet, the
// resolver, and all that is not the Internet.
func TestAppHeadscaleFence(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	g := headscaleSetup(t, ctx, "198.18.0.")
	env := hsEnv(t, map[string]any{"signIn": "oidc"}, "1.2.3.9", "10.1.0.0/24", "1.2.4.0/24")
	for range 2 { // a second run replaces the first one's table
		if !hsConfigure(t, ctx, g, env, hsSecrets) {
			t.Fatal("vpn-auth config")
		}
	}
	// A list that would be empty lets in everybody: the script refuses it, whoever wrote the environment.
	for _, bad := range []string{
		strings.Replace(env, "FORM_PEOPLE='alice@example.org,bob@example.org'", "FORM_PEOPLE=''", 1),
		strings.Replace(env, "FORM_WHO='list'", "FORM_WHO=''", 1),
		strings.Replace(env, "FORM_WHO='list'", "FORM_WHO='domain'", 1),
		strings.Replace(env, "FORM_SIGNIN='oidc'", "FORM_SIGNIN='other'", 1),
		strings.Replace(env, "https://"+hsIDP, "http://"+hsIDP, 1),
	} {
		if bad == env || hsConfigure(t, ctx, g, bad, hsSecrets) {
			t.Errorf("accepted: %s", bad)
		}
	}
	g.run(ctx, `grep -qx 'ExecStartPre=/usr/sbin/nft -f /var/lib/proxcloud-vpn/config/dex.nft' /etc/systemd/system/docker.service.d/proxcloud-vpn-sign-in.conf
nft delete table bridge proxcloud_vpn
nft -f /var/lib/proxcloud-vpn/config/dex.nft # as before Docker after a restart
ip link add br0 type bridge
ip addr add 198.18.0.1/24 dev br0
ip link set br0 up
sysctl -qw net.ipv4.ip_forward=1
for n in caddy:2 dex:3 headscale:4; do
    ip netns add ${n%:*}
    ip link add v${n#*:} type veth peer name eth0 netns ${n%:*}
    ip link set v${n#*:} master br0 up
    ip -n ${n%:*} addr add 198.18.0.${n#*:}/24 dev eth0
    ip -n ${n%:*} link set eth0 up
    ip -n ${n%:*} route add default via 198.18.0.1
done
ip netns add world
ip link add uplink type veth peer name eth0 netns world
ip addr add 1.2.3.9/24 dev uplink
ip link set uplink up
ip -n world link set eth0 up
ip -n world addr add 1.2.3.4/24 dev eth0
for a in 1.2.4.5 10.1.0.5 10.9.0.5 169.254.169.254 192.0.2.53; do
    ip -n world addr add $a/32 dev eth0
    ip route add $a via 1.2.3.4
done
ip -n world route add default via 1.2.3.9`)
	hsPut(t, ctx, g, "/serve", `import selectors, socket, sys
s = selectors.DefaultSelector()
for port in sys.argv[1:]:
    s.register(socket.create_server(("0.0.0.0", int(port))), selectors.EVENT_READ)
while True:
    for k, _ in s.select():
        k.fileobj.accept()[0].close()
`)
	hsPut(t, ctx, g, "/try", `import concurrent.futures, socket, sys
def reach(to):
    host, port = to.split(":")
    try:
        socket.create_connection((host, int(port)), 2).close()
        return to
    except OSError:
        return ""
with concurrent.futures.ThreadPoolExecutor(16) as pool:
    print(" ".join(filter(None, pool.map(reach, sys.argv[1:]))))
`)
	g.run(ctx, `systemd-run -q --unit here python3 /serve 443
for n in "caddy 443" "dex 5556" "headscale 443" "world 53 443"; do
    set -- $n
    space=$1; shift
    systemd-run -q --unit $space ip netns exec $space python3 /serve "$@"
done
sleep 1`)
	open := "1.2.3.4:443 192.0.2.53:53"
	closed := "192.0.2.53:443 1.2.4.5:443 10.1.0.5:443 10.9.0.5:443 169.254.169.254:443 1.2.3.9:443 198.18.0.1:443 198.18.0.4:443"
	all := open + " " + closed
	if got := g.run(ctx, "ip netns exec caddy python3 /try "+all); got != all {
		t.Fatalf("the fixture: %q is reached of %q", got, all)
	}
	if got := g.run(ctx, "ip netns exec dex python3 /try "+all+" 198.18.0.2:443"); got != open {
		t.Errorf("Dex reaches %q, want %q", got, open)
	}
	if got := g.run(ctx, "ip netns exec caddy python3 /try 198.18.0.3:5556; python3 /try 198.18.0.3:5556"); got != "198.18.0.3:5556\n198.18.0.3:5556" {
		t.Errorf("Dex answers Caddy and the setup: %q", got)
	}
	if got := g.run(ctx, "ip netns exec headscale python3 /try 198.18.0.3:5556"); got != "" {
		t.Errorf("Dex answers %q past Caddy", got)
	}
}

// hsStack is the shipped stack with its pinned images on an isolated network, with a provider and four devices beside it.
// Headscale, Headplane and Dex are the real ones; Caddy's settings are the test's.
type hsStack struct {
	t             *testing.T
	dir, state    string
	subnet        string
	env, scripted []string
	web           *http.Client
}

func (s *hsStack) run(timeout time.Duration, stdin string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(s.t.Context(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Dir, c.Env, c.Stdin = s.dir, s.env, strings.NewReader(stdin)
	var out, stderr bytes.Buffer
	c.Stdout, c.Stderr = &out, &stderr
	err := c.Run()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, stderr.String())
	}
	return out.String(), err
}

func (s *hsStack) must(name string, args ...string) string {
	s.t.Helper()
	out, err := s.run(90*time.Second, "", name, args...)
	if err != nil {
		s.t.Fatalf("%s %v: %v", name, args, err)
	}
	return out
}

func (s *hsStack) exec(service string, args ...string) string {
	s.t.Helper()
	return s.must("docker", append([]string{"compose", "exec", "-T", service}, args...)...)
}

func (s *hsStack) headscale(args ...string) string {
	s.t.Helper()
	return s.exec("headscale", append([]string{"/ko-app/headscale"}, args...)...)
}

// script runs one of the app's helpers, which must not print a word of what goes through it.
func (s *hsStack) script(limit time.Duration, name, action string, ok bool) string {
	s.t.Helper()
	out, err := s.run(limit, "", "python3", filepath.Join(s.dir, name), action)
	if (err == nil) != ok {
		s.t.Fatalf("%s %s: %v, want success %t", name, action, err != nil, ok)
	}
	if err != nil && !strings.HasSuffix(err.Error(), ": ") || strings.Contains(out, "CANARY") || action != "status" && out != "" {
		s.t.Fatalf("%s %s is not silent", name, action)
	}
	return out
}

// renewed is vpn-policy status after the delivery of a certificate, whose environment has no networks.
func (s *hsStack) renewed(limit time.Duration) string {
	s.t.Helper()
	all := s.env
	defer func() { s.env = all }()
	s.env = slices.DeleteFunc(slices.Clone(all), func(v string) bool { return strings.HasPrefix(v, "FORM_NETWORKS=") })
	return s.script(limit, "vpn-policy", "status", true)
}

func (s *hsStack) until(what string, ready func() bool) {
	s.t.Helper()
	for range 60 {
		if ready() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.t.Fatal("not in time: " + what)
}

type hsNode struct {
	ID    int    `json:"id"`
	Key   string `json:"node_key"`
	Given string `json:"given_name"`
	User  struct{ Email, Provider string }
	Tags  []string
	// The zero time of a device that never expires is far in the past.
	Expiry   struct{ Seconds int64 }
	Approved []string `json:"approved_routes"`
}

func (n hsNode) expired() bool { return n.Expiry.Seconds > 0 && n.Expiry.Seconds <= time.Now().Unix() }

func (s *hsStack) nodes() map[string]hsNode {
	s.t.Helper()
	var list []hsNode
	if err := json.Unmarshal([]byte(s.headscale("nodes", "list", "--output", "json")), &list); err != nil {
		s.t.Fatal(err)
	}
	byName := map[string]hsNode{}
	for _, n := range list {
		byName[n.Given] = n
	}
	return byName
}

// device asks for a sign-in link, or joins with a key.
func (s *hsStack) device(name, key string) string {
	s.t.Helper()
	args := []string{"compose", "exec", "-T", name, "tailscale", "up", "--login-server=https://" + hsHost, "--hostname=" + name}
	if key != "" {
		args = append(args, "--auth-key="+key)
		if name == "router" {
			args = append(args, "--advertise-routes=10.1.0.0/24,10.2.0.0/24")
		}
		s.must("docker", args...)
		return ""
	}
	args[2] = "--detach" // it waits for the person
	s.must("docker", args...)
	link := ""
	s.until("the sign-in link of "+name, func() bool {
		link = s.status(name).AuthURL
		return strings.HasPrefix(link, "https://"+hsHost+"/register/")
	})
	return link
}

func (s *hsStack) status(name string) (st struct{ BackendState, AuthURL string }) {
	s.t.Helper()
	if err := json.Unmarshal([]byte(s.exec(name, "tailscale", "status", "--json", "--peers=false")), &st); err != nil {
		s.t.Fatal(err)
	}
	return st
}

var (
	hsForm  = regexp.MustCompile(`(?s)<form[^>]*>.*?</form>`)
	hsAttr  = regexp.MustCompile(`(action|name|value)="([^"]*)"`)
	hsInput = regexp.MustCompile(`<input[^>]*>`)
)

// signIn is a person with a new browser at the sign-in link of a device. It answers the last status.
func (s *hsStack) signIn(link, person string) int {
	s.t.Helper()
	jar, _ := cookiejar.New(nil)
	web := *s.web
	web.Jar = jar
	do := func(r *http.Response, err error) (*http.Response, string) {
		s.t.Helper()
		if err != nil {
			s.t.Fatal(err)
		}
		defer r.Body.Close()
		page, _ := io.ReadAll(r.Body)
		return r, string(page)
	}
	r, page := do(web.Get(link))
	if r.Request.URL.Host != hsIDP || !strings.HasSuffix(r.Request.URL.Path, "/login") {
		s.t.Fatalf("%s does not reach the provider: %d at %s", person, r.StatusCode, r.Request.URL.Path)
	}
	r, page = do(web.PostForm(r.Request.URL.String(), url.Values{"login": {person + "@example.org"}, "password": {person}}))
	if r.StatusCode != http.StatusOK {
		return r.StatusCode
	}
	form := hsForm.FindString(page)
	action, fields := r.Request.URL, url.Values{}
	for _, m := range hsAttr.FindAllStringSubmatch(form[:strings.Index(form+">", ">")], -1) {
		if m[1] == "action" {
			action, _ = action.Parse(html.UnescapeString(m[2]))
		}
	}
	for _, input := range hsInput.FindAllString(form, -1) {
		have := map[string]string{}
		for _, m := range hsAttr.FindAllStringSubmatch(input, -1) {
			have[m[1]] = html.UnescapeString(m[2])
		}
		fields.Set(have["name"], have["value"])
	}
	r, _ = do(web.PostForm(action.String(), fields))
	return r.StatusCode
}

func newHSStack(t *testing.T, subnet string) *hsStack {
	t.Helper()
	tmp, err := os.MkdirTemp("", "headscale-auth-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	s := &hsStack{t: t, dir: tmp, state: filepath.Join(tmp, "state"), subnet: subnet}
	for _, d := range []string{"bin", "secrets", "idp", "state/config/caddy", "state/config/router", "state/caddy", "state/dex", "state/headscale", "state/headplane"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The health check reads the fence, which TestAppHeadscaleFence tries out.
	s.write("bin/nft", "#!/bin/sh\necho drop\n")
	s.env = append(os.Environ(), "PATH="+tmp+"/bin:"+os.Getenv("PATH"), "VPN_DIR="+s.state, "COMPOSE_PROJECT_NAME="+strings.ToLower(filepath.Base(tmp)))
	for _, name := range []string{"vpn-auth", "vpn-policy"} {
		s.write(name, hsReplacer(subnet, "/etc/proxcloud-app/secrets", tmp+"/secrets").Replace(hsFile(t, name)))
	}
	// The one for a sign-in that must fail does not try for half a minute.
	s.write("vpn-auth-short", hsReplacer(subnet, "/etc/proxcloud-app/secrets", tmp+"/secrets", "range(30)", "range(5)").Replace(hsFile(t, "vpn-auth")))
	return s
}

func (s *hsStack) write(name, content string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o700); err != nil {
		s.t.Fatal(err)
	}
}

// settings has the guest write the settings and takes them over, as the next run of the app would find them.
func (s *hsStack) settings(ctx context.Context, g *guestAgent, form map[string]any, secrets map[string]string, networks ...string) {
	s.t.Helper()
	env := hsEnv(s.t, form, "203.0.113.3", networks...)
	if !hsConfigure(s.t, ctx, g, env, secrets) {
		s.t.Fatal("vpn-auth config")
	}
	for name, secret := range secrets {
		s.write("secrets/"+name, secret)
	}
	for _, name := range []string{"dex", "headscale", "headplane"} {
		if err := os.MkdirAll(filepath.Join(s.state, "config", name), 0o700); err != nil {
			s.t.Fatal(err)
		}
		s.write("state/config/"+name+"/config.yaml", g.run(ctx, "cat /var/lib/proxcloud-vpn/config/"+name+"/config.yaml"))
	}
	s.env = slices.DeleteFunc(s.env, func(v string) bool { return strings.HasPrefix(v, "FORM_") || strings.HasPrefix(v, "ROLE_") })
	for line := range strings.Lines(env) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		s.env = append(s.env, k+"="+strings.Trim(v, "'"))
	}
	s.routed(networks...)
}

// routed records the networks as the router's own script does. vpn-policy status reads them there.
func (s *hsStack) routed(networks ...string) {
	s.t.Helper()
	facts, err := json.Marshal([]any{"10.1.0.4", "10.1.0.1", "203.0.113.3", append([]string{}, networks...)})
	if err != nil {
		s.t.Fatal(err)
	}
	s.write("state/config/router/routes.json", string(facts))
}

func (s *hsStack) compose() {
	s.t.Helper()
	s.write("compose.yaml", hsFile(s.t, "compose.yaml"))
	var stack map[string]any
	if err := json.Unmarshal([]byte(s.must("docker", "compose", "config", "--format", "json")), &stack); err != nil {
		s.t.Fatal(err)
	}
	services := stack["services"].(map[string]any)
	self, ca := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), filepath.Join(s.dir, "ca.pem")+":/ca.pem:ro"
	at := func(n int, names ...string) map[string]any {
		return map[string]any{"default": map[string]any{"ipv4_address": s.subnet + fmt.Sprint(n), "aliases": append([]string{}, names...)}}
	}
	trust := map[string]any{"SSL_CERT_FILE": "/ca.pem", "NODE_EXTRA_CA_CERTS": "/ca.pem", "DEX_CONFIG_DISALLOW_UNKNOWN_FIELDS": "true"}
	edit := func(name string, n int, more map[string]any) {
		v := services[name].(map[string]any)
		delete(v, "ports")
		v["networks"] = at(n)
		maps.Copy(v, more)
	}
	// The user of the test owns the files, and each service runs as that user without any capability.
	edit("dex", 3, map[string]any{"user": self, "environment": trust})
	edit("headscale", 4, map[string]any{"user": self, "environment": trust})
	edit("headplane", 5, map[string]any{"user": self, "environment": trust})
	for _, name := range []string{"dex", "headscale", "headplane"} {
		v := services[name].(map[string]any)
		v["volumes"] = append(v["volumes"].([]any), ca)
	}
	edit("caddy", 2, map[string]any{"user": self, "networks": at(2, hsHost, hsIDP), "cap_add": []string{}, "sysctls": map[string]any{"net.ipv4.ip_unprivileged_port_start": "0"}})
	services["idp"] = map[string]any{"image": services["dex"].(map[string]any)["image"], "user": self, "networks": at(7),
		"entrypoint": []string{"/usr/local/bin/dex", "serve", "/etc/dex/config.yaml"}, "volumes": []string{filepath.Join(s.dir, "idp") + ":/etc/dex:ro"}}
	for i, name := range []string{"router", "alice", "bob", "mallory", "manual"} {
		services[name] = map[string]any{"image": services["router"].(map[string]any)["image"], "networks": at(10 + i), "environment": trust,
			"entrypoint": []string{"tailscaled", "--no-logs-no-support", "--tun=userspace-networking", "--statedir=/tmp/state"}, "tmpfs": []string{"/tmp"}, "volumes": []string{ca}}
	}
	stack["networks"] = map[string]any{"default": map[string]any{"internal": true, "ipam": map[string]any{"config": []any{map[string]any{"subnet": s.subnet + "0/24", "gateway": s.subnet + "1"}}}}}
	raw, err := json.Marshal(stack)
	if err != nil {
		s.t.Fatal(err)
	}
	s.write("isolated.json", string(raw))
	s.env = append(s.env, "COMPOSE_FILE=isolated.json")
	for _, v := range services {
		image := v.(map[string]any)["image"].(string)
		if exec.Command("docker", "image", "inspect", image).Run() != nil {
			s.must("docker", "pull", "-q", image)
		}
	}
	s.t.Cleanup(func() {
		c := exec.Command("docker", "compose", "down", "-v", "--timeout", "1")
		c.Dir, c.Env = s.dir, s.env
		if out, err := c.CombinedOutput(); err != nil {
			s.t.Errorf("remove the stack: %v %s", err, out)
		}
	})
}

// The whole sign-in against the pinned Dex, Headscale and Headplane, with another Dex as the customer's provider.
func TestAppHeadscaleSignIn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	subnet := fmt.Sprintf("198.19.%d.", 1+rand.IntN(254))
	g := headscaleSetup(t, ctx, subnet)
	s := newHSStack(t, subnet)
	nets := []string{"10.1.0.0/24", "10.2.0.0/24"}
	oidc := map[string]any{"signIn": "oidc"}
	s.settings(ctx, g, oidc, hsSecrets, nets...)
	s.compose()

	cert := lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(time.Hour), hsHost, hsIDP)
	s.write("ca.pem", cert.Root)
	s.write("state/config/caddy/tls.crt", cert.Chain)
	s.write("state/config/caddy/tls.key", cert.Key)
	s.write("state/connect.html", "")
	s.write("state/config/caddy/Caddyfile", `{
    admin off
}
`+hsHost+` {
    tls /etc/caddy/tls.crt /etc/caddy/tls.key
    handle /dex/* {
        reverse_proxy dex:5556
    }
    handle /admin* {
        respond 404
    }
    reverse_proxy headscale:8080
}
`+hsIDP+` {
    tls /etc/caddy/tls.crt /etc/caddy/tls.key
    reverse_proxy idp:5556
}
`)
	people := []map[string]any{}
	for _, name := range []string{"alice", "bob", "mallory"} {
		hash, err := bcrypt.GenerateFromPassword([]byte(name), bcrypt.DefaultCost) // Dex takes no less
		if err != nil {
			t.Fatal(err)
		}
		people = append(people, map[string]any{"email": name + "@example.org", "username": name, "userID": name, "hash": string(hash)})
	}
	idp, _ := json.Marshal(map[string]any{"issuer": "https://" + hsIDP, "storage": map[string]any{"type": "memory"}, "web": map[string]any{"http": "0.0.0.0:5556"},
		"oauth2": map[string]any{"skipApprovalScreen": true}, "enablePasswordDB": true, "staticPasswords": people,
		"staticClients": []any{map[string]any{"id": "vpn", "name": "VPN", "secret": hsSecrets["clientSecret"], "redirectURIs": []string{"https://" + hsHost + "/dex/callback"}}}})
	s.write("idp/config.yaml", string(idp))

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(cert.Root))
	s.web = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, subnet+"2:443")
		}}}
	discovery := func(host string) func() bool {
		return func() bool {
			r, err := s.web.Get("https://" + host + "/.well-known/openid-configuration")
			if err != nil {
				return false
			}
			r.Body.Close()
			return r.StatusCode == http.StatusOK
		}
	}
	s.must("docker", "compose", "up", "-d", "caddy", "idp")
	s.until("the provider", discovery(hsIDP))
	restart := func() {
		t.Helper()
		s.must("docker", "compose", "up", "-d", "--force-recreate", "--timeout", "1", "dex")
		s.until("Dex", discovery(hsHost+"/dex"))
		s.must("docker", "compose", "up", "-d", "--force-recreate", "--timeout", "1", "headscale")
		s.until("Headscale", func() bool {
			_, err := s.run(5*time.Second, "", "docker", "compose", "exec", "-T", "headscale", "/ko-app/headscale", "health")
			return err == nil
		})
	}
	restart()
	s.script(20*time.Second, "vpn-auth", "revoke", true) // no device yet
	s.script(20*time.Second, "vpn-policy", "seed", true)

	// The dashboard: nobody has it yet, and the provider's people do not get to it.
	s.script(20*time.Second, "vpn-auth", "health", false)
	s.write("state/config/headplane/api-key", strings.TrimSpace(s.headscale("apikeys", "create", "--expiration", "1h")))
	s.must("docker", "compose", "up", "-d", "headplane")
	ask := url.Values{"client_id": {"headplane"}, "redirect_uri": {"https://" + hsHost + "/admin/oidc/callback"}, "response_type": {"code"}, "scope": {"openid"}, "state": {"state-of-the-test"}}
	still := *s.web
	still.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for path, want := range map[string]bool{"oidc": false, "local": true} {
		r, err := still.Get("https://" + hsHost + "/dex/auth/" + path + "?" + ask.Encode())
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if ok := r.StatusCode == http.StatusFound; ok != want {
			t.Errorf("the dashboard by way of %s: status %d", path, r.StatusCode)
		}
	}
	s.script(50*time.Second, "vpn-auth", "owner", true)
	s.script(50*time.Second, "vpn-auth", "owner", true)
	apiKey, err := os.ReadFile(filepath.Join(s.dir, "state/config/headplane/api-key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, works := range []bool{false, true} { // with a key Headscale does not know, and with its own again
		key, script := string(apiKey), "vpn-auth"
		if !works {
			key, script = "hskey-api-not-one-that-was-issued", "vpn-auth-short"
		}
		s.write("state/config/headplane/api-key", key)
		s.must("docker", "compose", "up", "-d", "--force-recreate", "--timeout", "1", "headplane")
		s.script(50*time.Second, script, "owner", works)
	}
	s.script(20*time.Second, "vpn-auth", "health", true)

	// Who is on the list joins; who is not gets no device.
	s.must("docker", "compose", "up", "-d", "router", "alice", "bob", "mallory", "manual")
	key := func(args ...string) string {
		t.Helper()
		var issued struct{ Key string }
		if err := json.Unmarshal([]byte(s.headscale(append([]string{"preauthkeys", "create", "--output", "json"}, args...)...)), &issued); err != nil {
			t.Fatal(err)
		}
		return issued.Key
	}
	s.device("router", key("--tags", "tag:router"))
	s.script(50*time.Second, "vpn-policy", "approve", true)
	// Nobody has joined, and the rules are the first ones.
	policy := func(want ...string) {
		t.Helper()
		last := ""
		s.until("access rules "+strings.Join(want, ", "), func() bool {
			var got []struct{ CIDR, State string }
			last = s.renewed(20 * time.Second)
			if err := json.Unmarshal([]byte(last), &got); err != nil || len(got) != len(nets) {
				t.Fatalf("%q %v", last, err)
			}
			return got[0].CIDR == nets[0] && got[1].CIDR == nets[1] && got[0].State == want[0] && got[1].State == want[1]
		})
	}
	policy("ready", "ready")
	for person, want := range map[string]int{"alice": 200, "bob": 200, "mallory": 401} {
		if got := s.signIn(s.device(person, ""), person); got != want {
			t.Fatalf("%s: status %d, want %d", person, got, want)
		}
	}
	s.headscale("users", "create", "crew")
	s.device("manual", key("--user", "1"))
	nodes := s.nodes()
	if _, in := nodes["mallory"]; in || len(nodes) != 4 || nodes["bob"].User.Email != "bob@example.org" || !slices.Equal(nodes["router"].Approved, nets) {
		t.Fatalf("devices: %+v", nodes)
	}
	if days := time.Until(time.Unix(nodes["alice"].Expiry.Seconds, 0)).Hours() / 24; days < 89 || days > 90 {
		t.Errorf("alice signs in again after %.1f days", days)
	}
	policy("ready", "ready")

	// When no network is left, nobody reaches anything; the next selection opens it again.
	routes := func(nets ...string) {
		t.Helper()
		s.env = append(s.env, "FORM_NETWORKS="+strings.Join(nets, " "))
		s.routed(nets...)
		s.script(20*time.Second, "vpn-policy", "seed", true)
		s.script(50*time.Second, "vpn-policy", "approve", true)
		if got := s.nodes()["router"].Approved; !slices.Equal(got, nets) {
			t.Errorf("routes %q, want %q", got, nets)
		}
		s.until("the router's filter", func() bool {
			var m struct{ PacketFilter []any }
			if err := json.Unmarshal([]byte(s.exec("router", "tailscale", "debug", "netmap")), &m); err != nil {
				t.Fatal(err)
			}
			return (len(m.PacketFilter) != 0) == (len(nets) != 0)
		})
	}
	routes()
	if got := s.renewed(20 * time.Second); strings.TrimSpace(got) != "[]" {
		t.Errorf("no network: %s", got)
	}
	routes(nets...)
	policy("ready", "ready")

	// Rules changed by hand stay, whatever the settings, and say what they let through.
	const edited = `{"tagOwners":{"tag:router":[]},"acls":[{"action":"accept","src":["bob@example.org","alice@example.org"],"dst":["10.1.0.7:22"]}]} // by hand`
	if _, err := s.run(20*time.Second, edited, "docker", "compose", "exec", "-T", "headscale", "/ko-app/headscale", "policy", "set", "--file", "/dev/stdin"); err != nil {
		t.Fatal(err)
	}
	policy("ready", "no_rule")

	// Bob leaves, and the password is renewed. Alice, the device with a key and the router stay.
	s.script(20*time.Second, "vpn-auth", "revoke", true)
	if s.nodes()["bob"].expired() {
		t.Fatal("bob is still on the list")
	}
	secrets := maps.Clone(hsSecrets)
	secrets["adminPassword"] = "CANARY-another-password"
	s.settings(ctx, g, map[string]any{"signIn": "oidc", "people": "Alice@example.org,alice@example.org", "adminEmail": "other@example.org"}, secrets, nets...)
	restart()
	s.script(40*time.Second, "vpn-auth", "revoke", true)
	s.script(20*time.Second, "vpn-policy", "seed", true)
	s.script(50*time.Second, "vpn-policy", "approve", true)
	if got := s.headscale("policy", "get"); strings.TrimSpace(got) != edited {
		t.Errorf("the edited rules: %s", got)
	}
	for name, n := range s.nodes() {
		if n.expired() != (name == "bob") {
			t.Errorf("%s: expired %t", name, n.expired())
		}
	}
	s.until("bob's device to be out", func() bool { return s.status("bob").BackendState == "NeedsLogin" })
	if got := s.status("alice").BackendState; got != "Running" {
		t.Errorf("alice: %s", got)
	}
	if got := s.signIn(s.device("bob", ""), "bob"); got != http.StatusUnauthorized {
		t.Errorf("bob comes back: %d", got)
	}

	// The Owner is the same account with its new address and password; the old password is over.
	s.script(50*time.Second, "vpn-auth", "owner", true)
	s.script(20*time.Second, "vpn-auth", "health", true)
	s.write("secrets/adminPassword", hsSecrets["adminPassword"])
	s.script(50*time.Second, "vpn-auth-short", "owner", false)

	// When Headscale does not answer, nobody can say that the devices are out: the step fails, and apply has the router
	// stopped by then.
	s.must("docker", "compose", "stop", "--timeout", "1", "headscale")
	s.script(20*time.Second, "vpn-auth", "revoke", false)
	s.script(20*time.Second, "vpn-policy", "status", false)

	if strings.Contains(s.must("docker", "compose", "logs", "--no-color"), "CANARY") {
		t.Error("a log holds a secret")
	}
	settings, err := os.ReadFile(filepath.Join(s.dir, "state/config/dex/config.yaml"))
	if err != nil || strings.Contains(string(settings), "-password") {
		t.Errorf("Dex's settings hold the password itself: %v", err)
	}

	// Every provider's settings are ones the pinned Dex knows, field by field.
	for name, form := range map[string]map[string]any{
		"none": {"signIn": "none"}, "google": {"signIn": "google", "hostedDomain": "example.org", "who": "domain", "mailDomain": "example.org"},
		"microsoft": {"signIn": "microsoft"}, "github": {"signIn": "github", "githubOrg": "an-org"},
	} {
		s.settings(ctx, g, form, hsSecrets, nets...)
		s.must("docker", "compose", "up", "-d", "--force-recreate", "--timeout", "1", "dex")
		s.until("Dex with "+name, discovery(hsHost+"/dex"))
	}
}
