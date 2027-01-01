//go:build integration && guest

package integration

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// lbBakedImage names, for each distribution an appliance is built from, the variable that holds the image of
// test/integration/images: the distribution's own image with the packages the real-guest tests need already in it.
// CI builds the two once per run and sets both (test.yml), so that no test waits for the distribution's mirror or
// fails with it. Unset, a test runs on the plain image and installs what it needs while it runs, as every test did
// before.
var lbBakedImage = map[string]string{"debian:trixie": "LB_TEST_IMAGE_DEBIAN", "ubuntu:26.04": "LB_TEST_IMAGE_UBUNTU"}

// lbImage answers the image a test runs its guest of distro in: the baked one where its variable names one.
//
// Two tests never ask, because the product's own install on an image that has none of its packages is what they
// show: TestLBApplianceServesWhatIsRecorded (the pair's install line and, at its end, the UDP service's) and
// TestLBSingleApplianceInstalls (the single appliance's line). Their guest is lbInstallGuest's.
func lbImage(distro string) string {
	if image := os.Getenv(lbBakedImage[distro]); image != "" {
		return image
	}
	return distro
}

// lbInstallImage names the variable that holds the guest image of those two tests, and of
// TestLBApplianceOfAPreparedImage, in which the script of the product's own images installs the packages (target "install" of
// test/integration/images): the distribution's image with systemd, procps and sshd installed, as a cloud image has
// them, and the packages of the product's install lines downloaded and not installed. The product's apt-get installs
// them while the test runs, from the mirror when it answers and from the image when it does not, and the test installs
// nothing of its own: an outage of the mirror fails neither test. CI sets both (test.yml). Unset, the plain image, on
// which lbInit installs what the test needs and the product's install needs the mirror. Each test fails when the
// image already has what the product installs, so no image can leave an install line out.
var lbInstallImage = map[string]string{"debian:trixie": "LB_TEST_INSTALL_IMAGE_DEBIAN", "ubuntu:26.04": "LB_TEST_INSTALL_IMAGE_UBUNTU"}

// lbInstallGuest answers the image of a guest of distro in which the product's own install runs.
func lbInstallGuest(distro string) string {
	if image := os.Getenv(lbInstallImage[distro]); image != "" {
		return image
	}
	return distro
}

// lbInstall is the shell that makes sure the guest has packages. Nothing runs when dpkg has them all, which is the
// baked image. On the plain image the missing ones come from the distribution's mirror, in three tries, and a
// failure says "package mirror" under apt's own lines. A baked image that lacks one fails and names the files to add
// it to: it would otherwise install from the mirror again, in every run, unseen.
func lbInstall(packages ...string) string {
	return `m=; for p in ` + strings.Join(packages, " ") + `; do [ "$(dpkg-query -W -f='${Status}' $p 2>/dev/null)" = 'install ok installed' ] || m="$m $p"; done
if [ -n "$m" ]; then
  [ ! -e /etc/proxcloud-lb-test-image ] || { echo "the baked image lacks$m: add it to both files of test/integration/images and build them again" >&2; exit 1; }
  n=1; until apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq $m >/dev/null; do
    [ $n -lt 3 ] || { echo "mirror: apt-get did not install$m in 3 tries: where the lines above are fetch errors, the distribution's package mirror did not answer" >&2; exit 100; }
    n=$((n+1)); sleep 5
  done
fi`
}

// lbInit is the command of a guest that runs systemd as PID 1, with packages in it. No policy-rc.d: on a VM a
// package's postinst starts its service.
func lbInit(packages ...string) []string {
	return []string{"sh", "-c", lbInstall(packages...) + "\nrm -f /usr/sbin/policy-rc.d && exec /sbin/init"}
}

// mirror is the end of the failure message of a step that waited for the product's install, the one thing here
// that needs the distribution's mirror: it says so when the mirror does not answer the guest. (Lists of its own: the
// product's apt-get may hold the lock of the guest's. apt does not make that directory itself, and without it every
// update fails, mirror or no mirror; TestLBSingleApplianceInstalls asks once where the mirror has just answered.)
func (g *guestAgent) mirror(ctx context.Context) string {
	code, out, _ := g.sh(ctx, "mirror", "sh", "-c", "mkdir -p /tmp/lb-mirror-probe/partial && apt-get update -qq -o APT::Update::Error-Mode=any -o Dir::State::lists=/tmp/lb-mirror-probe 2>&1")
	if code != 100 { // apt's own error; anything else, as a step whose time is over, says nothing of the mirror
		return ""
	}
	return "\nmirror: apt-get update fails in the guest: the distribution's package mirror did not answer the product's install, which is not the test's doing\n" + out
}

