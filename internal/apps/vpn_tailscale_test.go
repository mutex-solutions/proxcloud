package apps

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// fakeTailscale stands in for the client and its daemon. stub/ts/daemon is what "status" prints. Every command is listed
// in stub/ts/calls with its environment, and prints what no script may pass on. stub/ts/joins-at is the number of the
// "status", counted in stub/ts/reads, from which on somebody has signed the router in, and stub/ts/fails-at that of the one
// that fails.
const fakeTailscale = `T=$R/stub/ts
{ echo "$*"; env | sed 's/^/env /'; } >> "$T/calls"
edit() { jq -c "$@" "$T/daemon" > "$T/daemon.new" && mv "$T/daemon.new" "$T/daemon"; }
if [ "$1" = status ]; then
    echo x >> "$T/reads"
    if [ "$(wc -l < "$T/reads")" = "$(cat "$T/joins-at" 2>/dev/null)" ]; then edit '.BackendState = "Running" | .HaveNodeKey = true | .AuthURL = ""'; fi
    if [ "$(wc -l < "$T/reads")" = "$(cat "$T/fails-at" 2>/dev/null)" ]; then exit 1; fi
    if [ -e "$T/hangs" ]; then exec sleep 30; fi
    cat "$T/daemon"
    if [ -e "$T/stalls" ]; then exec sleep 30; fi
    [ ! -e "$T/fails" ]
    exit
fi
echo CANARY-output
echo CANARY-output >&2
case "$1" in
up)
    key= force=
    for a; do case $a in --auth-key=file:*) key=$(cat "${a#*=file:}");; --force-reauth) force=1;; esac; done
    if [ -n "$key" ]; then
        printf '%s\n' "$key" >> "$T/keys"
        if [ -e "$T/hangs-with-key" ]; then echo $$ > "$T/pid"; exec sleep 30; fi
        if [ -e "$T/links-with-key" ]; then edit '.AuthURL = "https://login.tailscale.com/a/withkey0001"'; exit 1; fi
        [ -e "$T/takes-keys" ] || exit 1
        edit '.BackendState = "Running" | .HaveNodeKey = true | .AuthURL = "" | .Self.ID = "nNEW"'
        exit 0
    fi
    [ ! -e "$T/offline" ] || exit 1
    if [ "$(jq .HaveNodeKey "$T/daemon")" = true ] && [ -z "$force" ]; then exit 1; fi
    sleep 0.3 # an old link is still there for a while
    echo x >> "$T/links"
    edit --arg u "https://login.tailscale.com/a/link$(printf %06d "$(wc -l < "$T/links")")" '.BackendState = "NeedsLogin" | .AuthURL = $u'
    exec sleep 15;;
logout)
    [ ! -e "$T/logout-lost" ] || exit 1
    edit '.BackendState = "NeedsLogin" | .HaveNodeKey = false | .AuthURL = "" | .Self.ID = ""';;
esac`

const (
	tsVirgin  = `{"BackendState":"NeedsLogin","AuthURL":"","Self":{"ID":""}}`
	tsPending = `{"BackendState":"NeedsLogin","AuthURL":"https://login.tailscale.com/a/pending0001","Self":{"ID":""}}`
	tsJoined  = `{"BackendState":"Running","HaveNodeKey":true,"AuthURL":"","Self":{"ID":"nOLD","Online":true}}`
	tsExpired = `{"BackendState":"NeedsLogin","HaveNodeKey":true,"AuthURL":"","Self":{"ID":"nOLD"}}`

	tsOperation = "0b0f3a52-6c1e-4f6e-9d3b-0123456789ab"
	tsOnce      = "/run/proxcloud-app/once/key"
)

