package apps

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

func TestCatalog(t *testing.T) {
	catalog, err := Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	fromDisk, err := Load(os.DirFS("../../apps"))
	if err != nil || !reflect.DeepEqual(catalog, fromDisk) {
		t.Fatalf("embedded apps differ from source or archive is not deterministic: %v", err)
	}
	if b := catalog["web-server"]; b == nil || b.Manifest.CloudNameField() != "hostname" {
		t.Fatal("web-server must offer a cloud name")
	}
	// WordPress has its first password only from the install, so the portal must not show another one.
	if _, err := catalog["wordpress"].Manifest.Generate(nil, []string{"adminPassword"}); err == nil {
		t.Fatal("regenerated the administrator's password of WordPress")
	}
	if _, err := catalog["wordpress"].Manifest.Generate(nil, []string{"databasePassword"}); err != nil {
		t.Fatal(err)
	}
	for name, b := range catalog {
		opened, err := Open(b.Archive)
		if err != nil || !reflect.DeepEqual(opened, b) {
			t.Fatalf("%s: archive does not round trip: %v", name, err)
		}
		for _, role := range b.Manifest.Roles {
			for _, script := range []string{"apply", "health"} {
				path := name + "/" + role.Name + "/" + script
				raw, err := appfiles.FS.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				line, _, _ := strings.Cut(string(raw), "\n")
				if line != "#!/bin/sh" && line != "#!/bin/bash" {
					t.Fatalf("%s: expected sh or bash", path)
				}
				cmd := exec.Command(line[2:], "-n")
				cmd.Stdin = bytes.NewReader(raw)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v: %s", path, err, out)
				}
			}
		}
	}
}

// The portal starts every script with /bin/sh, whatever its first line says. One for bash must start itself again with it
// before it does anything.
func TestBashScriptsLeaveSh(t *testing.T) {
	const again = `[ -n "${BASH_VERSION:-}" ] || exec /bin/bash "$0" "$@"`
	found := 0
	for _, pattern := range []string{"../../apps/*/*/", "testdata/*/*/"} {
		for _, name := range []string{"apply", "health"} {
			paths, err := filepath.Glob(pattern + name)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(string(raw), "#!/bin/bash\n") {
					continue
				}
				found++
				for line := range strings.Lines(string(raw)) {
					if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
						if line != again {
							t.Errorf("%s runs %q with /bin/sh", path, line)
						}
						break
					}
				}
			}
		}
	}
	if found != 4 {
		t.Errorf("%d scripts for bash, want the 4 of the mail server", found)
	}
}

// A run that was cut inside dpkg, by a power loss or the time limit of its unit, leaves dpkg interrupted. The next run of
// every app has to repair that itself, also when each package that it asks for counts as installed, and also when an
// update was cut between two packages that need the same version of each other, which dpkg alone cannot finish.
func TestApplyAfterInterruptedDpkg(t *testing.T) {
	steps := map[string]string{ // the line after the packages of each script
		"web-server/server/apply":    "    site=/var/www/site\n",
		"valkey/server/apply":        "address=$ROLE_SERVER_PRIVATE_IP\n",
		"wordpress/server/apply":     "umask 077\n",
		"mail/mailbox/apply":         "systemctl enable --now docker\n",
		"mail/gateway/apply":         "# Keep any split DNS configuration.",
		"vpn-headscale/server/apply": "jq -e '.bip",
		"vpn-tailscale/router/apply": "# The rules come before the daemon",
	}
	scripts, err := fs.Glob(appfiles.FS, "*/*/apply")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range scripts {
		t.Run(name, func(t *testing.T) {
			raw, err := appfiles.FS.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(raw, []byte("apt-get")) {
				return
			}
			_, step, ok := strings.Cut(string(raw), "export DEBIAN_FRONTEND=noninteractive\n")
			step, _, end := strings.Cut(step, steps[name])
			if !ok || !end || steps[name] == "" {
				t.Fatal("name the line after the packages of this script above")
			}
			g := lbguesttest.New(t)
			g.Stub("dpkg-interrupted", "")
			g.Stub("dpkg-unmet", "")
			g.Write("bin/apt-cache", "#!/bin/sh\necho '  Depends: php8.4-fpm'\n")
			if err := os.Chmod(g.Path("bin/apt-cache"), 0o755); err != nil {
				t.Fatal(err)
			}
			sh := "sh"
			if bytes.HasPrefix(raw, []byte("#!/bin/bash")) {
				sh = "bash"
			}
			run := func(reason, step string) {
				t.Helper()
				exit, _, stderr := g.Run(sh, `set -eu
role=none APP_REASON=`+reason+`
sleep() { :; }
perl() { :; }
fail() { exit 1; }
`+step)
				calls, _ := os.ReadFile(g.Path("stub/apt-calls"))
				for _, left := range []string{"dpkg-interrupted", "dpkg-unmet"} {
					if _, err := os.Stat(g.Path("stub/" + left)); exit != 0 || !os.IsNotExist(err) {
						t.Fatalf("exit %d, %s still there: %t\n%s\n%s", exit, left, err == nil, calls, stderr)
					}
				}
				if !bytes.Contains(calls, []byte("DPkg::Lock::Timeout=600 ")) {
					t.Fatalf("no installation that waits for the package manager:\n%s", calls)
				}
			}
			run("repair", step)
			if name == "mail/gateway/apply" {
				// dpkg itself has nothing unfinished here: only the upgrade meets what is missing.
				_, upgrade, ok := strings.Cut(string(raw), "elif [ \"$APP_REASON\" = update ]; then\n")
				upgrade, _, end := strings.Cut(upgrade, "\nfi\n")
				if !ok || !end {
					t.Fatal("the script has no upgrade")
				}
				g.Stub("dpkg-unmet", "")
				run("update", step+upgrade)
			}
		})
	}
}