// booted waits until systemd is up in the guest. A guest whose command ended never comes up: its output says why,
// and holds the word "mirror" when apt could not install (lbInstall).
func (g *guestAgent) booted(ctx context.Context) {
	g.t.Helper()
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(2 * time.Second) {
		if code, out, _ := g.sh(ctx, "boot", "systemctl", "is-system-running"); code == 0 || strings.TrimSpace(out) == "degraded" {
			return
		}
		st, err := g.c.State(ctx)
		if gone := err == nil && !st.Running; gone || lastMinute(ctx) || time.Now().After(deadline) {
			logs := ""
			if r, err := g.c.Logs(ctx); err == nil {
				b, _ := io.ReadAll(io.LimitReader(r, 1<<16))
				logs = string(b)
			}
			why := "in the time it has (5 minutes at most)"
			if gone {
				why = "its command ended"
			}
			g.t.Fatalf("systemd did not come up in the container: %s\n%s", why, logs)
		}
	}
}

// steps gives each step of a test a deadline of its own. next starts a step: *ctx, which the test's calls use, ends
// with that step's bound, so a step that hangs fails under its own name, and a slow one takes nothing from the steps
// after it. Each step that ends is one line of the test's output, written at once: go test's own -timeout, which runs
// no defer, still shows them. The caller defers end: for a test that failed it says what ran in the guest at that
// moment.
//
// A bound is what a hang is told by, not a measure of speed: about twice, or more, what the step takes on a CPU so
// limited that the whole test takes twice its time. A step that needs more has a cause to find first: in December
// 2026 an install of ten minutes was a pile of 150 installs, and the one deadline of the whole test, raised once, named
// whatever step it ran out in.
func (g *guestAgent) steps(ctx *context.Context) (next func(name string, bound time.Duration), end func()) {
	stop := func() {}
	next = func(name string, bound time.Duration) {
		stop()
		c, cancel := context.WithTimeout(context.Background(), bound)
		start := time.Now()
		*ctx, stop = c, func() {
			over := ""
			if c.Err() != nil {
				over = ", its bound is over"
			}
			g.t.Logf("step %s: %.1f s of %s%s", name, time.Since(start).Seconds(), bound, over)
			cancel()
		}
	}
	return next, func() {
		stop()
		if !g.t.Failed() || g.c == nil {
			return
		}
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, out, stderr := g.sh(c, "steps", "sh", "-c", "ps -eo pid,ppid,etimes,stat,wchan:20,args --sort=-etimes | head -n 60; timeout 10 systemctl list-jobs --no-pager")
		g.t.Logf("the guest when the last step failed:\n%s%s", out, stderr)
	}
}

// lastMinute ends a loop that waits for the guest: a timer of the loop's own could outlast the step's, and a minute is
// left for what the failure asks the guest. The push's own answer does not end it: on a context that is over it is "not
// ready yet" as well.
func lastMinute(ctx context.Context) bool {
	end, bound := ctx.Deadline()
	return bound && time.Until(end) < time.Minute
}

// No guest: the bounds themselves.
func TestLBStepsEndTheirLoops(t *testing.T) {
	var ctx context.Context
	step, end := (&guestAgent{t: t}).steps(&ctx)
	defer end()
	step("with time left", 2*time.Minute)
	before := ctx
	if lastMinute(ctx) {
		t.Fatal("a step of two minutes is in its last one at once")
	}
	step("over", time.Nanosecond)
	if before.Err() == nil {
		t.Fatal("the step before goes on")
	}
	ps, err := pve.NewService(pve.Config{APIURL: "http://127.0.0.1:1", TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.PushKeepalived(ctx, "n1", 100, "", "lo"); !errors.Is(err, pve.ErrLBNotReady) || !lastMinute(ctx) {
		t.Fatalf("a push after the step's bound: %v; the loop ends: %t", err, lastMinute(ctx))
	}
	step("the next one", 2*time.Minute)
	if ctx.Err() != nil || lastMinute(ctx) {
		t.Fatal("a step whose bound is over took the time of the next one")
	}
	// The HTTP checks of TestLBApplianceTLS: four minutes, and two are left for the step after them.
	for left, want := range map[time.Duration]time.Duration{12 * time.Minute: 4 * time.Minute, 5 * time.Minute: 3 * time.Minute, time.Minute: -time.Minute} {
		all, stop := context.WithTimeout(context.Background(), left)
		http, cancel := lbHTTPTime(all)
		end, _ := http.Deadline()
		if off := time.Until(end) - want; off > time.Second || off < -10*time.Second || all.Err() != nil || (http.Err() != nil) != (want < 0) {
			t.Errorf("with %s left the HTTP checks end in %s, want %s", left, time.Until(end), want)
		}
		cancel()
		stop()
	}
}
