//go:build integration && guest

package integration

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// An appliance made from an image that carries the load balancer's packages. The image's own build script
// (images/packer/scripts/lb-packages.sh) runs in a real guest of each distribution, as Packer runs it, and the
// product's own pushes then reach that guest through the guest agent API. Shown, with the distribution's systemd,
// dpkg, HAProxy and keepalived:
//
//   - the script leaves every package installed, both services switched off and nothing listening, which is what a
//     customer's server made from the same image gets, also after the package's own setup script ran again;
//   - after a boot, which is a clone's first one, the first push of each kind is taken at once: no install is started
//     and dpkg does nothing (TestLBApplianceServesWhatIsRecorded shows the same pushes held for an install where
//     the image has no package);
//   - the pushes start and enable both services, and after the next boot they run by themselves and serve what was
//     pushed, also where the image does not have the unit of its own that starts HAProxy at boot (a site's own image
//     with the packages in it);
//   - an appliance that a portal before v0.20.0 loaded, whose apply starts HAProxy and leaves the unit switched off,
//     has HAProxy up after a boot too: the image's unit starts it, because the configuration is a portal's (it has
//     the line every portal writes into its defaults). That holds after a change that failed and went back, which
//     leaves no backup file behind;
//   - on a customer's server that unit is skipped and has not failed, with the package's configuration and with one
//     of the customer's own, also where a file haproxy.cfg.old lies beside it.
func TestLBApplianceOfAPreparedImage(t *testing.T) {
	script, err := os.ReadFile("../../images/packer/scripts/lb-packages.sh")
	if err != nil {
		t.Fatal(err)
	}
	const packages = "haproxy socat keepalived iproute2 nftables ipvsadm"
	for _, image := range []string{"debian:trixie", "ubuntu:26.04"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			var ctx context.Context
			g := &guestAgent{t: t, runs: map[int]*guestRun{}}
			step, end := g.steps(&ctx)
			defer end()
			step("0 the guest boots", 6*time.Minute)
			// The image as a cloud image has it, with systemd as PID 1 and sshd, and none of the packages installed.
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image:      lbInstallGuest(image),
					Cmd:        lbInit("systemd-sysv", "procps", "openssh-server"),
					Privileged: true,
					Tmpfs:      map[string]string{"/run": "", "/run/lock": ""},
				},
				Started: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Terminate(context.Background()) })
			g.c = c
			g.booted(ctx)
			boot := func(when string) {
				t.Helper()
				if err := c.Stop(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if err := c.Start(ctx); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
					if code, out, _ := g.sh(ctx, "reboot", "systemctl", "is-system-running"); code == 0 || strings.TrimSpace(out) == "degraded" {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("systemd did not come up %s", when)
					}
				}
			}
			// What a server made from the image runs of the load balancer's: nothing.
			const off = "haproxy=disabled/inactive keepalived=disabled/inactive listens= processes="
			units := func() string {
				return g.run(ctx, `for u in haproxy keepalived; do printf '%s=%s/%s ' $u "$(systemctl is-enabled $u 2>/dev/null)" "$(systemctl is-active $u 2>/dev/null)"; done
printf 'listens=%s processes=%s' "$(`+lbListening+`)" "$(pgrep -x 'haproxy|keepalived' | wc -l | sed 's/^0$//')"`)
			}
			// What dpkg says its installed packages take, in KiB: a container's root is a layer on the host's disk, and df
			// there counts every other container too.
			installed := func() string {
				return g.run(ctx, `dpkg-query -W -f='${db:Status-Abbrev} ${Installed-Size}\n' | awk '$1=="ii"{n+=$2} END{print n+0}'`)
			}

			step("1 the image's script", 6*time.Minute)
			if got := g.run(ctx, `dpkg-query -W -f='${Package} ${Status}\n' `+packages+` 2>/dev/null | grep -E '^(haproxy|socat|keepalived|nftables|ipvsadm) .* installed$' || true`); got != "" {
				t.Fatalf("the guest has what the image's script installs, and the script would show less:\n%s", got)
			}
			if err := c.CopyToContainer(ctx, script, "/root/lb-packages.sh", 0o644); err != nil {
				t.Fatal(err)
			}
			before := installed()
			if code, out, stderr := g.sh(ctx, "image", "sh", "-eu", "/root/lb-packages.sh"); code != 0 {
				t.Fatalf("the image's script: exit %d\n%s\n%s%s", code, out, stderr, g.mirror(ctx))
			}
			t.Logf("the packages and what they depend on took %s KiB by dpkg's count, on top of %s KiB (a cloud image has more of it already than this guest, so there it is less); %s; %s; nftables.service is %s",
				g.run(ctx, "echo $(( "+installed()+" - "+before+" ))"), before,
				g.run(ctx, "haproxy -v | head -1"), g.run(ctx, "keepalived --version 2>&1 | head -1"), g.run(ctx, "systemctl is-enabled nftables 2>&1 || true"))
			if got := g.run(ctx, `for p in `+packages+`; do [ "$(dpkg-query -W -f='${Status}' $p 2>/dev/null)" = 'install ok installed' ] || printf '%s ' $p; done`); got != "" {
				t.Fatalf("after the image's script dpkg does not have installed: %s", got)
			}
			if got := units(); got != off {
				t.Fatalf("after the image's script: %s, want %s", got, off)
			}
			// The package's own setup script, as an upgrade of the package runs it, leaves a unit that is switched off
			// as it is: a customer's server does not start to run HAProxy with a security update.
			g.run(ctx, "DEBIAN_FRONTEND=noninteractive dpkg-reconfigure haproxy keepalived >/dev/null 2>&1")
			if got := units(); got != off {
				t.Fatalf("after the packages' setup scripts ran again: %s, want %s", got, off)
			}

			step("2 a clone's first boot", 5*time.Minute)
			// The image's unit that starts HAProxy at an appliance's boot: enabled, skipped on a customer's server
			// (its ExecCondition answered "no"), and no unit of the image's has failed. Other units are left out: a
			// container has no terminal, and its getty@tty1 is failed after some boots.
			const bootUnit = "proxcloud-lb-haproxy.service"
			const failed = `systemctl --failed --no-legend --plain | awk '$1 ~ /haproxy|keepalived/{print $1}' | tr '\n' ' '`
			const skipped = "enabled ActiveState=inactive Result=exec-condition failed="
			customer := func(when string) {
				t.Helper()
				boot(when)
				if got := units(); got != off {
					t.Fatalf("%s: %s, want %s", when, got, off)
				}
				if got := g.run(ctx, "printf %s $(systemctl is-enabled "+bootUnit+"); for p in ActiveState Result; do printf ' %s=%s' $p $(systemctl show --value -p $p "+bootUnit+"); done; printf ' failed=%s' \"$("+failed+")\""); got != skipped {
					t.Fatalf("%s at %s: %s, want %s", bootUnit, when, got, skipped)
				}
			}
			customer("the first boot of a server made from the image")
			// The customer keeps a backup beside the package's configuration, under the name a portal's apply uses.
			g.run(ctx, "cp -p /etc/haproxy/haproxy.cfg /etc/haproxy/haproxy.cfg.old")
			customer("a boot of a customer's server with a file haproxy.cfg.old")
			// And writes a configuration of their own, with a portal's words in another place, and leaves HAProxy off.
			if err := c.CopyToContainer(ctx, []byte("defaults\n\tmode http\n\ttimeout connect 5s\n\ttimeout client 30s\n\ttimeout server 30s\n\nfrontend own\n\tbind 127.0.0.1:8081\n\tdefault_backend own\n\nbackend own\n\tdefault-server inter 3s fall 2 rise 2\n\tserver s1 127.0.0.1:9\n"), "/etc/haproxy/haproxy.cfg", 0o644); err != nil {
				t.Fatal(err)
			}
			g.run(ctx, "haproxy -c -q -f /etc/haproxy/haproxy.cfg")
			customer("a boot of a customer's server with a configuration of their own and a file haproxy.cfg.old")
			// From here the guest is an appliance, as cloned from the image.
			g.run(ctx, "mv /etc/haproxy/haproxy.cfg.old /etc/haproxy/haproxy.cfg")
			dpkgLog := g.run(ctx, "sha256sum < /var/log/dpkg.log")
			srv := httptest.NewServer(g)
			defer srv.Close()
			ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			self, err := c.ContainerIP(ctx)
			if err != nil {
				t.Fatal(err)
			}
			const vip = "203.0.113.10"
			keepalived, err := pve.RenderKeepalived(pve.LBKeepalived{RouterID: 42, Self: self, Peer: self[:strings.LastIndexByte(self, '.')] + ".250",
				TenantIface: "eth0", PublicIface: "lo", VIPs: []string{vip}, Prefix: 24, Gateway: "203.0.113.1"})
			if err != nil {
				t.Fatal(err)
			}
			config := pve.RenderHAProxyOn(pve.LBSpec{
				Listeners: []pve.LBListener{{Port: 80, Pool: "web"}},
				Pools: []pve.LBPool{{Name: "web", Protocol: "http", Algorithm: "roundrobin",
					Members: []pve.LBMember{{ServerID: "101", Port: 8080, Weight: 1, Address: "10.0.0.11"}}}},
			}, []string{vip})

			step("3 the first pushes", 3*time.Minute)
			// Each at its first call: an answer of "not ready yet" here is an install or a wait, which this image is for
			// not having.
			started := time.Now()
			if err := ps.PushKeepalived(ctx, "n1", 100, keepalived, "lo"); err != nil {
				t.Fatalf("keepalived's first push to an appliance of the prepared image: %v", err)
			}
			if _, err := ps.PushPairHAProxy(ctx, "n1", 100, config); err != nil {
				t.Fatalf("HAProxy's first push to an appliance of the prepared image: %v", err)
			}
			took := time.Since(started)
			if got := g.run(ctx, lbListening); got != vip+":80" {
				t.Fatalf("after the first push HAProxy listens on %q, want %s:80", got, vip)
			}
			if ok, why, err := ps.HAProxyServing(ctx, "n1", 100, lbSum(config)); err != nil || !ok {
				t.Fatalf("after the first push: serving %v %q %v", ok, why, err)
			}
			if got := g.run(ctx, "sha256sum < /var/log/dpkg.log"); got != dpkgLog {
				t.Fatalf("dpkg was at work during the first pushes:\n%s", g.run(ctx, "tail -n 20 /var/log/dpkg.log"))
			}
			if got := g.run(ctx, "pgrep -x 'apt-get|apt|dpkg' | wc -l"); got != "0" {
				t.Fatalf("a package manager runs after the first pushes: %s", g.run(ctx, "ps -eo pid,args | grep -E 'apt|dpkg'"))
			}
			const on = "haproxy=enabled/active keepalived=enabled/active"
			if got := units(); !strings.HasPrefix(got, on+" ") {
				t.Fatalf("after the first pushes: %s, want %s", got, on)
			}
			if got := g.run(ctx, lbSSHListens); got != "0" {
				t.Fatalf("sshd listens on %s sockets after the first pushes", got)
			}
			t.Logf("both first pushes were taken in %.1f s, with no install", took.Seconds())

			served := func(when, want string) {
				t.Helper()
				for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(time.Second) {
					ok, why, err := ps.HAProxyServing(ctx, "n1", 100, lbSum(config))
					if err == nil && ok && strings.HasPrefix(units(), want+" ") {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s, with no push: %s, want %s; serving %v %q %v", when, units(), want, ok, why, err)
					}
				}
			}
			step("4 the appliance's next boot", 4*time.Minute)
			// Without the image's unit: what this portal's apply enabled comes up by itself.
			g.run(ctx, "systemctl disable -q "+bootUnit)
			boot("at the appliance's next boot")
			served("after a boot of an appliance this portal loaded, in an image without "+bootUnit, on)

			step("5 the next boot of an appliance of an older portal", 5*time.Minute)
			// A portal before v0.20.0 starts HAProxy and does not enable it: the unit is as the image has it, switched
			// off, and HAProxy runs.
			const older = "haproxy=disabled/active keepalived=enabled/active"
			asOlder := func() {
				t.Helper()
				g.run(ctx, "systemctl disable -q haproxy.service")
				if got := units(); !strings.HasPrefix(got, older+" ") {
					t.Fatalf("an appliance as a portal before v0.20.0 leaves it: %s, want %s", got, older)
				}
			}
			g.run(ctx, "systemctl enable -q "+bootUnit)
			asOlder()
			boot("at the next boot of an appliance of an older portal")
			served("after a boot of an appliance that a portal before v0.20.0 loaded", older)
			if got := g.run(ctx, "systemctl show --value -p Result "+bootUnit+"; "+failed); got != "success" {
				t.Fatalf("%s on an appliance, and what of the image's failed at its boot: %q, want success and nothing", bootUnit, got)
			}

			step("6 a change that failed, then a boot", 5*time.Minute)
			// A listener on a port something else holds: HAProxy's check takes the configuration and its reload does
			// not. The apply puts the configuration of before back and answers "not applied"; the backup file is gone
			// with that. The moves are every portal's (cp $F $F.old, mv $F.old $F in haproxyReload); what this portal's
			// apply does besides, enabling the unit, is taken back, as an older portal leaves it.
			g.run(ctx, "systemd-run -q --unit=port-taken socat TCP4-LISTEN:81,fork /dev/null && n=0; until ss -Hltn 'sport = :81' | grep -q .; do n=$((n+1)); [ $n -lt 50 ] || exit 1; sleep 0.1; done")
			refused := pve.RenderHAProxyOn(pve.LBSpec{
				Listeners: []pve.LBListener{{Port: 80, Pool: "web"}, {Port: 81, Pool: "web"}},
				Pools: []pve.LBPool{{Name: "web", Protocol: "http", Algorithm: "roundrobin",
					Members: []pve.LBMember{{ServerID: "101", Port: 8080, Weight: 1, Address: "10.0.0.11"}}}},
			}, []string{vip})
			if _, err := ps.PushPairHAProxy(ctx, "n1", 100, refused); err == nil {
				t.Fatal("a configuration whose port is taken was applied")
			}
			if got := g.run(ctx, "sha256sum < /etc/haproxy/haproxy.cfg | cut -c1-64; ls /etc/haproxy/haproxy.cfg.old 2>/dev/null || :"); got != lbSum(config) {
				t.Fatalf("after a change that failed: the configuration in place and its backup are %q, want the one of before (%s) and no backup", got, lbSum(config))
			}
			g.run(ctx, "systemctl stop port-taken")
			asOlder()
			boot("at the boot after a change that failed, on an appliance of an older portal")
			served("after a change that failed and a boot, on an appliance that a portal before v0.20.0 loaded", older)
		})
	}
}
