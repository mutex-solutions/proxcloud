//go:build integration && guest

package integration

import (
	"bufio"
	"context"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
)

func TestAppGuest(t *testing.T) {
	catalog, err := apps.Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"web-server", "wordpress", "valkey", "vpn-tailscale"} {
		if catalog[name] == nil {
			t.Fatalf("%s is missing from the embedded app catalog", name)
		}
	}
	// Only apps with their own guest tests belong here.
	separate := map[string]string{
		"mail": "TestMailTogether in mail-guest runs two servers, nested Docker and several GiB of downloads",
	}
	for name, bundle := range catalog {
		if reason := separate[name]; reason != "" {
			t.Logf("%s: %s", name, reason)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "vpn-tailscale" {
				appGuestTailscale(t, bundle)
				return
			}
			appGuest(t, bundle)
		})
	}
}

func appGuestImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("APP_TEST_IMAGE_DEBIAN")
	if image == "" {
		t.Fatal("build the apps target of test/integration/images/debian-trixie.Dockerfile and set APP_TEST_IMAGE_DEBIAN")
	}
	return image
}

// appGuestCut starts the script and kills it with its package manager while dpkg unpacks, as a power loss or the time
// limit of the unit does. What is left refuses every installation, which is what the next run of the script meets.
func appGuestCut(ctx context.Context, g *guestAgent, script string, unpacked int) {
	g.t.Helper()
	g.run(ctx, `set -eu
setsid sh `+script+` > /root/cut-log 2>&1 &
n=0
until [ "$(grep -c '^Unpacking' /root/cut-log)" -ge `+strconv.Itoa(unpacked)+` ]; do
    n=$((n + 1))
    [ "$n" -lt 3600 ] || { tail -n 20 /root/cut-log; exit 1; }
    sleep 0.05
done
pkill -9 -f "^[a-z/]*sh `+script+`"
pkill -9 -x apt-get || :
pkill -9 -x dpkg || :
sleep 1
rm /root/cut-log
if apt-get install -y curl > /root/cut-check 2>&1 || ! grep -q 'dpkg was interrupted' /root/cut-check; then
    cat /root/cut-check
    exit 1
fi
rm /root/cut-check`)
}

// appGuestHalfUpdate leaves an update that was cut between two packages, of which one needs the same version of the
// other. dpkg has nothing to finish then, and apt-get still refuses every installation. The packages are made here.
func appGuestHalfUpdate(ctx context.Context, g *guestAgent) {
	g.t.Helper()
	g.run(ctx, `set -eu
mkdir -p /var/cut-repo/build/DEBIAN
cd /var/cut-repo
for version in 1 2; do
    for name in one two; do
        printf '%s\n' "Package: cut-$name" "Version: $version" 'Architecture: all' 'Maintainer: Test <test@example.org>' \
            'Description: test' > build/DEBIAN/control
        [ "$name" = one ] || echo "Depends: cut-one (= $version)" >> build/DEBIAN/control
        deb=cut-$name-$version.deb
        dpkg-deb --build build "$deb" >/dev/null
        { cat build/DEBIAN/control; printf '%s\n' "Filename: ./$deb" "Size: $(stat -c %s "$deb")" \
            "SHA256: $(sha256sum "$deb" | cut -d' ' -f1)" ''; } >> Packages
    done
done
echo 'deb [trusted=yes] file:/var/cut-repo ./' > /etc/apt/sources.list.d/cut.list
dpkg -i cut-one-1.deb cut-two-1.deb
dpkg --unpack cut-one-2.deb
dpkg --configure -a
if apt-get install -y curl > /root/cut-check 2>&1 || ! grep -q 'Unmet dependencies' /root/cut-check; then
    cat /root/cut-check
    exit 1
fi
rm /root/cut-check`)
}

