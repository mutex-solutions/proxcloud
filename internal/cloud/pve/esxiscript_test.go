package pve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestESXiSetupScriptGolden(t *testing.T) {
	for name, disconnect := range map[string]bool{"esxi-connect": false, "esxi-disconnect": true} {
		got, err := ESXiSetupScript(DefaultPlatformTokenID, "vm-source", "host.example.test", "reader@vsphere.local", false, disconnect)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(got, "\n") {
			if bangOutsideSingleQuotes(line) || strings.Contains(line, "\t") {
				t.Errorf("unsafe to paste: %s", line)
			}
		}
		file := filepath.Join("testdata", "setupscript", name+".sh")
		if *updateGolden {
			if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(file)
		if err != nil || string(want) != got {
			t.Errorf("%s: %v, generated:\n%s", file, err, got)
		}
	}
}

// Leave ACLs behind on remove to exercise cleanup even on nodes where pvesm does not do it.
const fakeESXi = `#!/bin/sh
set -eu
case "${0##*/} $*" in
  'pvesh get /storage --output-format json') cat storage; exit ;;
  'pvesh get /access/users --full 1 --output-format json') cat users; exit ;;
  'pveum acl list --output-format json') cat acl; [ ! -s fail-list ]; exit ;;
esac
printf '%s %s\n' "${0##*/}" "$*" >> writes
case "${0##*/} $*" in
  'pvesm add esxi vm-source '*)
    IFS= read -r input
    [ "$input" = 'node input' ]
    echo '[{"storage":"vm-source","type":"esxi","server":"host.example.test","username":"reader"}]' > storage ;;
  'pveum acl modify /storage/vm-source '*)
    [ ! -s fail-grant ]
    kind=user; [ "$4" = --users ] || kind=token
    row=$(printf '{"path":"%s","type":"%s","ugid":"%s","roleid":"%s","propagate":0}' "$3" "$kind" "$5" "$7")
    rows=$(cat acl); rows=${rows%]}; [ "$rows" = '[' ] || rows=$rows,
    echo "$rows$row]" > acl ;;
  'pvesm set vm-source --disable 0'|'pveum acl delete /storage/vm-source '*) ;;
  'pvesm remove vm-source') [ ! -s fail-remove ]; echo '[]' > storage ;;
  *) exit 2 ;;
esac
`

func TestESXiSetupScriptRuns(t *testing.T) {
	for _, bin := range []string{"sh", "perl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("no %s", bin)
		}
	}
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bin := range []string{"pvesm", "pvesh", "pveum"} {
		if err := os.WriteFile(filepath.Join(dir, bin), []byte(fakeESXi), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := func(skip, disconnect bool) string {
		t.Helper()
		s, err := ESXiSetupScript("portal@pve!import", "vm-source", "host.example.test", "reader", skip, disconnect)
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer("/etc/pve/priv/storage/", "./", "/etc/pve/local/qemu-server", ".", "/dev/tty", "./tty").Replace(s)
	}
	connect, skip, disconnect := script(false, false), script(true, false), script(false, true)
	run := func(s string, ok bool, want string) {
		t.Helper()
		write("writes", "")
		cmd := exec.Command("sh")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(s)
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		got, readErr := os.ReadFile(filepath.Join(dir, "writes"))
		if readErr != nil || (err == nil) != ok || string(got) != want || strings.Contains(string(out), "node input") {
			t.Fatalf("%v, %v: %s\nwrites: %s\nwant success=%t, writes: %s", err, readErr, out, got, ok, want)
		}
	}
	write("storage", "[]")
	write("acl", "[]")
	write("tty", "node input\n")
	write("users", "[]")
	run(connect, false, "") // missing portal token
	const users = `[{"userid":"portal@pve","tokens":[{"tokenid":"import"}]},{"userid":"capmox@pve","tokens":[{"tokenid":"capi"}]}`
	const initial = users + `,{"userid":"images@pve"}]`
	write("users", initial)
	write("fail-list", "error after JSON")
	run(connect, false, "")
	write("fail-list", "")
	const add = "pvesm add esxi vm-source --server host.example.test --username reader --content import --disable 1"
	const grants = `pveum acl modify /storage/vm-source --users capmox@pve --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --tokens capmox@pve!capi --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --users images@pve --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --users portal@pve --roles PVEDatastoreAdmin --propagate 0
pveum acl modify /storage/vm-source --tokens portal@pve!import --roles PVEDatastoreAdmin --propagate 0
pvesm set vm-source --disable 0
`
	run(connect, true, add+" --password\n"+grants)
	write("tty", "")
	run(connect, true, "")
	write("users", users+`,{"userid":"images@pve","tokens":[{"tokenid":"packer"}]},
{"userid":"csi@pve","tokens":[{"tokenid":"gateway"},{"tokenid":"other"}]}]`)
	run(connect, true, `pveum acl modify /storage/vm-source --users csi@pve --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --tokens csi@pve!gateway --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --tokens csi@pve!other --roles NoAccess --propagate 0
pveum acl modify /storage/vm-source --tokens images@pve!packer --roles NoAccess --propagate 0
`)
	run(connect, true, "")
	const store = `[{"storage":"vm-source","type":"esxi","server":"host.example.test","username":"reader"}]`
	write("tty", "vm-source\n")
	for _, field := range []string{"esxi", "host.example.test", "reader"} {
		write("storage", strings.Replace(store, field, "other", 1))
		run(connect, false, "")
		run(disconnect, false, "")
	}
	write("storage", strings.Replace(store, "}", `,"port":8443}`, 1))
	run(connect, false, "")
	write("storage", strings.Replace(store, "}", `,"disable":1}`, 1))
	run(connect, true, "") // never re-enable a disabled source
	write("storage", store)
	run(skip, false, "") // TLS settings differ
	write("tty", "wrong\n")
	run(disconnect, false, "")
	write("tty", "vm-source\n")
	if err := os.Mkdir(filepath.Join(dir, "101.conf"), 0o700); err != nil {
		t.Fatal(err)
	}
	run(disconnect, false, "") // unreadable VM configuration
	if err := os.Remove(filepath.Join(dir, "101.conf")); err != nil {
		t.Fatal(err)
	}
	for _, disk := range []string{"scsi0:vm-source:disk", "vmstate: vm-source:state", "unused0: vm-source:disk", "ide2: file=vm-source:disk", "virtio0: local:0,import-from=vm-source:disk"} {
		write("100.conf", disk+"\n")
		run(disconnect, false, "")
	}
	write("100.conf", "scsi0: other-vm-source:disk\nide1: vm-source2:disk\n")
	write("acl", `[{"path":"/storage/vm-source","type":"user","ugid":"other@pve","roleid":"PVEAuditor"},
{"path":"/storage/vm-source","type":"group","ugid":"readers","roleid":"PVEAuditor"},
{"path":"/storage/vm-source","type":"token","ugid":"portal@pve!import","roleid":"PVEDatastoreAdmin"},
{"path":"/storage/vm-source2","type":"user","ugid":"keep@pve","roleid":"NoAccess"}]`)
	write("fail-remove", "yes")
	run(disconnect, false, "pvesm remove vm-source\n") // no ACL cleanup on failure
	write("fail-remove", "")
	run(disconnect, true, `pvesm remove vm-source
pveum acl delete /storage/vm-source --users other@pve --roles PVEAuditor
pveum acl delete /storage/vm-source --groups readers --roles PVEAuditor
pveum acl delete /storage/vm-source --tokens portal@pve!import --roles PVEDatastoreAdmin
`)
	run(disconnect, false, "") // already removed: do not touch permissions
	write("tty", "node input\n")
	run(connect, false, "") // orphaned permissions
	write("users", initial)
	write("acl", "[]")
	run(skip, true, add+" --skip-cert-verification 1 --password\n"+grants)
	write("storage", "[]")
	write("acl", "[]")
	write("fail-grant", "yes")
	first, _, _ := strings.Cut(grants, "\n")
	run(connect, false, add+" --password\n"+first+"\n") // never enable after a failed grant
	write("storage", "[]")
	write("vm-source.pw", "")
	run(connect, false, "")
}

func TestESXiSetupScriptInputs(t *testing.T) {
	for _, bad := range []string{"", "-option", "x y", "x'", "x\"", "a;b", "x\nid", "x\n", "x`id`", "$(id)", "x$USER", "a/b", "a!b", "a\x00b", "ä", strings.Repeat("x", 129)} {
		for i := range 4 {
			args := []string{DefaultPlatformTokenID, "vm-source", "host.example.test", "reader"}
			args[i] = bad
			for _, disconnect := range []bool{false, true} {
				if s, err := ESXiSetupScript(args[0], args[1], args[2], args[3], false, disconnect); err == nil || s != "" {
					t.Errorf("accepted %q at %d", bad, i)
				}
			}
		}
	}
	for _, host := range []string{"host:443", "guest@host", "host..test", "a-.test", "host.%eth0", "fe80::1%eth0", "192.0.2.999", strings.Repeat("x", 64) + ".test", strings.Repeat("xy.", 85) + "test"} {
		if _, err := ESXiSetupScript(DefaultPlatformTokenID, "vm-source", host, "reader", false, false); err == nil {
			t.Errorf("accepted host %q", host)
		}
	}
	for _, store := range []string{"a", "src-", "src.", "src_", strings.Repeat("a", 65)} {
		if _, err := ESXiSetupScript(DefaultPlatformTokenID, store, "host", "reader", false, false); err == nil {
			t.Errorf("accepted storage ID %q", store)
		}
	}
	for _, token := range []string{CAPITokenID, CSITokenID, "csi@pve!other", "images@pve!packer"} {
		if _, err := ESXiSetupScript(token, "vm-source", "host", "reader", false, false); err == nil {
			t.Errorf("portal user also holds NoAccess: %s", token)
		}
	}
	for _, host := range []string{"esx-1", "192.0.2.2", "2001:db8::2"} {
		s, err := ESXiSetupScript(DefaultPlatformTokenID, "vm-source", host, `DOMAIN\reader`, true, false)
		if err != nil || !strings.Contains(s, "'"+host+"'") || !strings.Contains(s, `'DOMAIN\reader'`) ||
			!strings.Contains(s, "only enable on fully trusted networks") || !strings.Contains(s, "--skip-cert-verification 1") {
			t.Errorf("skip check for %s: %v\n%s", host, err, s)
		}
	}
}