// fakeNFT lists the networks of the rules it was given last, or the answer in stub/nft-live.
const fakeNFT = `case "$1" in
-f) cp "$2" "$R/stub/nft-loaded";;
-j) [ "$*" = "-j list set inet proxcloud_vpn networks" ] && [ -e "$R/stub/nft-loaded" ] || exit 1
    if [ -e "$R/stub/nft-live" ]; then exec cat "$R/stub/nft-live"; fi
    sed -n 's/^ *elements = { \(.*\) }$/\1/p' "$R/stub/nft-loaded" | jq -Rn '
        [inputs | split(",")[] | split("/") | {prefix: {addr: .[0], len: (.[1] | tonumber)}}]
        | {nftables: [{metainfo: {}}, {set: ({name: "networks"} + if . == [] then {} else {elem: .} end)}]}';;
*) exit 1;;
esac`

type tsRouter struct {
	*lbguesttest.Guest
	t *testing.T
	m *Manifest
}

func newTSRouter(t *testing.T, daemon string) *tsRouter {
	t.Helper()
	for _, tool := range []string{"jq", "flock"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI", tool)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
	catalog, err := Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	r := &tsRouter{lbguesttest.New(t), t, &catalog["vpn-tailscale"].Manifest}
	files, err := fs.Glob(appfiles.FS, "vpn-tailscale/router/*")
	if err != nil || len(files) == 0 {
		t.Fatalf("no files: %v", err)
	}
	for _, name := range files {
		raw, err := appfiles.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		r.Write("/opt/proxcloud-app/current/router/"+path.Base(name), r.Script(string(raw)))
	}
	for name, body := range map[string]string{
		"tailscale": fakeTailscale,
		"nft":       fakeNFT,
	} {
		r.Write("bin/"+name, "#!/bin/sh\nR='"+r.Path("")+"'\n"+body+"\n")
		if err := os.Chmod(r.Path("bin/"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"etc/apt/keyrings", "etc/apt/sources.list.d", "etc/apt/apt.conf.d", "etc/sysctl.d", "var/lib"} {
		if err := os.MkdirAll(r.Path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.Stub("ts/daemon", daemon)
	return r
}

func (r *tsRouter) read(name string) string {
	raw, _ := os.ReadFile(r.Path(name))
	return string(raw)
}

func (r *tsRouter) script(name string, args ...string) (int, string) {
	r.t.Helper()
	exit, out, stderr := r.Run("sh", `exec sh /opt/proxcloud-app/current/router/`+name+` "$@"`, append([]string{"sh"}, args...)...)
	if strings.Contains(out+stderr, "CANARY") || name != "sign-in" && strings.Contains(out+stderr, "login.tailscale.com/a/") {
		r.t.Fatalf("%s passed on what it must not: %s%s", name, out, stderr)
	}
	return exit, out + stderr
}

// apply runs the script as the platform does, with the key beside it when there is one.
func (r *tsRouter) apply(reason, networks string, input map[string]any) (int, string) {
	r.t.Helper()
	form := map[string]any{"networks": []any{"net1"}}
	for k, v := range input {
		form[k] = v
	}
	values, secrets, problems := r.m.CheckForm(form, nil)
	if len(problems) != 0 {
		r.t.Fatalf("form: %v", problems)
	}
	env, err := r.m.Env("router", Facts{ID: "app-test", Reason: reason, Values: values,
		Prepared: map[string]string{"FORM_NETWORKS": networks, "FORM_PREPARED": fmt.Sprint(values["prepared"])}})
	if err != nil {
		r.t.Fatal(err)
	}
	r.Write("/etc/proxcloud-app/env", env)
	files, once := r.m.SecretFiles("router", secrets, nil)
	if len(files) != 0 {
		r.t.Fatal("the key would stay in the guest")
	}
	if once["key"] != "" {
		r.Write(tsOnce, once["key"])
	}
	return r.script("apply")
}

func (r *tsRouter) applied(reason, networks string, input map[string]any) {
	r.t.Helper()
	if exit, out := r.apply(reason, networks, input); exit != 0 {
		r.t.Fatalf("%s: exit %d: %s", reason, exit, out)
	}
}

// calls are the commands since the last call that change something.
func (r *tsRouter) calls() (calls []string) {
	r.t.Helper()
	all := r.read("stub/ts/calls")
	if strings.Contains(all, "CANARY") {
		r.t.Fatal("a secret is in the arguments or the environment of a command")
	}
	for line := range strings.Lines(all) {
		if !strings.HasPrefix(line, "env ") && !strings.HasPrefix(line, "status ") {
			calls = append(calls, strings.TrimSpace(line))
		}
	}
	r.Remove("stub/ts/calls")
	return calls
}

func (r *tsRouter) want(what string, want ...string) {
	r.t.Helper()
	if got := r.calls(); !slices.Equal(got, want) {
		r.t.Fatalf("%s: commands\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// clean says that no file of the guest holds a secret. The key itself is the platform's to remove.
func (r *tsRouter) clean() {
	r.t.Helper()
	_ = filepath.WalkDir(r.Path(""), func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || name == r.Path(tsOnce) || strings.HasPrefix(name, r.Path("stub/ts")) || strings.HasPrefix(name, r.Path("bin")) {
			return err
		}
		if raw, err := os.ReadFile(name); err != nil || strings.Contains(string(raw), "CANARY") || strings.Contains(string(raw), "login.tailscale.com/a/") {
			r.t.Errorf("%s holds a secret or a link (%v)", name, err)
		}
		return nil
	})
}

func tsUp(networks, rest string) string {
	return "up --reset --accept-dns=false --accept-routes=false --snat-subnet-routes=true --advertise-routes=" + networks + " " + rest
}

func tsSet(networks string) string {
	return "set --accept-dns=false --accept-routes=false --snat-subnet-routes=true --advertise-exit-node=false --advertise-routes=" + networks
}

func TestVPNTailscaleShell(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck is not installed")
	}
	cmd := exec.Command("shellcheck", "-x", "-s", "sh", "common", "apply", "health", "vpn-status", "sign-in")
	cmd.Dir = "../../apps/vpn-tailscale/router"
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestVPNTailscaleForm(t *testing.T) {
	m := newTSRouter(t, tsVirgin).m
	if len(m.Roles) != 1 || m.Roles[0].Public || m.Roles[0].Certificate || len(m.Roles[0].Allow) != 0 || len(m.Records) != 0 || len(m.Result.Logins) != 0 {
		t.Fatal("the router must stay private, without names, certificates, open ports and logins")
	}
	if !reflect.DeepEqual(m.OnceKeys("router"), []string{"key"}) {
		t.Fatalf("the key must be for one run: %v", m.OnceKeys("router"))
	}
	// A whole key is put together here and below, so that no scanner takes this file for a leak.
	for key, accepted := range map[string]bool{
		"tskey-" + "auth-kCANARY-abc": true, "tskey-" + "client-kCANARY-abc": true, "tskey-" + "api-kCANARY-abc": false, "kCANARY": false,
		"tskey-auth-kCANARY?ephemeral=true": false, "tskey-auth-kCANARY\n": false,
	} {
		_, _, problems := m.CheckForm(map[string]any{"networks": []any{"net1"}, "join": "key", "key": key}, nil)
		if (len(problems) == 0) != accepted || strings.Contains(fmt.Sprint(problems), "CANARY") {
			t.Errorf("%q: %v", key, problems)
		}
	}
	old, _, _ := m.CheckForm(map[string]any{"networks": []any{"net1"}}, nil)
	for field, value := range map[string]any{"join": "key", "prepared": true} {
		changed, _, _ := m.CheckForm(map[string]any{"networks": []any{"net1"}, field: value}, nil)
		if len(m.CheckChange(old, changed)) == 0 {
			t.Errorf("%s can change after the install", field)
		}
	}
}

func TestVPNTailscaleSignInAfterInstall(t *testing.T) {
	t.Parallel()
	r := newTSRouter(t, tsVirgin)
	r.applied("install", "10.1.0.0/24 10.2.0.0/16", nil)
	r.want("install", tsUp("10.1.0.0/24,10.2.0.0/16", "--timeout=15s"))
	rules := r.read("stub/nft-loaded")
	if !strings.Contains(rules, "elements = { 10.1.0.0/24,10.2.0.0/16 }") || strings.Count(rules, "policy drop;") != 1 {
		t.Fatalf("rules:\n%s", rules)
	}
	if calls := r.read("stub/apt-calls"); !strings.Contains(calls, "install -y --no-upgrade tailscale\n") {
		t.Fatalf("packages:\n%s", calls)
	}
	if unit := r.read("etc/systemd/system/tailscaled.service.d/proxcloud.conf"); !strings.Contains(unit, "\nEnvironment=TS_NO_LOGS_NO_SUPPORT=true\n") {
		t.Fatalf("the daemon would collect its log, with the link in it:\n%s", unit)
	}
	link := r.read("stub/ts/daemon")

	// The open link survives a change of the networks, and a network that was taken out is not forwarded any more.
	r.applied("settings", "10.2.0.0/16", nil)
	r.want("settings", tsSet("10.2.0.0/16"))
	if rules := r.read("stub/nft-loaded"); strings.Contains(rules, "10.1.0.0") || r.read("stub/ts/daemon") != link {
		t.Fatalf("the old network is still forwarded or the link is gone:\n%s", rules)
	}
	r.applied("settings", "", nil)
	r.want("no network left", tsSet(""))
	if rules := r.read("stub/nft-loaded"); strings.Contains(rules, "elements") || !strings.Contains(rules, "policy drop;") {
		t.Fatalf("no network is left, but something is forwarded:\n%s", rules)
	}
	if exit, _ := r.script("health"); exit != 0 {
		t.Fatal("a router that waits for its sign-in is not healthy")
	}
	r.clean()

	prepared := newTSRouter(t, tsVirgin)
	prepared.applied("install", "10.1.0.0/24", map[string]any{"prepared": true})
	prepared.want("with a rule in the account", tsUp("10.1.0.0/24", "--timeout=15s --advertise-tags=tag:proxcloud"))

	offline := newTSRouter(t, tsVirgin)
	offline.Stub("ts/offline", "")
	if exit, out := offline.apply("install", "10.1.0.0/24", nil); exit != 0 || !strings.Contains(out, "gave no sign-in link") {
		t.Fatalf("without a way out: exit %d: %s", exit, out)
	}
}

// The rules in force count, not the file they came from. nft answers networks that touch as one.
func TestVPNTailscaleHealthOfTheRules(t *testing.T) {
	t.Parallel()
	r := newTSRouter(t, tsVirgin)
	const first, second, both = `{"prefix":{"addr":"10.1.0.0","len":24}}`, `{"prefix":{"addr":"10.1.1.0","len":24}}`, `{"prefix":{"addr":"10.1.0.0","len":23}}`
	for _, tc := range []struct {
		name, networks, live string
		healthy              bool
	}{
		{"as chosen", "10.1.0.0/24 10.9.0.0/16", first + `,{"prefix":{"addr":"10.9.0.0","len":16}}`, true},
		{"another order", "10.9.0.0/16 10.1.0.0/24", first + `,{"prefix":{"addr":"10.9.0.0","len":16}}`, true},
		{"joined to a prefix", "10.1.0.0/24 10.1.1.0/24", both, true},
		{"joined to a range", "10.1.1.0/24 10.1.2.0/24", `{"range":["10.1.1.0","10.1.2.255"]}`, true},
		{"an address", "10.1.0.7/32", `"10.1.0.7"`, true},
		{"none left", "", "", true},
		{"empty", "10.1.0.0/24", "", false},
		{"one is missing", "10.1.0.0/24 10.1.1.0/24", first, false},
		{"one too many", "10.1.0.0/24", first + "," + second, false},
		{"wider", "10.1.0.0/24", both, false},
		{"another", "10.1.0.0/24", second, false},
		{"one that was taken out", "", first, false},
	} {
		r.applied("settings", tc.networks, nil)
		r.Stub("nft-live", `{"nftables":[{"metainfo":{"json_schema_version":1}},{"set":{"family":"inet","name":"networks","elem":[`+tc.live+`]}}]}`)
		if exit, _ := r.script("health"); (exit == 0) != tc.healthy {
			t.Errorf("%s: exit %d, want healthy=%t", tc.name, exit, tc.healthy)
		}
	}
	r.Remove("stub/nft-loaded")
	if exit, _ := r.script("health"); exit == 0 {
		t.Error("healthy without rules")
	}
}

func TestVPNTailscaleKey(t *testing.T) {
	t.Parallel()
	const auth, client = "tskey-" + "auth-kCANARY-abc", "tskey-" + "client-kCANARY-abc"
	authUp := func(r *tsRouter) string { return tsUp("10.1.0.0/24", "--timeout=60s --auth-key=file:"+r.Path(tsOnce)) }
	clientUp := func(r *tsRouter) string { return authUp(r) + ".client --advertise-tags=tag:proxcloud" }
	for _, tc := range []struct {
		name, key, sent string
		prepared        bool
		up              func(*tsRouter) string
	}{
		{"auth key", auth, auth, false, authUp},
		{"auth key and rule", auth, auth, true, authUp}, // the tag is the key's own
		{"client secret", client, client + "?ephemeral=false&preauthorized=true", false, clientUp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := map[string]any{"join": "key", "key": tc.key, "prepared": tc.prepared}
			r := newTSRouter(t, tsVirgin)
			r.Stub("ts/takes-keys", "")
			r.applied("install", "10.1.0.0/24", input)
			r.want("install", tc.up(r))
			if got := r.read("stub/ts/keys"); got != tc.sent+"\n" {
				t.Fatalf("the client read %q", got)
			}
			r.clean()
			// Once it is in, no run joins again, also with the key still there.
			for _, reason := range []string{"install", "settings", "update", "repair"} {
				r.applied(reason, "10.3.0.0/24", input)
				r.want(reason, tsSet("10.3.0.0/24"))
			}
			if !strings.Contains(r.read("stub/ts/daemon"), `"nNEW"`) {
				t.Fatal("the device changed")
			}

			refused := newTSRouter(t, tsVirgin)
			if exit, out := refused.apply("install", "10.1.0.0/24", input); exit != 0 || !strings.Contains(out, "The key was not accepted") {
				t.Fatalf("a refused key: exit %d: %s", exit, out)
			}
			up := tsUp("10.1.0.0/24", "--timeout=15s")
			if tc.prepared {
				up += " --advertise-tags=tag:proxcloud"
			}
			refused.want("a refused key", tc.up(refused), up)
			if exit, _ := refused.script("health"); exit != 0 {
				t.Fatal("a refused key made the router unhealthy")
			}
			refused.clean()

			// The attempt ended with a link. That one stays.
			open := newTSRouter(t, tsVirgin)
			open.Stub("ts/links-with-key", "")
			if exit, out := open.apply("install", "10.1.0.0/24", input); exit != 0 || !strings.Contains(out, "Ready to sign in") {
				t.Fatalf("a key that left a link open: exit %d: %s", exit, out)
			}
			open.want("a key that left a link open", tc.up(open))

			cut := newTSRouter(t, tsVirgin)
			cut.Stub("ts/hangs-with-key", "")
			cut.apply("install", "10.1.0.0/24", map[string]any{"join": "key"}) // writes env, and joins without a key
			cut.Stub("ts/daemon", tsVirgin)
			cut.Write(tsOnce, tc.key)
			cut.calls()
			exit, _, _ := cut.Run("sh", `sh /opt/proxcloud-app/current/router/apply >/dev/null 2>&1 & p=$!
n=0
until [ -s stub/ts/pid ]; do n=$((n + 1)); [ $n -lt 100 ] || exit 99; sleep 0.1; done
kill -TERM $p $(cat stub/ts/pid)
wait $p`)
			if exit != 1 {
				t.Fatalf("a run that was stopped: exit %d", exit)
			}
			cut.clean()
		})
	}

	// The form refuses this one. Should it come all the same, it is not given to the client.
	r := newTSRouter(t, tsVirgin)
	r.Write(tsOnce, "tskey-"+"api-kCANARY-abc")
	r.applied("install", "10.1.0.0/24", map[string]any{"join": "key"})
	r.want("an account's token", tsUp("10.1.0.0/24", "--timeout=15s"))
}

func TestVPNTailscaleNeverJoinsAgain(t *testing.T) {
	t.Parallel()
	for name, daemon := range map[string]string{
		"joined": tsJoined, "expired": tsExpired, "link open": tsPending,
		"starting": strings.Replace(tsJoined, "Running", "Starting", 1),
		"approval": strings.Replace(tsJoined, "Running", "NeedsMachineAuth", 1),
		"stopped":  strings.Replace(tsJoined, "Running", "Stopped", 1),
	} {
		r := newTSRouter(t, daemon)
		r.Stub("ts/takes-keys", "")
		r.applied("repair", "10.1.0.0/24", map[string]any{"join": "key", "key": "tskey-" + "auth-kCANARY-abc"})
		r.want(name, tsSet("10.1.0.0/24"))
		if r.read("stub/ts/daemon") != daemon {
			t.Errorf("%s: the membership changed", name)
		}
	}
	for name, daemon := range map[string]string{
		"nothing": "", "cut": tsVirgin[:40], "twice": tsVirgin + tsVirgin, "another state": `{"BackendState":"Later"}`, "no state": `{"BackendState":"NoState"}`,
		"too long after a whole answer": tsVirgin + strings.Repeat(" ", 300<<10),
		"too long":                      tsVirgin[:len(tsVirgin)-1] + `,"x":"` + strings.Repeat("x", 300<<10) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTSRouter(t, daemon)
			r.Write("bin/sleep", "#!/bin/sh\n") // the waits between the looks
			_ = os.Chmod(r.Path("bin/sleep"), 0o755)
			if exit, out := r.apply("repair", "10.1.0.0/24", nil); exit == 0 || !strings.Contains(out, "does not answer") {
				t.Errorf("exit %d: %s", exit, out)
			}
			for _, mode := range []string{"open", "renew", "without-rule"} {
				if exit, _ := r.script("sign-in", tsOperation, mode); exit != 3 {
					t.Errorf("sign-in %s: exit %d", mode, exit)
				}
			}
			r.want(name)
			if exit, _ := r.script("health"); exit == 0 {
				t.Error("healthy")
			}
			if _, out := r.script("vpn-status"); name != "no state" && strings.TrimSpace(out) != `{"state":"unknown"}` {
				t.Errorf("status %s", out)
			}
		})
	}
	// The last two give a whole answer first.
	for _, fault := range []string{"hangs", "stalls", "fails"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			r := newTSRouter(t, tsPending)
			r.Stub("ts/"+fault, "")
			if exit, out := r.script("vpn-status"); exit != 0 || strings.TrimSpace(out) != `{"state":"unknown"}` {
				t.Errorf("exit %d: %s", exit, out)
			}
			if exit, out, _ := r.Run("sh", `. /opt/proxcloud-app/current/router/common; look; link`); exit != 0 || out != "" {
				t.Errorf("link: exit %d: %s", exit, out)
			}
		})
	}

	r := newTSRouter(t, tsVirgin)
	r.Write("/etc/proxcloud-app/env", "FORM_NETWORKS='10.1.0.0/24 0.0.0.0/0'\nFORM_JOIN='signIn'\nFORM_PREPARED='false'\n")
	if exit, _ := r.script("apply"); exit == 0 || r.read("stub/nft-loaded") != "" {
		t.Error("it would forward everything")
	}
	r.want("an exit node")
}

func TestVPNTailscaleStatus(t *testing.T) {
	t.Parallel()
	r := newTSRouter(t, `{"BackendState":"Running","HaveNodeKey":true,"AuthURL":"https://login.tailscale.com/a/stale000001","Health":["a","cannot reach the coordination server"],
"CurrentTailnet":{"Name":"example.com","MagicDNSSuffix":"x"},"User":{"1":{"LoginName":"CANARY"}},
"Self":{"ID":"nOLD","PublicKey":"CANARY","DNSName":"router.tail1.ts.net.","Online":true,"TailscaleIPs":["fd7a::1","100.64.0.7"],
"AllowedIPs":["100.64.0.7/32","fd7a::1/128","10.1.0.0/24"],"KeyExpiry":"2027-06-01T00:00:00Z"}}`)
	status := func() map[string]any {
		t.Helper()
		_, out := r.script("vpn-status")
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return v
	}
	want := map[string]any{"state": "Running", "hasNodeKey": true, "linkPending": false, "controlError": true, "online": true, "selfValid": true, "nodeId": "nOLD", "machine": "router",
		"address": "100.64.0.7", "account": "example.com", "routes": []any{"100.64.0.7/32", "fd7a::1/128", "10.1.0.0/24"}, "keyExpiry": "2027-06-01T00:00:00Z"}
	if got := status(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	r.Stub("ts/daemon", `{"BackendState":"Running","Self":{"AllowedIPs":["10.1.0.0/24",7],"KeyExpiry":null}}`)
	if got := status(); got["routes"] != nil || got["keyExpiry"] != "" {
		t.Fatal("malformed routes or expiry reported as known")
	}
	r.Stub("ts/daemon", strings.Replace(tsPending, `,"Self":{"ID":""}`, "", 1))
	want = map[string]any{"state": "NeedsLogin", "hasNodeKey": false, "linkPending": true, "controlError": false, "online": false, "selfValid": false, "nodeId": "", "machine": "",
		"address": "", "account": "", "routes": nil, "keyExpiry": nil}
	if got := status(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

func TestVPNTailscaleSignIn(t *testing.T) {
	t.Parallel()
	const other = "0b0f3a52-6c1e-4f6e-9d3b-0123456789ac"
	link := regexp.MustCompile(`^https://login\.tailscale\.com/a/[A-Za-z0-9]{8,64}\n$`)
	up := tsUp("10.1.0.0/24", "--timeout=15s")
	start := func(t *testing.T, daemon string, prepared bool) *tsRouter {
		t.Helper()
		t.Parallel()
		r := newTSRouter(t, tsJoined)
		r.applied("install", "10.1.0.0/24", map[string]any{"prepared": prepared})
		r.Stub("ts/daemon", daemon)
		r.calls()
		return r
	}
	signIn := func(r *tsRouter, want int, args ...string) string {
		r.t.Helper()
		exit, out := r.script("sign-in", args...)
		if exit != want || (want == 0) != link.MatchString(out) || want != 0 && out != "" {
			r.t.Fatalf("sign-in %v: exit %d, want %d: %s", args, exit, want, out)
		}
		return strings.TrimSpace(out)
	}

	t.Run("open and renew", func(t *testing.T) {
		r := start(t, tsPending, false)
		first := signIn(r, 0, tsOperation, "open")
		r.want("the open link")
		second := signIn(r, 0, other, "renew")
		r.want("a new link", up)
		if first == second || signIn(r, 0, other, "renew") != second {
			t.Error("a new link must differ, and the same request must give the same one")
		}
		r.want("the same request")
		r.Stub("ts/daemon", tsVirgin) // the daemon was restarted
		signIn(r, 0, tsOperation, "open")
		r.want("no link was open", up)
		r.clean()
	})
	t.Run("expired", func(t *testing.T) {
		r := start(t, tsExpired, true)
		signIn(r, 0, tsOperation, "open")
		r.want("expired", up+" --advertise-tags=tag:proxcloud --force-reauth")
	})
	t.Run("somebody signs in meanwhile", func(t *testing.T) {
		t.Parallel()
		for name, daemon := range map[string]string{"new": tsVirgin, "link open": tsPending, "expired": tsExpired} {
			for _, mode := range []string{"open", "renew", "without-rule"} {
				t.Run(name+" "+mode, func(t *testing.T) {
					r := start(t, daemon, true)
					r.Remove("stub/ts/reads")
					r.Stub("ts/joins-at", "1") // the only look before "up"
					signIn(r, 3, tsOperation, mode)
					r.want("it has joined")
					if _, err := os.Stat(r.Path("var/lib/proxcloud-vpn/without-rule")); err == nil {
						t.Error("the rule was dropped for a router that has joined")
					}
				})
			}
		}
	})
	t.Run("one look fails", func(t *testing.T) {
		t.Parallel()
		for mode, want := range map[string][]string{"open": nil, "renew": {up + " --advertise-tags=tag:proxcloud"}, "without-rule": {up}} {
			for at := 1; at <= 4; at++ {
				t.Run(fmt.Sprint(mode, " ", at), func(t *testing.T) {
					r := start(t, tsPending, true)
					failing := func() {
						r.Remove("stub/ts/reads")
						r.Stub("ts/fails-at", fmt.Sprint(at))
					}
					failing()
					link := signIn(r, 0, tsOperation, mode)
					r.want(mode, want...)
					if old := strings.Contains(tsPending, link); old != (mode == "open") {
						t.Errorf("the open link was given: %t", old)
					}
					failing()
					if signIn(r, 0, tsOperation, mode) != link {
						t.Error("the same request gave another link")
					}
					r.want("the same request")
				})
			}
		}
	})
	t.Run("without the rule", func(t *testing.T) {
		r := start(t, tsPending, true)
		signIn(r, 0, tsOperation, "without-rule")
		r.want("without the rule", up)
		signIn(r, 0, other, "renew")
		r.want("it stays so", up)
	})
	t.Run("another account", func(t *testing.T) {
		r := start(t, tsJoined, false)
		signIn(r, 3, tsOperation, "other-account", "nELSE")
		r.want("another machine than the one that was seen")
		signIn(r, 0, tsOperation, "other-account", "nOLD")
		r.want("leave and ask", "logout", up)
		// Somebody signed in, and the same request comes once more.
		r.Stub("ts/daemon", tsJoined)
		signIn(r, 3, tsOperation, "other-account", "nOLD")
		r.want("the same request")
	})
	t.Run("another account, no answer", func(t *testing.T) {
		r := start(t, tsJoined, false)
		r.Stub("ts/logout-lost", "")
		signIn(r, 3, tsOperation, "other-account", "nOLD")
		signIn(r, 3, tsOperation, "other-account", "nOLD")
		r.want("it is not known whether the router left", "logout")
		r.Stub("ts/daemon", tsVirgin) // it had
		signIn(r, 0, tsOperation, "other-account", "nOLD")
		r.want("ask only", up)
	})
	t.Run("not possible", func(t *testing.T) {
		r := start(t, tsJoined, false)
		for _, state := range []string{"Running", "Starting", "Stopped", "NeedsMachineAuth"} {
			// A link beside any other state is an old one.
			r.Stub("ts/daemon", strings.NewReplacer("Running", state, `"AuthURL":""`, `"AuthURL":"https://login.tailscale.com/a/stale000001"`).Replace(tsJoined))
			for _, mode := range []string{"open", "renew", "without-rule"} {
				signIn(r, 3, tsOperation, mode)
			}
		}
		for _, args := range [][]string{{}, {tsOperation}, {tsOperation, "reset"}, {"x", "open"}, {tsOperation + "\n" + tsOperation, "open"}, {tsOperation, "open", "nOLD"},
			{tsOperation, "other-account"}, {tsOperation, "other-account", "nOLD;id"}} {
			signIn(r, 2, args...)
		}
		r.Stub("ts/daemon", tsVirgin)
		r.Stub("ts/offline", "")
		r.calls()
		signIn(r, 4, tsOperation, "open")
		r.want("no way out", up)
		for _, url := range []string{"http://login.tailscale.com/a/pending0001", "https://login.tailscale.com.example.org/a/pending0001", "https://login.tailscale.com/a/short",
			"https://login.tailscale.com/a/pending0001?next=x", `https://login.tailscale.com/a/pending0001\nhttps://example.org`, "https://example.org/a/pending0001"} {
			r.Stub("ts/daemon", strings.Replace(tsPending, "https://login.tailscale.com/a/pending0001", url, 1))
			signIn(r, 4, tsOperation, "open")
		}
	})
	t.Run("at the same time", func(t *testing.T) {
		r := start(t, tsPending, false)
		exit, out, _ := r.Run("sh", `exec 8>/run/proxcloud-vpn.lock; flock 8; sh /opt/proxcloud-app/current/router/sign-in "$1" open 8>&-`, "sh", tsOperation)
		if exit != 5 || out != "" {
			t.Errorf("exit %d: %s", exit, out)
		}
	})
}