func appGuest(t *testing.T, bundle *apps.Bundle) {
	m := bundle.Manifest
	input := map[string]any{}
	var unit, port string
	switch m.Name {
	case "web-server", "wordpress":
		input["hostname"], unit, port = "site.example.org", "nginx", "443/tcp"
		if m.Name == "wordpress" {
			input["title"], input["adminEmail"] = "Guest site", "admin@example.org"
		}
	case "valkey":
		unit, port = "valkey-server", "6379/tcp"
	case "vpn-headscale":
		headscaleGuest(t, bundle)
		return
	default:
		t.Fatalf("add an end-to-end guest fixture for %s", m.Name)
	}
	if len(m.Roles) != 1 || m.Roles[0].Name != "server" {
		t.Fatal("fixture expects one server role")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: appGuestImage(t), Cmd: lbInit("systemd-sysv", "procps", "iproute2"),
			Privileged: true, Tmpfs: map[string]string{"/run": "", "/run/lock": ""},
			ExposedPorts: []string{port},
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	g := &guestAgent{t: t, c: c}
	g.booted(ctx)
	addr, err := c.PortEndpoint(ctx, port, "")
	if err != nil {
		t.Fatal(err)
	}

	const root = "/etc/proxcloud-app"
	const role = "/opt/proxcloud-app/current/server/"
	g.run(ctx, "install -d -m700 "+root+" "+root+"/secrets "+root+"/tls /opt/proxcloud-app /opt/proxcloud-app/current")
	put := func(path, content string) {
		t.Helper()
		if err := c.CopyToContainer(ctx, []byte(content), path, 0o600); err != nil {
			t.Fatalf("could not push %s", path)
		}
	}
	put("/root/app-bundle.tar.gz", string(bundle.Archive))
	g.run(ctx, "tar -xzf /root/app-bundle.tar.gz -C /opt/proxcloud-app/current")

	generated, err := m.Generate(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	facts := apps.Facts{ID: "0123456789ab", Generated: generated} // as a create makes it (appCheck)
	// No address facts: the Valkey subtest must discover its DHCP-style interface address itself.
	var markers []string
	var cert lbcerttest.Cert
	newCertificate := func() {
		t.Helper()
		cert = lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(time.Hour), input["hostname"].(string))
		put(root+"/tls/fullchain.pem", cert.Chain)
		put(root+"/tls/privkey.pem", cert.Key)
		for line := range strings.SplitSeq(strings.TrimSpace(cert.Key), "\n") {
			if !strings.HasPrefix(line, "-----") {
				markers = append(markers, line)
			}
		}
	}
	run := func(reason, script string) (code int, out, stderr string) {
		t.Helper()
		values, form, problems := m.CheckForm(input, nil)
		if len(problems) != 0 {
			t.Fatalf("fixture rejected: %v", problems)
		}
		facts.Values, facts.Reason = values, reason
		env, err := m.Env("server", facts)
		if err != nil {
			t.Fatal(err)
		}
		put(root+"/env", env)
		secrets, _ := m.SecretFiles("server", form, facts.Generated)
		for key, value := range secrets {
			put(root+"/secrets/"+key, value)
			markers = append(markers, value)
		}
		code, out, stderr = g.sh(ctx, "apply", script)
		for _, secret := range markers {
			if strings.Contains(out, secret) || strings.Contains(stderr, secret) {
				t.Fatalf("%s apply exposed a secret", reason)
			}
		}
		return code, out, stderr
	}
	apply := func(reason string) {
		t.Helper()
		code, out, stderr := run(reason, role+"apply")
		if code != 0 {
			t.Fatalf("%s apply: exit %d\n%s\n%s", reason, code, out, stderr)
		}
		if m.Roles[0].Certificate {
			appWaitForTLS(t, ctx, addr, input["hostname"].(string), cert)
		}
	}
	health := func(up bool) {
		t.Helper()
		// Bound the script in the guest, separately from Docker exec overhead.
		bound, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		code, _, _ := g.sh(bound, "health", "timeout", "20s", role+"health")
		if bound.Err() != nil || code < 0 || code >= 124 || (code == 0) != up {
			t.Fatalf("health with service up=%t: exit %d, context %v", up, code, bound.Err())
		}
	}

	if m.Roles[0].Certificate {
		newCertificate()
	}
	if code, _, _ := run("install", "true"); code != 0 { // only the files of a run
		t.Fatalf("exit %d", code)
	}
	appGuestCut(ctx, g, role+"apply", 3)
	if m.Name == "wordpress" {
		// A first run cut after the tables, and one cut before the commit, leave no site. The next run installs it.
		// The cut ends PHP with status 0, as WordPress does when it dies: that must not count as done.
		script, err := appfiles.FS.ReadFile("wordpress/server/apply")
		if err != nil {
			t.Fatal(err)
		}
		program := string(script)
		for _, cut := range []string{"make_db_current_silent();", "exit($wpdb->query('COMMIT')"} {
			at := strings.Index(program, cut)
			if at < 0 {
				t.Fatalf("apply has no %q to cut at", cut)
			}
			if strings.HasSuffix(cut, ";") {
				at += len(cut)
			}
			put("/root/cut-apply", program[:at]+"\nexit;\n"+program[at:])
			g.run(ctx, "chmod 0700 /root/cut-apply")
			if code, out, stderr := run("install", "/root/cut-apply"); code == 0 || !strings.Contains(stderr, "Could not configure the WordPress site.") {
				t.Fatalf("apply cut at %q: exit %d\n%s\n%s", cut, code, out, stderr)
			}
			// Loading WordPress stores empty widget defaults on its own; neither an address nor a user may be left.
			g.run(ctx, `test "$(mariadb -N pcwp_0123456789ab -e "SELECT (SELECT COUNT(*) FROM wp_options WHERE option_name = 'siteurl') + (SELECT COUNT(*) FROM wp_users)")" = 0`)
		}
	}
	apply("install")
	health(true)
	g.run(ctx, "systemctl stop "+unit)
	health(false)
	g.run(ctx, "systemctl start "+unit)
	health(true)

	const content = "App guest content, kept verbatim.\n"
	const changedAdmin = "LocalPasswordChangedByCustomer43"
	var check func()
	switch m.Name {
	case "web-server":
		put("/var/www/site/index.html", content)
		g.run(ctx, "chmod 0644 /var/www/site/index.html")
		check = func() {
			client, base := appHTTPS(t, addr, input["hostname"].(string), cert)
			res, err := client.Get(base + "/")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 200 || string(body) != content {
				t.Fatalf("web server did not serve exact site content (status %d)", res.StatusCode)
			}
		}
	case "wordpress":
		check = func() {
			client, base := appHTTPS(t, addr, input["hostname"].(string), cert)
			appWordPressLogin(t, client, base, changedAdmin, true)
			appWordPressLogin(t, client, base, generated["adminPassword"], false)
			res, err := client.Get(base + "/")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 200 || !strings.Contains(string(body), strings.TrimSpace(content)) || !strings.Contains(string(body), input["title"].(string)) {
				t.Fatalf("WordPress did not serve saved content and current title (status %d)", res.StatusCode)
			}
		}
		client, base := appHTTPS(t, addr, input["hostname"].(string), cert)
		appWordPressLogin(t, client, base, generated["adminPassword"], true)
		appWordPressLogin(t, client, base, changedAdmin, false)
		put("/root/customer-password", changedAdmin)
		markers = append(markers, changedAdmin)
		g.run(ctx, `runuser -u pcwp-0123456789ab -- test ! -w /usr/share/wordpress/wp-login.php &&
runuser -u pcwp-0123456789ab -- php 3</root/customer-password <<'PHP'
<?php
$_SERVER['HTTP_HOST'] = 'site.example.org';
$_SERVER['WORDPRESS_CONFIG'] = 'pcwp-0123456789ab';
require '/usr/share/wordpress/wp-load.php';
if (!WP_HTTP_BLOCK_EXTERNAL || get_option('users_can_register') || !wp_insert_post(['post_title' => 'App guest content, kept verbatim.', 'post_status' => 'publish'])) {
    exit(1);
}
wp_set_password(file_get_contents('php://fd/3'), get_user_by('login', 'admin')->ID);
PHP`)
	case "valkey":
		if reply := appValkey(t, addr, "", "PING"); !strings.HasPrefix(reply, "-NOAUTH ") {
			t.Fatal("Valkey did not require authentication")
		}
		if reply := appValkey(t, addr, generated["password"], "SET check kept"); reply != "+OK" {
			t.Fatal("Valkey did not accept a write")
		}
		check = func() {
			if reply := appValkey(t, addr, facts.Generated["password"], "GET check"); reply != "$4\r\nkept" {
				t.Fatal("Valkey did not retain data")
			}
		}
	}
	check()
	appGuestHalfUpdate(ctx, g)
	apply("update")
	g.run(ctx, `test "$(dpkg-query -W -f='${Version}' cut-two)" = 2`)
	health(true)
	check()

	if m.Roles[0].Certificate {
		newCertificate()
		apply("certificate")
		check()
		input["hostname"] = "changed.example.org"
		newCertificate()
	}
	if m.Name == "wordpress" {
		input["title"], input["adminEmail"] = "Renamed guest site", "editor@example.org"
		facts.Generated, err = m.Generate(generated, []string{"databasePassword"})
	} else if m.Name == "valkey" {
		facts.Generated, err = m.Generate(generated, []string{"password"})
	}
	if err != nil {
		t.Fatal(err)
	}
	apply("settings")
	health(true)
	check()
	if m.Name == "valkey" {
		if reply := appValkey(t, addr, "", "PING"); !strings.HasPrefix(reply, "-NOAUTH ") {
			t.Fatal("Valkey settings removed authentication")
		}
		if reply := appValkey(t, addr, generated["password"], "PING"); !strings.HasPrefix(reply, "-WRONGPASS ") {
			t.Fatal("Valkey still accepts the old password")
		}
		// At a boot the DHCP lease can come after the start of the service.
		g.run(ctx, `set -eu
systemctl stop valkey-server
address=$(ip -4 -o addr show dev eth0 | awk '{ print $4; exit }')
gateway=$(ip -4 route show default | awk '{ print $3; exit }')
ip addr del "$address" dev eth0
systemctl start --no-block valkey-server
sleep 12
ip addr add "$address" dev eth0
ip route add default via "$gateway"
n=0
until systemctl is-active --quiet valkey-server; do
    n=$((n + 1))
    [ "$n" -lt 20 ] || { systemctl status --no-pager valkey-server; exit 1; }
    sleep 1
done`)
		health(true)
		check()
	}
	if len(markers) > 0 {
		appGuestNoSecrets(t, ctx, g, put, markers, m.Name)
	}
}

func appTLS(hostname string, cert lbcerttest.Cert) *tls.Config {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(cert.Root))
	return &tls.Config{RootCAs: roots, ServerName: hostname, MinVersion: tls.VersionTLS12, VerifyConnection: func(state tls.ConnectionState) error {
		if state.PeerCertificates[0].SerialNumber.Cmp(cert.Leaf.SerialNumber) != 0 {
			return fmt.Errorf("guest did not serve the current certificate")
		}
		return nil
	}}
}

