package pve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// What the command does to a network is TestWireScript (test/integration), on Proxmox's own ifupdown2.
func TestWireScriptIsSafeToPaste(t *testing.T) {
	s, err := WireScript("pve-1", "vmbr9", "enp65s0f0np0.7", 9000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[ \"${n%%.*}\" = 'pve-1' ]", "\n    bridge-ports enp65s0f0np0.7\n", "\n    mtu 9000\n", "\n        meta ibrname \"vmbr9\" notrack\n", "\nOnCalendar=*:*:0/15\n",
		"\n    pre-up /usr/local/sbin/proxcloud-wire-guard\n    post-up /usr/local/sbin/proxcloud-wire-guard || ip link set vmbr9 down\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
	for i, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "\t") || strings.Contains(l, "@") || bangOutsideSingleQuotes(l) {
			t.Errorf("line %d: %q", i+1, l)
		}
	}
	for what, script := range map[string]string{"command": s, "guard": wireGuard("vmbr9", "eno2"), "undo": wireUndo(t)} {
		if out, err := exec.Command("bash", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("bash -n of the %s: %v %s", what, err, out)
		}
	}
	// the outer script holds the inner one as text: that has its own syntax
	_, inner, _ := strings.Cut(s, "<<'NODE_WIRE'\n")
	inner, _, _ = strings.Cut(inner, "\nNODE_WIRE\n")
	if out, err := exec.Command("bash", "-n", "-c", inner).CombinedOutput(); err != nil {
		t.Errorf("bash -n: %v %s", err, out)
	}

	hostile := []string{"", "x'; id; '", "$(id)", "a b", "a\nid", "-i", "../x", "a\"b", "@BR@", "aaaaaaaaaaaaaaaa"}
	for _, v := range hostile {
		if _, err := WireScript("pve-1", v, "eno2", 1450); err == nil {
			t.Errorf("bridge %q accepted", v)
		}
		if _, err := WireScript("pve-1", "vmbr9", v, 1450); err == nil {
			t.Errorf("port %q accepted", v)
		}
		if _, err := WireScript(v, "vmbr9", "eno2", 1450); err == nil && v != "aaaaaaaaaaaaaaaa" { // a node name may be longer
			t.Errorf("node %q accepted", v)
		}
	}
	if _, err := WireScript("pve-1", "vmbr9", "vmbr9", 1450); err == nil {
		t.Error("the bridge as its own port accepted")
	}
	for _, mtu := range []int{0, 1279, 9217} {
		if _, err := WireScript("pve-1", "vmbr9", "eno2", mtu); err == nil {
			t.Errorf("MTU %d accepted", mtu)
		}
	}
}

func wireUndo(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/metal-a.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(doc), "<!-- metal wire: undo -->\n```sh\n")
	undo, _, ok := strings.Cut(rest, "```\n")
	if !ok {
		t.Fatal("docs/metal-a.md has no undo of the wire")
	}
	return undo
}

// The guard with a fake nft, ip and tc: "loaded" is the table of the kernel, "broken" a rule file that does not load.
func TestWireGuard(t *testing.T) {
	const good = "table bridge proxcloud-wire {\n\tchain prerouting {\n\t\ttype filter hook prerouting priority dstnat; policy accept;\n\t\tmeta ibrname \"vmbr9\" notrack\n\t}\n}\n"
	const down = "ip link set vmbr9 down"
	const load = "nft -f /etc/proxcloud-wire.nft"
	for name, tc := range map[string]struct {
		loaded, file string // what the kernel has, and what it has after a load; file "" = the load fails
		args         []string
		exit         int
		want, not    []string
	}{
		"rule there":            {loaded: good, not: []string{load, down, "action drop"}},
		"missing, loaded":       {file: good, want: []string{load, "tc filter del dev eno2"}, not: []string{down, "action drop"}},
		"other bridge":          {loaded: strings.Replace(good, "vmbr9", "vmbr90", 1), file: good, want: []string{load}, not: []string{down}},
		"accept before it":      {loaded: strings.Replace(good, "\t\tmeta", "\t\taccept\n\t\tmeta", 1), file: good, want: []string{load}, not: []string{down}},
		"after the tracking":    {loaded: strings.Replace(good, "dstnat", "filter", 1), file: good, want: []string{load}, not: []string{down}},
		"load fails":            {exit: 1, want: []string{load, down, "tc filter replace dev eno2 ingress pref 1 protocol all matchall action drop", "logger -s -t proxcloud-wire -p daemon.crit"}},
		"loads the wrong rule":  {file: strings.Replace(good, " notrack", " accept", 1), exit: 1, want: []string{load, down}},
		"VM start, load fails":  {args: []string{"100", "pre-start"}, exit: 1, want: []string{down}},
		"VM start, rule there":  {loaded: good, args: []string{"100", "pre-start"}, not: []string{down}},
		"another phase of a VM": {args: []string{"100", "post-stop"}, not: []string{load, down}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, text string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			write("loaded", tc.loaded)
			write("file", tc.file)
			for _, c := range []string{"ip", "tc", "logger"} {
				write(c, "#!/bin/sh\necho \""+c+" $*\" >> "+dir+"/calls\n")
			}
			write("nft", "#!/bin/sh\necho \"nft $*\" >> "+dir+"/calls; cd "+dir+"\ncase $1 in -f) [ -s file ] && cp file loaded ;; *) [ -s loaded ] && cat loaded ;; esac\n")
			write("calls", "")
			cmd := exec.Command("bash", append([]string{"-c", wireGuard("vmbr9", "eno2"), "guard"}, tc.args...)...)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, _ := cmd.CombinedOutput()
			raw, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			calls := string(raw)
			if got := cmd.ProcessState.ExitCode(); got != tc.exit {
				t.Errorf("exit %d, want %d: %s\n%s", got, tc.exit, out, calls)
			}
			for _, w := range tc.want {
				if !strings.Contains(calls, w) {
					t.Errorf("no %q in\n%s", w, calls)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(calls, w) {
					t.Errorf("%q in\n%s", w, calls)
				}
			}
		})
	}
}
