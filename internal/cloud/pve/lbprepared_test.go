package pve

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// preparedGuest is an appliance at the first boot of a clone of an image that carries the packages
// (images/packer/scripts/lb-packages.sh): dpkg has them all, the two units exist and are switched off, nothing runs,
// and HAProxy's config is the package's own.
func preparedGuest(t *testing.T, shell string) (*Service, *lbguesttest.Guest, *lbguesttest.Agent) {
	t.Helper()
	ps, g, a := scriptGuest(t, shell)
	g.Write(haproxyConfig, "global\n")
	g.Stub("disabled", "haproxy\nkeepalived\n")
	g.Stub("socat", "Success=1\n")
	g.Listen("203.0.113.10:80", "203.0.113.10:443")
	return ps, g, a
}

// stubLines are the lines of a file the guest's commands keep (lbguesttest: apt-calls, systemctl-calls).
func stubLines(g *lbguesttest.Guest, file string) []string {
	raw, _ := os.ReadFile(g.Path("stub/" + file))
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(raw)), " ", "_"))
}

// The image and the product's install lines name the same packages. The ready checks ask dpkg for those of the
// install lines: an image that lacks one of them is not ready, and every appliance made from it takes the slow
// install without anybody seeing why. A package added to an install line must go into the image's script too.
func TestPreparedImageCarriesEveryPackage(t *testing.T) {
	script, err := os.ReadFile("../../../images/packer/scripts/lb-packages.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^PACKAGES="([a-z0-9 .+-]+)"$`).FindSubmatch(script)
	if m == nil || !bytes.Contains(script, []byte("\napt-get -y -qq install $PACKAGES\n")) {
		t.Fatal("the image's script does not install one list named PACKAGES")
	}
	image := strings.Fields(string(m[1]))
	var product []string
	for name, line := range map[string]string{"single": haproxyInstall, "pair": lbPairInstall, "udp": lvsInstall} {
		i := regexp.MustCompile(`apt-get install -y -qq ([^;]+);`).FindStringSubmatch(line)
		if i == nil {
			t.Fatalf("the %s install line names no packages: %s", name, line)
		}
		for _, p := range strings.Fields(i[1]) {
			if !strings.HasPrefix(p, "-") {
				product = append(product, p)
			}
		}
	}
	// The ready checks ask for nothing an install line does not install.
	for name, ready := range map[string]string{"single": haproxyReady, "pair": lbPairReady, "udp": lvsReady} {
		asks := regexp.MustCompile(`(?m)^pkgsettled ([a-z0-9 ]+) &&`).FindStringSubmatch(ready)
		if asks == nil {
			t.Fatalf("the %s ready check names no packages: %s", name, ready)
		}
		for _, p := range strings.Fields(asks[1]) {
			if !slices.Contains(product, p) {
				t.Errorf("the %s ready check asks for %s, which no install line installs", name, p)
			}
		}
	}
	for _, p := range product {
		if !slices.Contains(image, p) {
			t.Errorf("the install lines name %s and images/packer/scripts/lb-packages.sh does not: an appliance of the image would install it at first boot", p)
		}
	}
	// ipvsadm is no install line's: it comes with keepalived as a recommended package, and the image names it (lvsdrift).
	slices.Sort(product)
	if want := append(slices.Compact(product), "ipvsadm"); !slices.Equal(slices.Sorted(slices.Values(image)), slices.Sorted(slices.Values(want))) {
		t.Errorf("the image installs %v, want the install lines' packages and ipvsadm: %v", image, want)
	}
	// Switched off, never masked: the product starts and enables a unit, and cannot start a masked one.
	if !bytes.Contains(script, []byte("\nsystemctl disable --now haproxy.service keepalived.service\n")) || regexp.MustCompile(`(?m)^[^#]*\bmask\b`).Match(script) {
		t.Error("the image's script must switch haproxy and keepalived off, and mask nothing")
	}
}

// The first push to an appliance of a prepared image: no install is started, whether or not the image's own first-boot
// upgrade runs, and HAProxy, which the image has switched off, is started and enabled, so that it is up again after
// the appliance's next boot. The appliance of before, whose unit apt enabled, is asked and gets no "enable": that
// call reloads the guest's systemd. A single appliance and the sandbox entry take the same path (PushHAProxy).
func TestPreparedImageTakesTheFirstPushWithoutAnInstall(t *testing.T) {
	for _, shell := range lbguesttest.Shells() {
		t.Run(shell, func(t *testing.T) {
			ctx := context.Background()
			ps, g, a := preparedGuest(t, shell)
			g.Stub("pgrep", "apt-get\n") // cloud-init's upgrade of the first boot
			if _, err := ps.PushPairHAProxy(ctx, "n1", 100, scriptHAProxy); err != nil {
				t.Fatalf("the first push to an appliance of a prepared image: %v", err)
			}
			if err := ps.PushKeepalived(ctx, "n1", 100, "vrrp_instance lb {\n}\n", "pub0"); err != nil {
				t.Fatalf("keepalived's first push: %v", err)
			}
			if apt := stubLines(g, "apt-calls"); len(apt) != 0 {
				t.Fatalf("an appliance of a prepared image ran apt-get: %v", apt)
			}
			calls := stubLines(g, "systemctl-calls")
			enable, start := slices.Index(calls, "enable_-q_haproxy"), slices.Index(calls, "start_haproxy")
			if enable < 0 || start < 0 || !slices.Contains(calls, "enable_-q_keepalived") {
				t.Fatalf("the first push did not start and enable what the image has switched off: %v", calls)
			}
			if left := stubLines(g, "disabled"); len(left) != 0 {
				t.Fatalf("still switched off after the first pushes: %v", left)
			}
			if raw, _ := os.ReadFile(g.Path(haproxyConfig)); string(raw) != scriptHAProxy {
				t.Fatal("the config was not moved in")
			}
			// From here it is an appliance like any other: the next push asks, and enables nothing.
			g.Unstub("systemctl-calls")
			execs := a.Execs()
			if _, err := ps.PushHAProxy(ctx, "n1", 100, scriptHAProxy); err != nil {
				t.Fatalf("the next push: %v", err)
			}
			if calls := stubLines(g, "systemctl-calls"); slices.ContainsFunc(calls, func(c string) bool { return strings.HasPrefix(c, "enable") || strings.HasPrefix(c, "start") }) {
				t.Fatalf("a push to an appliance whose HAProxy is enabled and runs asked systemd to change something: %v", calls)
			}
			if a.Execs() != execs+2 { // the ready check and the apply
				t.Fatalf("the next push ran %d commands, want 2", a.Execs()-execs)
			}
		})
	}
}

// The old way stays, for every image that is not prepared or only half: the install is started, the push is held
// as "installing", and the log says why this appliance is slow and what the operator can do. "Half" is an image
// whose build was not the script's (which refuses such a template itself): a package missing, one dpkg never
// configured, a unit that is not there. dpkg at work on a package is not an install to start: that waits.
func TestUnpreparedImageInstallsAndSaysWhy(t *testing.T) {
	_, flockErr := exec.LookPath("flock")
	cases := []struct {
		name    string
		prepare func(g *lbguesttest.Guest)
		want    error
	}{
		{"a template of before, no package", func(g *lbguesttest.Guest) {
			for _, p := range []string{"haproxy", "socat", "keepalived"} {
				g.Stub("dpkg-"+p, "\n")
			}
		}, ErrLBInstalling},
		{"an image with HAProxy and no keepalived", func(g *lbguesttest.Guest) { g.Stub("dpkg-keepalived", "\n") }, ErrLBInstalling},
		{"a package dpkg never configured", func(g *lbguesttest.Guest) { g.Stub("dpkg-haproxy", "install ok half-configured\n") }, ErrLBInstalling},
		{"a package without its unit", func(g *lbguesttest.Guest) { g.Stub("no-unit", "keepalived.service\n") }, ErrLBInstalling},
		{"dpkg at work on a package", func(g *lbguesttest.Guest) {
			g.Stub("dpkg-haproxy", "install ok unpacked\n")
			g.Stub("pgrep", "dpkg\n")
		}, ErrLBPackageBusy},
	}
	for _, shell := range lbguesttest.Shells() {
		for _, c := range cases {
			t.Run(shell+"/"+c.name, func(t *testing.T) {
				var log bytes.Buffer
				before := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
				defer slog.SetDefault(before)
				ps, g, a := preparedGuest(t, shell)
				c.prepare(g)
				_, err := ps.PushPairHAProxy(context.Background(), "n1", 100, scriptHAProxy)
				if !errors.Is(err, c.want) || !errors.Is(err, ErrLBNotReady) {
					t.Fatalf("the push answered %v, want %v", err, c.want)
				}
				if len(a.Writes) != 0 {
					t.Fatalf("a push that was held wrote %v", a.Writes)
				}
				installing := c.want == ErrLBInstalling
				if said := strings.Contains(log.String(), "does not carry the load balancer's packages") && strings.Contains(log.String(), "vm=100") &&
					strings.Contains(log.String(), "publish a current one"); said != installing {
					t.Fatalf("the log says why the appliance is slow: %t, want %t\n%s", said, installing, log.String())
				}
				if installing && (LBHoldClass(err) != "installing" || !strings.Contains(err.Error(), "its image does not carry that") || !strings.Contains(err.Error(), "takes minutes")) {
					t.Fatalf("the reason a tenant reads does not say why it takes long: %v", err)
				}
				if flockErr != nil {
					return // no flock on this machine: the install line itself did not run
				}
				apt := stubLines(g, "apt-calls")
				if want := []string{"update_-qq", "install_-y_-qq_haproxy_socat_keepalived_iproute2"}; installing && !slices.Equal(apt, want) {
					t.Fatalf("the install ran apt-get %v, want %v", apt, want)
				}
				if !installing && len(apt) != 0 {
					t.Fatalf("a push that waits for dpkg ran apt-get: %v", apt)
				}
			})
		}
	}
}

// Two orders at once. Twenty questions to one appliance of a prepared image at the same moment start no install:
// each is one command, the ready check. And two appliances, as the two of a pair or of two customers' load balancers
// are, take their first push side by side from the same image. (An image without the packages: one install runs,
// whatever asks for another, TestOneInstallAtATime.)
func TestPreparedImageTwoOrdersAtOnce(t *testing.T) {
	for _, shell := range lbguesttest.Shells() {
		t.Run(shell, func(t *testing.T) {
			ctx := context.Background()
			ps, g, a := preparedGuest(t, shell)
			var wg sync.WaitGroup
			errs := make([]error, 20)
			for i := range errs {
				wg.Add(1)
				go func() { defer wg.Done(); errs[i] = ps.lbReady(ctx, "n1", 100, lbPairReady, lbPairInstall) }()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil || a.Execs() != len(errs) || len(stubLines(g, "apt-calls")) != 0 {
				t.Fatalf("twenty questions at once: %v, %d commands, apt-get %v", err, a.Execs(), stubLines(g, "apt-calls"))
			}
			ps2, g2, _ := preparedGuest(t, shell)
			for i, p := range []*Service{ps, ps2} {
				wg.Add(1)
				go func() { defer wg.Done(); _, errs[i] = p.PushPairHAProxy(ctx, "n1", 100, scriptHAProxy) }()
			}
			wg.Wait()
			if errs[0] != nil || errs[1] != nil {
				t.Fatalf("two first pushes side by side: %v, %v", errs[0], errs[1])
			}
			for _, guest := range []*lbguesttest.Guest{g, g2} {
				if raw, _ := os.ReadFile(guest.Path(haproxyConfig)); string(raw) != scriptHAProxy || len(stubLines(guest, "apt-calls")) != 0 || slices.Contains(stubLines(guest, "disabled"), "haproxy") {
					t.Fatalf("an appliance of two at once: config moved in %t, apt-get %v, switched off %v", string(raw) == scriptHAProxy, stubLines(guest, "apt-calls"), stubLines(guest, "disabled"))
				}
			}
		})
	}
}