func appWaitForTLS(t *testing.T, ctx context.Context, addr, hostname string, cert lbcerttest.Cert) {
	t.Helper()
	// nginx reload signals the master; it can take a moment for the new workers to accept connections.
	dial := tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: appTLS(hostname, cert)}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		conn, err := dial.DialContext(ctx, "tcp", addr)
		if err == nil {
			conn.Close()
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("guest did not serve current TLS configuration: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func appHTTPS(t *testing.T, addr, hostname string, cert lbcerttest.Cert) (*http.Client, string) {
	t.Helper()
	dial := net.Dialer{}
	transport := &http.Transport{
		TLSClientConfig: appTLS(hostname, cert),
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial.DialContext(ctx, "tcp", addr)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}, "https://" + hostname
}

func appWordPressLogin(t *testing.T, client *http.Client, base, password string, want bool) {
	t.Helper()
	login := *client
	login.Jar, _ = cookiejar.New(nil)
	login.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := login.Get(base + "/wp-login.php")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("WordPress login page: status %d", res.StatusCode)
	}
	res, err = login.PostForm(base+"/wp-login.php", url.Values{"log": {"admin"}, "pwd": {password}, "testcookie": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	signedIn := false
	for _, cookie := range res.Cookies() {
		signedIn = signedIn || strings.HasPrefix(cookie.Name, "wordpress_logged_in_")
	}
	if signedIn != want || (want && res.StatusCode != 302) || (!want && res.StatusCode != 200) {
		t.Fatalf("WordPress login should succeed=%t: signed in=%t, status=%d", want, signedIn, res.StatusCode)
	}
}

func appValkey(t *testing.T, addr, password, command string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	send := func(line string) string {
		t.Helper()
		if _, err := io.WriteString(c, line+"\r\n"); err != nil {
			t.Fatal(err)
		}
		reply, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(reply, "\r\n")
	}
	if password != "" {
		if reply := send("AUTH default " + password); reply != "+OK" {
			return reply
		}
	}
	reply := send(command)
	if reply == "$4" {
		value, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		reply += "\r\n" + strings.TrimSuffix(value, "\r\n")
	}
	return reply
}

func appGuestNoSecrets(t *testing.T, ctx context.Context, g *guestAgent, put func(string, string), markers []string, name string) {
	t.Helper()
	put("/root/app-test-markers", strings.Join(markers, "\n")+"\n")
	g.run(ctx, `set -eu
patterns=/root/app-test-markers
ps axeww -o args= > /root/app-test-processes
journalctl --no-pager --all -o export > /root/app-test-journal
for file in /root/app-test-processes /root/app-test-journal; do
    if grep -aqFf "$patterns" "$file"; then printf '%s\n' "Secret found in $file"; exit 1; fi
done
if grep -raFqf "$patterns" /var/log; then echo 'Secret found in /var/log'; exit 1; fi
# Search both the guest disk and the tmpfs the services use. Only report readability, not contents.
find / /run -xdev -type f -exec sh -c 'grep -aFlf "$0" "$@" || test "$?" -eq 1' "$patterns" {} + > /root/app-test-files
while IFS= read -r file; do
    stat -c '%U:%G:%a' "$file" | grep -Eq '^root:root:[46]00$' && continue
    case "`+name+`:$file" in
        wordpress:/etc/wordpress/config-pcwp-0123456789ab.php)
            test "$(stat -c '%U:%G:%a' "$file")" = root:pcwp-0123456789ab:640 && continue;;
    esac
    echo 'Secret found in a file without private permissions'; exit 1
done < /root/app-test-files`)
}