func TestWebServerApply(t *testing.T) {
	raw, err := appfiles.FS.ReadFile("web-server/server/apply")
	if err != nil {
		t.Fatal(err)
	}
	const conf = "/etc/nginx/conf.d/proxcloud-app.conf"
	const env = "/etc/proxcloud-app/env"
	g := lbguesttest.New(t)
	g.Write("/etc/nginx/conf.d/other.conf", "# another site\n")
	g.Stub("apt-update-fails", "") // the list lock is released during the first wait
	script := `
waits=0
sleep() {
    waits=$((waits + 1))
    [ "$waits" -lt 30 ] || exit 2  # bound the test even if apply would loop forever
    [ -e stub/hold-lock ] || rm stub/apt-update-fails
}
nginx() { [ "$1" = -t ] && [ ! -e stub/nginx-fails ]; }
` + string(raw)
	host := strings.Repeat("a", 50) + ".example.org"
	g.Write(env, "APP_ID=app-test\nAPP_REASON=install\nFORM_HOSTNAME="+host+"\n")
	if exit, _, stderr := g.Run("sh", script); exit != 0 {
		t.Fatalf("install: exit %d: %s", exit, stderr)
	}
	calls, err := os.ReadFile(g.Path("stub/apt-calls"))
	if err != nil || !bytes.HasPrefix(calls, []byte("update\nupdate\n-o DPkg::Lock::Timeout=600 install ")) {
		t.Errorf("expected a retry before install: %q, %v", calls, err)
	}
	good, err := os.ReadFile(g.Path(conf))
	if err != nil || !bytes.Contains(good, []byte("server_names_hash_bucket_size 512;\nserver {")) || !bytes.Contains(good, []byte("server_name "+host+";")) {
		t.Errorf("missing long host or hash setting in http context: %s, %v", good, err)
	}
	g.Stub("nginx-fails", "")
	g.Unstub("systemctl-calls")
	g.Write(env, "APP_ID=app-test\nAPP_REASON=settings\nFORM_HOSTNAME=new.example.org\n")
	if exit, _, _ := g.Run("sh", script); exit == 0 {
		t.Fatal("accepted a configuration that failed nginx -t")
	}
	if got, err := os.ReadFile(g.Path(conf)); err != nil || !bytes.Equal(got, good) {
		t.Errorf("did not restore the previous site: %s, %v", got, err)
	}
	g.Remove(conf)
	if exit, _, _ := g.Run("sh", script); exit == 0 {
		t.Fatal("accepted a failed first configuration")
	}
	for _, name := range []string{conf, "stub/systemctl-calls"} {
		if _, err := os.Stat(g.Path(name)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s after failed nginx -t: %v", name, err)
		}
	}

	g.Unstub("apt-calls")
	g.Stub("apt-update-fails", "")
	g.Stub("hold-lock", "")
	exit, _, _ := g.Run("sh", script)
	calls, err = os.ReadFile(g.Path("stub/apt-calls"))
	if exit != 1 || err != nil || string(calls) != strings.Repeat("update\n", 30) {
		t.Errorf("expected a bounded failure without install: exit %d, %q, %v", exit, calls, err)
	}
}

func TestBundleLimits(t *testing.T) {
	files := fstest.MapFS{}
	for _, path := range []string{"app.yaml", "server/apply", "server/health"} {
		data, err := appfiles.FS.ReadFile("web-server/" + path)
		if err != nil {
			t.Fatal(err)
		}
		files["web-server/"+path] = &fstest.MapFile{Data: data}
	}
	for _, tc := range []struct {
		path string
		data []byte
		mode fs.FileMode
		want string
	}{
		{"web-server/server/health", nil, 0, "required script"},
		{"web-server/server/link", nil, fs.ModeSymlink, "regular file"},
		{"web-server/server/bad", []byte{0xff}, 0, "UTF-8"},
		{"web-server/else/data", nil, 0, "role directory"},
		{"web-server/server/big", make([]byte, maxFile+1), 0, "64 KiB"},
		{"web-server/app.yaml", bytes.Replace(files["web-server/app.yaml"].Data, []byte("web-server"), []byte("other"), 1), 0, "match the app directory"},
	} {
		copy := maps.Clone(files)
		copy[tc.path] = &fstest.MapFile{Data: tc.data, Mode: tc.mode}
		if _, err := Load(copy); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected %q, got %v", tc.path, tc.want, err)
		}
	}
	for _, tc := range []struct {
		path        string
		kind        byte
		count, size int
		want        string
	}{
		{"/server/file", tar.TypeReg, 1, 0, "relative"},
		{"server/../file", tar.TypeReg, 1, 0, "relative"},
		{"server/link", tar.TypeSymlink, 1, 0, "invalid"},
		{"server/link", tar.TypeLink, 1, 0, "invalid"},
		{"server/file", tar.TypeReg, 1, maxFile + 1, "64 KiB"},
		{"server/file", tar.TypeReg, 5, maxFile, "256 KiB"},
		{"server/file", tar.TypeReg, maxFiles + 1, 0, "64 files"},
		{"server/file", tar.TypeReg, 1, 0, "app.yaml"},
	} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for i := 0; i < tc.count; i++ {
			h := tar.Header{Name: fmt.Sprint(tc.path, i), Typeflag: tc.kind, Size: int64(tc.size), Mode: 0600, Format: tar.FormatUSTAR}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(bytes.Repeat([]byte("a"), tc.size)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(buf.Bytes()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected %q, got %v", tc.path, tc.want, err)
		}
	}
}
