//go:build integration && guest

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// An app's scripts under the guest's own systemd: a push, apply as a unit of its own (its exit code, its time limit, its
// output), health that fails and then answers, and the end that takes the unit and the once secret away. Its name starts
// with TestLB because the shards of go-guest are made of those names.
func TestLBAppScriptsRunInTheGuest(t *testing.T) {
	for _, image := range []string{"debian:trixie", "ubuntu:26.04"} {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image: lbImage(image), Cmd: lbInit("systemd-sysv", "procps"), Privileged: true,
					Tmpfs: map[string]string{"/run": "", "/run/lock": ""},
				},
				Started: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Terminate(context.Background()) })
			g := &guestAgent{t: t, c: c, runs: map[int]*guestRun{}}
			g.booted(ctx)
			const uuid = "6f1a2b3c-0000-4000-8000-000000000100"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); p {
				case "/cluster/resources":
					fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":100,"node":"n1","name":"app","pool":"pc-p1","status":"running"}]}`)
				case "/nodes/n1/qemu/100/status/current":
					fmt.Fprint(w, `{"data":{"status":"running","name":"app"}}`)
				case "/nodes/n1/qemu/100/config":
					fmt.Fprintf(w, `{"data":{"name":"app","smbios1":"uuid=%s"}}`, uuid)
				default:
					g.ServeHTTP(w, r)
				}
			}))
			defer srv.Close()
			ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}

			var buf bytes.Buffer
			z := gzip.NewWriter(&buf)
			w := tar.NewWriter(z)
			for name, text := range map[string]string{
				"server/apply": `. /etc/proxcloud-app/env
echo "out $WHAT $(cat /run/proxcloud-app/once/setup)"; echo err >&2
case $WHAT in slow) sleep 300 ;; bad) exit 3 ;; esac
[ "$(stat -c %a "$0")" = 600 ] || exit 9
touch /var/lib/app-runs
`,
				"server/health": "echo unheard; [ -e /var/lib/app-runs ]\n",
			} {
				if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(text))}); err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write([]byte(text))
			}
			if w.Close() != nil || z.Close() != nil {
				t.Fatal("archive")
			}
			sum := sha256.Sum256(buf.Bytes())
			app := pve.AppGuest{ProjectID: "p1", ServerID: "100", UUID: uuid}
			healthy := func(want bool) {
				t.Helper()
				if ok, err := ps.AppHealth(ctx, app, "server"); ok != want || err != nil {
					t.Fatalf("health: %v %v", ok, err)
				}
			}

			for attempt, tt := range []struct {
				what string
				exit int
			}{{"bad", 3}, {"slow", 124}, {"good", 0}} {
				if err := ps.PushApp(ctx, app, pve.AppPush{Digest: hex.EncodeToString(sum[:]), Archive: buf.Bytes(), Env: "WHAT='" + tt.what + "'\n",
					Once: map[string]string{"setup": "once-" + tt.what}}); err != nil {
					t.Fatal(err)
				}
				healthy(false)
				step := pve.AppStep{Run: "run1", Role: "server", Attempt: attempt, Timeout: 5 * time.Second}
				for range 2 {
					if err := ps.StartApp(ctx, app, step); err != nil {
						t.Fatal(err)
					}
				}
				var r pve.AppResult
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
					if r, err = ps.PollApp(ctx, app, step); err != nil || !r.Known {
						t.Fatalf("%s: %v %v", tt.what, r, err)
					}
					if !r.Running {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s does not end", tt.what)
					}
				}
				if r.Exit != tt.exit || r.Log != "out "+tt.what+" once-"+tt.what+"\nerr\n" {
					t.Errorf("%s: exit %d, output %q", tt.what, r.Exit, r.Log)
				}
				if got := g.run(ctx, "stat -c %a:%U /run/proxcloud-app/log/*"); got != "600:root" {
					t.Errorf("the output file: %s", got)
				}
				if got := g.run(ctx, "journalctl --no-pager | grep -c once-"+tt.what+" || :"); got != "0" {
					t.Errorf("%s lines of the output are in the journal", got)
				}
				for range 2 {
					if err := ps.EndApp(ctx, app, step); err != nil {
						t.Fatal(err)
					}
				}
				if r, err := ps.PollApp(ctx, app, step); r.Known || err != nil {
					t.Errorf("%s: known after its end: %v %v", tt.what, r, err)
				}
				if got := g.run(ctx, "ls /run/proxcloud-app/once /run/proxcloud-app/log/* 2>/dev/null || :"); got != "" {
					t.Errorf("left after the end: %s", got)
				}
			}
			healthy(true)
		})
	}
}
