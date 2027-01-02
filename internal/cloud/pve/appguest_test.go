package pve

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

const appUUID = "6f1a2b3c-0000-4000-8000-000000000101"

var theApp = AppGuest{ProjectID: "p1", ServerID: "101", UUID: appUUID}

// appSite is a Proxmox with the app's server as VM 101. The agent's commands run as the text they are in a shell of this
// machine (lbguesttest); systemd is a few lines of shell that keep a unit's state in a file.
type appSite struct {
	*lbguesttest.Agent
	t                  *testing.T
	pool, uuid, status string
	lock               string
	down, freed        bool
	nextUUID           string // an smbios uuid that waits for the VM's next start
	// another VM gets the number after so many reads of its config (0: never); nothing may be sent into it
	reads, takenAfter int
	ips               string
	// fail answers the n-th call into the guest (1 is the first) with a failure that repeats what the guest printed and
	// what was sent: as an API error, or as a command that ended badly.
	fail  int
	how   string
	calls int
	sent  []string // paths and contents of the file writes
}

func newAppSite(t *testing.T) (*appSite, *Service) {
	t.Helper()
	f := &appSite{Agent: &lbguesttest.Agent{Guest: lbguesttest.New(t), Shell: "sh"}, t: t, pool: "pc-p1", uuid: appUUID, status: "running"}
	f.stub("systemd-run", `unit= out=
while :; do case $1 in
  --unit=*) unit=${1#--unit=} ;;
  -p) shift; case $1 in StandardOutput=append:*) out=${1#*:} ;; esac; echo "$1" >> "$R/stub/props" ;;
  --*) ;;
  *) break ;;
esac; shift; done
U=$R/stub/unit-$unit
[ ! -e "$U" ] || exit 1
echo "$unit" >> "$R/stub/started"
printf 'LoadState=loaded\nActiveState=activating\nResult=success\nExecMainCode=0\nExecMainStatus=0\n' > "$U"
( c=0; "$@" >> "$out" 2>&1 || c=$?
  a=active r=success; [ $c = 0 ] || a=failed r=exit-code
  printf "LoadState=loaded\nActiveState=$a\nResult=$r\nExecMainCode=1\nExecMainStatus=$c\n" > "$U.new"; mv "$U.new" "$U" ) </dev/null >/dev/null 2>&1 &`)
	f.stub("systemctl", `for u; do :; done
U=$R/stub/unit-$u
case $1 in
show) [ -e "$U" ] || { [ "$4" = --value ] && echo not-found || printf 'LoadState=not-found\nActiveState=inactive\nResult=success\nExecMainCode=0\nExecMainStatus=0\n'; exit 0; }
  [ "$4" = --value ] && echo loaded || cat "$U" ;;
stop | reset-failed) [ -e "$U" ] || exit 5; rm -f "$U" ;;
esac`)
	f.stub("sync", ":") // it would wait for every other writer of this machine's disk
	f.stub("cloud-init", `cat "$R/stub/cloud-init"; [ "$(cat "$R/stub/cloud-init")" = "status: done" ] || exit 2`)
	f.Guest.Write("/proc/sys/kernel/random/boot_id", "0d8e1f5a-1111-4222-8333-444455556666\n")
	f.Guest.Stub("cloud-init", "status: done\n")
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(Config{APIURL: srv.URL, TokenID: "proxcloud@pve!t1", Secret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	return f, &Service{C: c, PoolPrefix: "pc-"}
}

func (f *appSite) stub(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(f.Guest.Path("bin/"+name), []byte("#!/bin/sh\nR='"+f.Guest.Path("")+"'\n"+body+"\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *appSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	node := "online"
	if f.down {
		node = "offline"
	}
	switch {
	case p == "/cluster/resources" && r.Form.Get("type") == "node":
		fmt.Fprintf(w, `{"data":[{"type":"node","node":"pve1","status":%q}]}`, node)
	case p == "/cluster/resources" && f.freed:
		fmt.Fprint(w, `{"data":[]}`)
	case p == "/cluster/resources":
		fmt.Fprintf(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","name":"app","pool":%q,"status":"running"}]}`, f.pool)
	case p == "/nodes":
		fmt.Fprintf(w, `{"data":[{"node":"pve1","status":%q}]}`, node)
	case p == "/cluster/nextid":
		nextIDOf(!f.freed)(w, r)
	case f.down:
		w.WriteHeader(595)
	case p == "/nodes/pve1/qemu/101/status/current":
		fmt.Fprintf(w, `{"data":{"status":%q,"qmpstatus":%q,"name":"app","lock":%q}}`, strings.Replace(f.status, "paused", "running", 1), f.status, f.lock)
	case p == "/nodes/pve1/qemu/101/config" && f.nextUUID != "" && r.Form.Get("current") != "1":
		fmt.Fprintf(w, `{"data":{"name":"app","smbios1":"uuid=%s"}}`, f.nextUUID)
	case p == "/nodes/pve1/qemu/101/config":
		if f.reads++; f.takenAfter > 0 && f.reads > f.takenAfter {
			f.uuid = "another"
		}
		smbios := ""
		if f.uuid != "" {
			smbios = "uuid=" + f.uuid
		}
		fmt.Fprintf(w, `{"data":{"name":"app","smbios1":%q}}`, smbios)
	case p == "/nodes/pve1/qemu/101/pending":
		fmt.Fprint(w, `{"data":[]}`)
	case !strings.Contains(p, "/agent/"):
		f.t.Errorf("reached Proxmox: %s %s", r.Method, p)
		w.WriteHeader(http.StatusNotImplemented)
	default:
		if r.Method == http.MethodPost || strings.HasSuffix(p, "network-get-interfaces") {
			f.calls++
			if f.uuid != appUUID {
				f.t.Errorf("%s was sent to another VM after %d reads", p, f.reads)
			}
			if strings.HasSuffix(p, "/file-write") {
				f.sent = append(f.sent, r.Form.Get("file"), r.Form.Get("content"))
			}
		}
		if f.fail > 0 && f.calls == f.fail {
			words := "MARKER " + strings.Join(append(f.sent, r.Form["command"]...), " ")
			switch {
			case f.how == "api":
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"message":%q,"errors":{"x":%q}}`, words, words)
				return
			case f.how == "refused":
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"errors":{"content":%q}}`, words)
				return
			case strings.HasSuffix(p, "/exec"):
				fmt.Fprint(w, `{"data":{"pid":9999}}`)
				return
			case strings.HasSuffix(p, "/exec-status"):
				fmt.Fprintf(w, `{"data":{"exited":1,"exitcode":9,"out-data":%q,"err-data":%q}}`, words, words)
				return
			}
		}
		if strings.HasSuffix(p, "network-get-interfaces") {
			fmt.Fprintf(w, `{"data":{"result":[{"name":"lo","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"127.0.0.1"}]},
				{"name":"eth0","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"10.100.0.7"},{"ip-address-type":"ipv6","ip-address":"fe80::1"}]}]}}`)
			return
		}
		f.Agent.ServeHTTP(w, r)
	}
}

// bundle is an app's archive, with a file nobody can compress so that it travels in parts.
func bundle(t *testing.T, apply, health string, noise int) (digest string, archive []byte) {
	t.Helper()
	junk := make([]byte, noise)
	for i := range junk {
		junk[i] = byte(rand.IntN(256))
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	w := tar.NewWriter(z)
	for _, f := range [][2]string{{"server/apply", apply}, {"server/health", health}, {"server/noise", string(junk)}} {
		if err := w.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1])), Format: tar.FormatPAX}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(f[1]))
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	return sha256Hex(buf.String()), buf.Bytes()
}

func (f *appSite) file(path string) string {
	b, err := os.ReadFile(f.Guest.Path(path))
	if err != nil {
		return "(none)"
	}
	return string(b)
}

// everyCall is each call that reaches into the guest.
func everyCall(s *Service, g AppGuest, push AppPush) map[string]func() error {
	ctx, step := context.Background(), AppStep{Run: "r1", Role: "server", Attempt: 1, Timeout: time.Minute}
	return map[string]func() error{
		"booted": func() error { _, _, err := s.AppGuestBooted(ctx, g); return err },
		"push":   func() error { return s.PushApp(ctx, g, push) },
		"start":  func() error { return s.StartApp(ctx, g, step) },
		"poll":   func() error { _, err := s.PollApp(ctx, g, step); return err },
		"end":    func() error { return s.EndApp(ctx, g, step) },
		"health": func() error { _, err := s.AppHealth(ctx, g, "server"); return err },
		"mark":   func() error { return s.MarkAppTLS(ctx, g, "v1") },
		"tls":    func() error { _, err := s.AppTLSVersion(ctx, g); return err },
		"policy": func() error { _, err := s.AppVPNPolicy(ctx, g); return err },
	}
}

// Root in a guest only when the VM is the record's and runs: nothing else gets a command.
func TestAppCallsReachOnlyTheRecordsVM(t *testing.T) {
	digest, archive := bundle(t, "true", "true", 0)
	for name, tt := range map[string]struct {
		set   func(f *appSite)
		guest AppGuest
		want  error // nil: any error
	}{
		"another uuid":                         {func(f *appSite) { f.uuid = "another" }, theApp, ErrOtherVM},
		"a VM without one":                     {func(f *appSite) { f.uuid = "" }, theApp, ErrOtherVM},
		"the uuid only from the next start on": {func(f *appSite) { f.uuid, f.nextUUID = "another", appUUID }, theApp, ErrOtherVM},
		"another pool":                         {func(f *appSite) { f.pool = "pc-p2" }, theApp, ErrNotInProject},
		"no uuid asked":                        {func(f *appSite) { f.uuid = "" }, AppGuest{ProjectID: "p1", ServerID: "101"}, nil},
		"gone":                                 {func(f *appSite) { f.freed = true }, theApp, ErrNotInProject},
		"stopped":                              {func(f *appSite) { f.status = "stopped" }, theApp, ErrAppGuestAway},
		"paused":                               {func(f *appSite) { f.status = "paused" }, theApp, ErrAppGuestAway},
		"locked":                               {func(f *appSite) { f.lock = "backup" }, theApp, ErrAppGuestLocked},
		"its host is down":                     {func(f *appSite) { f.down = true }, theApp, ErrAppGuestAway},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := newAppSite(t)
			tt.set(f)
			for call, run := range everyCall(s, tt.guest, AppPush{Digest: digest, Archive: archive}) {
				if err := run(); err == nil || tt.want != nil && !errors.Is(err, tt.want) {
					t.Errorf("%s: %v, want %v", call, err, tt.want)
				}
			}
			if f.calls != 0 {
				t.Errorf("%d calls reached the guest", f.calls)
			}
		})
	}
}

// Every call has a limit of its own, whatever limit one request has.
func TestAppCallsHaveALimit(t *testing.T) {
	was := appCallTimeout
	t.Cleanup(func() { appCallTimeout = was })
	appCallTimeout = time.Nanosecond
	digest, archive := bundle(t, "true", "true", 0)
	_, s := newAppSite(t)
	calls := everyCall(s, theApp, AppPush{Digest: digest, Archive: archive})
	calls["there"] = func() error { _, err := s.AppVMThere(context.Background(), theApp); return err }
	_, fw := newSandboxFake(t)
	calls["deny"] = func() error { _, err := fw.AppDeny(context.Background(), nil, "10.100.0.0/16"); return err }
	calls["rules"] = func() error {
		return fw.SetAppRules(context.Background(), theApp, []string{"192.0.2.0/24"}, nil)
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The number can go to another VM between any two requests of a call: from the read that finds it, nothing is sent.
func TestAppCallsStopWhenTheVMIsReplaced(t *testing.T) {
	digest, archive := bundle(t, "true", "true", 90<<10)
	push := AppPush{Digest: digest, Archive: archive, Env: "1", Secrets: map[string]string{"k": "1"}, Once: map[string]string{"o": "1"}}
	for call, looks := range map[string]int{"booted": 2, "push": 10, "start": 1, "poll": 1, "end": 1, "health": 1, "mark": 1, "tls": 1, "policy": 1} {
		for after := 1; ; after++ {
			f, s := newAppSite(t)
			f.takenAfter = after
			if call == "policy" {
				f.policy("[]")
			}
			err := everyCall(s, theApp, push)[call]()
			if f.reads <= after {
				if err != nil || after != looks {
					t.Errorf("%s: %v after %d looks at the VM, want %d", call, err, after, looks)
				}
				break
			}
			if !errors.Is(err, ErrOtherVM) {
				t.Errorf("%s, replaced after look %d: %v", call, after, err)
			}
		}
	}
}

func TestAppVMThere(t *testing.T) {
	for name, tt := range map[string]struct {
		set  func(f *appSite)
		want string
	}{
		"there, switched off":    {func(f *appSite) { f.status = "stopped" }, "true"},
		"the number is free":     {func(f *appSite) { f.freed = true }, "false"},
		"another VM has it":      {func(f *appSite) { f.uuid = "another" }, "false"},
		"uuid of the next start": {func(f *appSite) { f.uuid, f.nextUUID = "another", appUUID }, "error"},
		"another uuid to come":   {func(f *appSite) { f.nextUUID = "another" }, "true"},
		"in another pool":        {func(f *appSite) { f.uuid, f.pool = "another", "pc-p2" }, "false"},
		"moved to a pool":        {func(f *appSite) { f.pool = "pc-p2" }, "error"},
		"a VM without a uuid":    {func(f *appSite) { f.uuid = "" }, "error"},
		"its host is down":       {func(f *appSite) { f.down = true }, "error"},
	} {
		f, s := newAppSite(t)
		tt.set(f)
		there, err := s.AppVMThere(context.Background(), theApp)
		got := fmt.Sprint(there)
		if err != nil {
			got = "error"
		}
		if got != tt.want || err != nil && there {
			t.Errorf("%s: %v %v, want %s", name, there, err, tt.want)
		}
	}
	_, s := newAppSite(t)
	if _, err := s.AppVMThere(context.Background(), AppGuest{ProjectID: "p1", ServerID: "101"}); err == nil {
		t.Error("a record without a uuid proves nothing")
	}
}

// The uuid comes from the record, so a VM that got the number before the first look is refused too, and so is one that got
// it at any later read: no destroy is sent. Without WithServerIdentity the first look decides, as before.
func TestServerIdentityHoldsADelete(t *testing.T) {
	retire := func(ctx context.Context, s *Service) error {
		_, err := s.RetireServer(ctx, "p1", "101", "", false)
		return err
	}
	bind := func(uuid string) context.Context {
		return BindVM(WithServerIdentity(context.Background(), uuid), "101", func(context.Context, string) error { return nil })
	}
	for name, cluster := range map[string]func() *Service{
		"journaled":             func() *Service { s, _, _ := fencedCluster(t, nil); return s },
		"plain":                 func() *Service { s, _, _ := fencedCluster(t, nil); s.HolderOperations = nil; return s },
		"running and protected": func() *Service { return protectedCluster(t) },
	} {
		t.Run(name, func(t *testing.T) {
			for after := 0; ; after++ {
				s := cluster()
				p := &takenOver{t: t, next: s.C.http.Transport, after: after, destroys: "DELETE /nodes/pve1/qemu/101", changes: true}
				s.C.http.Transport = p
				err := retire(bind("owned"), s)
				if p.destroyed && p.reads <= after {
					if err != nil || after == 0 || name == "running and protected" && !p.stopped {
						t.Fatalf("the record's own VM: %v after %d reads", err, p.reads)
					}
					break
				}
				// The destroy may be followed by reads that see what became of it; takenOver fails one sent after a read
				// that found another VM.
				if !p.destroyed && err == nil || after == 0 && !errors.Is(err, ErrOtherVM) || t.Failed() {
					t.Fatalf("another VM after read %d: destroyed %v, %v", after, p.destroyed, err)
				}
				var ce *ConflictError
				if after == 0 && !errors.As(err, &ce) {
					t.Fatalf("the customer reads no reason: %v", err)
				}
			}
			s := cluster()
			p := &takenOver{t: t, next: s.C.http.Transport, after: 99, destroys: "DELETE /nodes/pve1/qemu/101"}
			s.C.http.Transport = p
			if err := retire(bind(""), s); !errors.Is(err, ErrOtherVM) || p.destroyed {
				t.Fatalf("a record without a uuid: %v", err)
			}
		})
	}
	// Between the first look and the destroy of the plain delete stand one more before the stop and one before the
	// destroy, and only under the identity.
	reads := func(ctx context.Context) int {
		s, _, _ := fencedCluster(t, nil)
		s.HolderOperations = nil
		p := &takenOver{t: t, next: s.C.http.Transport, after: 99, destroys: "DELETE /nodes/pve1/qemu/101"}
		s.C.http.Transport = p
		if err := s.DeleteServer(ctx, "p1", "101"); err != nil || !p.destroyed {
			t.Fatalf("delete: %v", err)
		}
		return p.reads
	}
	plain := BindVM(context.Background(), "101", func(context.Context, string) error { return nil })
	if with, without := reads(bind("owned")), reads(plain); with != without+2 {
		t.Errorf("%d reads under the identity, %d without", with, without)
	}
}

// The uuid proves the VM and its disks, not a disk that a VM of the same number left on another storage.
func TestServerIdentityLeavesTheDisksOfOthers(t *testing.T) {
	for _, journaled := range []bool{true, false} {
		for _, identified := range []bool{true, false} {
			s, _, _ := fencedCluster(t, nil)
			if !journaled {
				s.HolderOperations = nil
			}
			p := &takenOver{t: t, next: s.C.http.Transport, after: 99, destroys: "DELETE /nodes/pve1/qemu/101"}
			s.C.http.Transport = p
			ctx := context.Background()
			if identified {
				ctx = WithServerIdentity(ctx, "owned")
			}
			ctx = BindVM(ctx, "101", func(context.Context, string) error { return nil })
			if _, err := s.RetireServer(ctx, "p1", "101", "", false); err != nil || !p.destroyed || p.sweeps == identified {
				t.Errorf("journaled %v, identity %v: destroyed %v, unreferenced disks too %v, %v", journaled, identified, p.destroyed, p.sweeps, err)
			}
		}
	}
}

// Two archives name the same project, provider and VM number. Under the identity only the one of this very VM goes, and
// none while one cannot be read.
func TestServerIdentityLeavesTheBackupsOfOthers(t *testing.T) {
	const other = "11111111-1111-4111-8111-000000000102"
	bind := func(ctx context.Context) context.Context {
		return BindVM(ctx, "101", func(context.Context, string) error { return nil })
	}
	held := bind(WithServerIdentity(context.Background(), appUUID))
	for name, tt := range map[string]struct {
		ctx       context.Context
		old       string // the config in the older archive, "" = it cannot be read
		gone      []string
		destroyed int
	}{
		"both its own":     {held, "smbios1: uuid=" + appUUID + "\n", []string{"new", "old"}, 2},
		"one of another":   {held, "smbios1: uuid=" + other + "\n", []string{"new"}, 1},
		"one without uuid": {held, "name: web\n", []string{"new"}, 1},
		"one unreadable":   {held, "", nil, -1},
		"no identity":      {bind(context.Background()), "smbios1: uuid=" + other + "\n", []string{"new", "old"}, 2},
	} {
		b := newBackupCluster(t)
		b.cfg = `{"smbios1":"uuid=` + appUUID + `"}`
		b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/storage/nas-backup/content"):
				fmt.Fprint(w, `{"data":[
					{"volid":"nas-backup:backup/old","ctime":10,"size":5,"notes":"proxcloud project=p1 service=svc server=web"},
					{"volid":"nas-backup:backup/new","ctime":20,"size":6,"notes":"proxcloud project=p1 service=svc server=web"}]}`)
			case !strings.HasSuffix(r.URL.Path, "/vzdump/extractconfig"):
				return false
			case r.URL.Query().Get("volume") == "nas-backup:backup/new":
				fmt.Fprintf(w, `{"data":%q}`, "smbios1: uuid="+appUUID+"\n")
			case tt.old == "":
				http.Error(w, "storage is not online", http.StatusInternalServerError)
			default:
				fmt.Fprintf(w, `{"data":%q}`, tt.old)
			}
			return true
		}
		_, err := b.s.RetireServer(tt.ctx, "p1", "101", "nas-backup", false)
		if (err != nil) != (tt.old == "") || !slices.Equal(b.deleted, tt.gone) || b.destroyedAfter != tt.destroyed {
			t.Errorf("%s: %v, archives gone %v, the VM after %d of them", name, err, b.deleted, b.destroyedAfter)
		}
	}
}

// protectedCluster is fencedCluster without the journal, its VM 101 running, with a replication job, the tags of a
// protected server and an HA rule.
func protectedCluster(t *testing.T) *Service {
	t.Helper()
	jobs := `[{"id":"101-0","guest":101,"target":"pve2"}]`
	started := say(fmt.Sprintf(`{"data":%q}`, volUPID))
	s, _, _ := fencedCluster(t, fakeRoutes{
		"GET /api2/json/nodes/pve1/qemu/101/config":         say(`{"data":{"smbios1":"uuid=owned","scsi0":"nas:vm-101-disk-0,size=8G","tags":"pc-protected"}}`),
		"GET /api2/json/nodes/pve1/qemu/101/status/current": say(`{"data":{"status":"running"}}`),
		"GET /api2/json/cluster/replication":                func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":%s}`, jobs) },
		"DELETE /api2/json/cluster/replication/101-0":       func(w http.ResponseWriter, _ *http.Request) { jobs = "[]"; fmt.Fprint(w, `{"data":null}`) },
		"POST /api2/json/nodes/pve1/qemu/101/config":        started,
		"POST /api2/json/nodes/pve1/qemu/101/status/stop":   started,
		"DELETE /api2/json/cluster/ha/rules/pc-vm-101":      say(`{"data":null}`),
		"DELETE /api2/json/cluster/ha/resources/vm:101":     say(`{"data":null}`),
	})
	s.HolderOperations = nil
	return s
}

// A uuid that waits for the next start of a VM does not make it the record's.
func TestServerIdentityIsTheOneInEffect(t *testing.T) {
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "other", "pc-p1")
	vm.cfg["smbios1"], vm.nextUUID = "uuid=another", appUUID
	ctx := BindVM(WithServerIdentity(context.Background(), appUUID), "101", func(context.Context, string) error { return nil })
	if err := s.DeleteServer(ctx, "p1", "101"); !errors.Is(err, ErrOtherVM) || len(f.writes) != 0 {
		t.Errorf("delete: %v, written %v", err, f.writes)
	}
	if err := s.SetAppRules(ctx, theApp, []string{"192.0.2.0/24"}, nil); !errors.Is(err, ErrOtherVM) || len(f.writes) != 0 {
		t.Errorf("rules: %v, written %v", err, f.writes)
	}
}

func TestAppGuestBooted(t *testing.T) {
	ctx := context.Background()
	f, s := newAppSite(t)
	boot, ips, err := s.AppGuestBooted(ctx, theApp)
	if err != nil || boot != "0d8e1f5a-1111-4222-8333-444455556666" || !slices.Equal(ips, []string{"10.100.0.7"}) {
		t.Fatalf("%q %v %v", boot, ips, err)
	}
	for status, booted := range map[string]bool{"status: error": true, "status: disabled": true, "status: degraded done": true,
		"status: running": false, "status: not started": false, "status: degraded running": false, "": false} {
		f.Guest.Stub("cloud-init", status+"\n")
		if _, _, err := s.AppGuestBooted(ctx, theApp); (err == nil) != booted || !booted && !errors.Is(err, ErrAppGuestAway) {
			t.Errorf("%q: %v", status, err)
		}
	}
}

func TestPushApp(t *testing.T) {
	ctx := context.Background()
	f, s := newAppSite(t)
	digest, archive := bundle(t, "true", "true", 200<<10)
	push := AppPush{Digest: digest, Archive: archive, Env: "APP_ID='a'\n", Chain: "CHAIN", Key: "KEY",
		Secrets: map[string]string{"adminPassword": "s3cret", "token": ""}, Once: map[string]string{"setupKey": "once"}}
	if err := s.PushApp(ctx, theApp, push); err != nil {
		t.Fatal(err)
	}
	if parts := len(slices.DeleteFunc(slices.Clone(f.Writes), func(p string) bool { return !strings.Contains(p, "/push/") })); parts != 7 {
		t.Errorf("200 KiB went in %d parts", parts)
	}
	for i, mode := range f.Modes {
		if mode != 0o600 || !strings.HasSuffix(f.Writes[i], ".new") {
			t.Errorf("%s was written with mode %o", f.Writes[i], mode)
		}
	}
	for path, want := range map[string]string{"/opt/proxcloud-app/current/server/apply": "true", "/etc/proxcloud-app/env": push.Env,
		"/etc/proxcloud-app/secrets/adminPassword": "s3cret", "/etc/proxcloud-app/secrets/token": "", "/run/proxcloud-app/once/setupKey": "once",
		"/etc/proxcloud-app/tls/fullchain.pem": "CHAIN", "/etc/proxcloud-app/tls/privkey.pem": "KEY"} {
		if got := f.file(path); got != want {
			t.Errorf("%s: %q", path, got)
		}
	}
	// All of it is root's alone, and nothing of the way there is left.
	for _, root := range []string{"/opt/proxcloud-app", "/etc/proxcloud-app", "/run/proxcloud-app"} {
		_ = filepath.WalkDir(f.Guest.Path(root), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			if fi, _ := d.Info(); fi.Mode()&os.ModeSymlink == 0 && fi.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s has mode %o", path, fi.Mode().Perm())
			}
			if strings.HasSuffix(path, ".new") || strings.HasSuffix(path, "/push") {
				t.Errorf("%s was left", path)
			}
			return nil
		})
	}
	// The pushed certificate is not the one in use before an apply brought it there.
	if v, err := s.AppTLSVersion(ctx, theApp); v != "" || err != nil {
		t.Errorf("version in use after a push: %q %v", v, err)
	}
	if err := s.MarkAppTLS(ctx, theApp, "c1/2/ab"); err != nil {
		t.Fatal(err)
	}

	// Again with the same archive: no byte of it is sent, and what is not wanted any more goes.
	f.Writes = nil
	push.Secrets, push.Once, push.Chain, push.Key = map[string]string{"token": "t2"}, nil, "CHAIN2", "KEY2"
	if err := s.PushApp(ctx, theApp, push); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.Writes, func(p string) bool { return strings.Contains(p, "/push/") }) {
		t.Errorf("the same archive was sent again: %v", f.Writes)
	}
	if a, o, k, v := f.file("/etc/proxcloud-app/secrets/adminPassword"), f.file("/run/proxcloud-app/once/setupKey"), f.file("/etc/proxcloud-app/secrets/token"), f.file("/etc/proxcloud-app/tls/privkey.pem"); a != "(none)" || o != "(none)" || k != "t2" || v != "KEY2" {
		t.Errorf("after the second push: %q %q %q %q", a, o, k, v)
	}
	if v, err := s.AppTLSVersion(ctx, theApp); v != "c1/2/ab" || err != nil {
		t.Errorf("version in use: %q %v", v, err)
	}

	// A wrong digest and bad names stop before the guest.
	f.calls = 0
	for name, p := range map[string]AppPush{
		"digest":      {Digest: sha256Hex("x"), Archive: archive},
		"key name":    {Digest: digest, Archive: archive, Secrets: map[string]string{"a b": "x"}},
		"path":        {Digest: digest, Archive: archive, Once: map[string]string{"../env": "x"}},
		"large":       {Digest: digest, Archive: archive, Env: strings.Repeat("x", appFileMax+1)},
		"half a cert": {Digest: digest, Archive: archive, Chain: "CHAIN"},
	} {
		if err := s.PushApp(ctx, theApp, p); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if f.calls != 0 {
		t.Errorf("%d calls reached the guest", f.calls)
	}
}

// A push that is cut at any call leaves the files of before, each whole, and the next push finishes. An archive that
// reached the guest damaged is refused there.
func TestPushAppCut(t *testing.T) {
	ctx := context.Background()
	digest1, archive1 := bundle(t, "one", "true", 0)
	digest2, archive2 := bundle(t, "two", "true", 90<<10)
	first := AppPush{Digest: digest1, Archive: archive1, Env: "1", Secrets: map[string]string{"k": "1"}}
	second := AppPush{Digest: digest2, Archive: archive2, Env: "2", Secrets: map[string]string{"k": "2"}}
	f, s := newAppSite(t)
	if err := s.PushApp(ctx, theApp, first); err != nil {
		t.Fatal(err)
	}
	for n := 1; ; n++ {
		f.calls, f.fail, f.how = 0, n, "api"
		err := s.PushApp(ctx, theApp, second)
		if f.calls < n {
			if err != nil || f.file("/opt/proxcloud-app/current/server/apply") != "two" || f.file("/etc/proxcloud-app/secrets/k") != "2" || n < 6 {
				t.Fatalf("the whole push after %d cut ones: %v", n-1, err)
			}
			break
		}
		if !errors.Is(err, ErrAppGuestAway) {
			t.Errorf("cut at call %d: %v", n, err)
		}
		if a, e, k := f.file("/opt/proxcloud-app/current/server/apply"), f.file("/etc/proxcloud-app/env"), f.file("/etc/proxcloud-app/secrets/k"); a != "one" || e != "1" || k != "1" {
			t.Fatalf("cut at call %d the guest has %q %q %q", n, a, e, k)
		}
	}
	f.fail = 0
	// The base64 of other bytes under the digest of these.
	if _, _, err := (appShell{s, theApp}).run(ctx, "x", appPrepare, sha256Hex("sent"), "push/000"); err != nil {
		t.Fatal(err)
	}
	f.Guest.Write("/run/proxcloud-app/push/000.new", base64.StdEncoding.EncodeToString([]byte("arrived")))
	if exit, _, err := (appShell{s, theApp}).run(ctx, "x", appUnpack, sha256Hex("sent")); exit != appBadDigest || err != nil {
		t.Errorf("a damaged archive: exit %d %v", exit, err)
	}
	if f.file("/opt/proxcloud-app/current/server/apply") != "two" {
		t.Error("a damaged archive changed the app")
	}
}

func TestAppStep(t *testing.T) {
	ctx := context.Background()
	f, s := newAppSite(t)
	end := func(step AppStep) AppResult {
		t.Helper()
		for range 200 {
			r, err := s.PollApp(ctx, theApp, step)
			if err != nil || !r.Known {
				t.Fatalf("poll: %v %v", r, err)
			}
			if !r.Running {
				return r
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("the step does not end")
		return AppResult{}
	}
	root := f.Guest.Path("")
	apply := `echo out; echo err >&2; while [ ! -e ` + root + `/go ]; do sleep 0.02; done; head -c 20000 /dev/zero | tr '\0' x; echo last; exit $(cat ` + root + `/go)`
	digest, archive := bundle(t, apply, `[ -e `+root+`/healthy ] || { echo MARKER; exit 7; }`, 0)
	push := AppPush{Digest: digest, Archive: archive, Once: map[string]string{"setupKey": "once"}}

	for attempt, exit := range []int{0, 3} {
		f.Guest.Remove("/go")
		if err := s.PushApp(ctx, theApp, push); err != nil {
			t.Fatal(err)
		}
		step := AppStep{Run: "r1", Role: "server", Attempt: attempt, Timeout: 90 * time.Second}
		if r, err := s.PollApp(ctx, theApp, step); r != (AppResult{}) || err != nil {
			t.Fatalf("before the start: %v %v", r, err)
		}
		for range 2 { // the second starts nothing
			if err := s.StartApp(ctx, theApp, step); err != nil {
				t.Fatal(err)
			}
		}
		if r, err := s.PollApp(ctx, theApp, step); err != nil || !r.Running || !r.Known || r.Log != "" {
			t.Fatalf("at work: %#v %v", r, err)
		}
		if fi, err := os.Stat(f.Guest.Path(fmt.Sprintf("/run/proxcloud-app/log/proxcloud-app-r1_server_%d.service", attempt))); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the output file: %v %v", fi, err)
		}
		f.Guest.Write("/go", fmt.Sprint(exit))
		r := end(step)
		if r.Exit != exit || len(r.Log) != 16<<10 || !strings.HasSuffix(r.Log, "xlast\n") {
			t.Errorf("exit %d, %d bytes of output", r.Exit, len(r.Log))
		}
		if err := s.StartApp(ctx, theApp, step); err != nil { // ended, and known
			t.Fatal(err)
		}
		if got := strings.Count(f.file("/stub/started"), "\n"); got != attempt+1 {
			t.Errorf("%d units started for %d attempts", got, attempt+1)
		}
		for range 2 {
			if err := s.EndApp(ctx, theApp, step); err != nil {
				t.Fatal(err)
			}
		}
		if left, _ := os.ReadDir(f.Guest.Path("/run/proxcloud-app/log")); len(left) != 0 || f.file("/run/proxcloud-app/once/setupKey") != "(none)" {
			t.Errorf("after the end: %v, once %q", left, f.file("/run/proxcloud-app/once/setupKey"))
		}
		if r, err := s.PollApp(ctx, theApp, step); r.Known || err != nil {
			t.Errorf("an ended step is still known: %v %v", r, err)
		}
	}
	if props := f.file("/stub/props"); !strings.Contains(props, "TimeoutStartSec=90\n") || !strings.Contains(props, "RemainAfterExit=yes\n") || !strings.Contains(props, "Type=oneshot\n") {
		t.Errorf("unit settings:\n%s", props)
	}

	if ok, err := s.AppHealth(ctx, theApp, "server"); ok || err != nil {
		t.Errorf("health before: %v %v", ok, err)
	}
	f.Guest.Write("/healthy", "")
	if ok, err := s.AppHealth(ctx, theApp, "server"); !ok || err != nil {
		t.Errorf("health after: %v %v", ok, err)
	}

	f.calls = 0
	for _, p := range []AppStep{{Run: "r;1", Role: "server", Timeout: time.Minute}, {Run: "r1", Role: "../x", Timeout: time.Minute}, {Role: "server", Timeout: time.Minute},
		{Run: "r1", Role: "server", Attempt: -1, Timeout: time.Minute}, {Run: "r1", Role: "server"}} {
		if err := s.StartApp(ctx, theApp, p); err == nil {
			t.Errorf("%+v was started", p)
		}
	}
	if _, err := s.AppHealth(ctx, theApp, "$(id)"); err == nil || s.MarkAppTLS(ctx, theApp, "a b") == nil || f.calls != 0 {
		t.Errorf("a bad name reached the guest: %v, %d calls", err, f.calls)
	}
}

// EndApp is done when systemd does not know the unit any more, not when the commands that should end it have run: the
// caller starts the next attempt on its word.
func TestEndAppWhenSystemdDoesNotAnswer(t *testing.T) {
	ctx := context.Background()
	f, s := newAppSite(t)
	step := AppStep{Run: "r1", Role: "server", Timeout: time.Minute}
	if err := s.EndApp(ctx, theApp, step); err != nil {
		t.Errorf("a step that was never started: %v", err)
	}
	for name, body := range map[string]string{
		"no bus":                  "echo MARKER >&2; exit 1",
		"the unit does not leave": `[ "$1" != show ] || echo loaded`,
	} {
		f.stub("systemctl", body)
		f.Guest.Write("/run/proxcloud-app/once/setupKey", "once")
		if err := s.EndApp(ctx, theApp, step); err == nil || strings.Contains(err.Error(), "MARKER") {
			t.Errorf("%s: %v", name, err)
		}
		if f.file("/run/proxcloud-app/once/setupKey") != "(none)" {
			t.Errorf("%s: the once file stays", name)
		}
	}
}

// What systemd says of a unit, as an exit code.
func TestParseAppPoll(t *testing.T) {
	say := func(active, result, code, status string) string {
		return "LoadState=loaded\nActiveState=" + active + "\nResult=" + result + "\nExecMainCode=" + code + "\nExecMainStatus=" + status + "\nlog\nout\nlog\n"
	}
	for name, tt := range map[string]struct {
		out  string
		want AppResult
		bad  bool
	}{
		"done":                   {say("active", "success", "1", "0"), AppResult{Known: true, Log: "out\nlog\n"}, false},
		"exit 3":                 {say("failed", "exit-code", "1", "3"), AppResult{Known: true, Exit: 3, Log: "out\nlog\n"}, false},
		"its time was over":      {say("failed", "timeout", "2", "15"), AppResult{Known: true, Exit: 124, Log: "out\nlog\n"}, false},
		"over, and it exited 0":  {say("failed", "timeout", "1", "0"), AppResult{Known: true, Exit: 124, Log: "out\nlog\n"}, false},
		"killed":                 {say("failed", "signal", "2", "9"), AppResult{Known: true, Exit: 137, Log: "out\nlog\n"}, false},
		"never ran":              {say("failed", "resources", "0", "0"), AppResult{Known: true, Exit: 1, Log: "out\nlog\n"}, false},
		"at work":                {say("activating", "success", "0", "0"), AppResult{Known: true, Running: true}, false},
		"queued":                 {say("inactive", "success", "0", "0"), AppResult{Known: true, Running: true}, false},
		"being stopped":          {say("deactivating", "timeout", "0", "0"), AppResult{Known: true, Running: true}, false},
		"not known":              {"LoadState=not-found\nActiveState=inactive\nlog\n", AppResult{}, false},
		"nothing that says that": {"MARKER\nlog\n", AppResult{}, true},
		"cut":                    {"LoadState=loaded\nActiveState=active", AppResult{}, true},
	} {
		got, err := parseAppPoll(tt.out)
		if got != tt.want || (err != nil) != tt.bad || err != nil && strings.Contains(err.Error(), "MARKER") {
			t.Errorf("%s: %#v %q %v", name, got, got.Log, err)
		}
	}
}

// Whatever call into the guest fails, and however, the error holds nothing the guest printed and nothing that was sent.
func TestAppErrorsHoldNoWordOfTheGuest(t *testing.T) {
	digest, archive := bundle(t, "true", "true", 0)
	push := AppPush{Digest: digest, Archive: archive, Env: "ENVSECRET", Chain: "CHAINSECRET", Key: "KEYSECRET",
		Secrets: map[string]string{"k": "ASECRET"}, Once: map[string]string{"o": "ONCESECRET"}}
	for _, how := range []string{"api", "refused", "exit"} {
		for call := range everyCall(nil, theApp, push) {
			f, s := newAppSite(t)
			if err := s.PushApp(context.Background(), theApp, push); err != nil {
				t.Fatal(err)
			}
			run, failed := everyCall(s, theApp, push)[call], 0
			for n := 1; ; n++ {
				f.calls, f.fail, f.how = 0, n, how
				err := run()
				if f.calls < n {
					break
				}
				if err != nil {
					failed++
				}
				if got := fmt.Sprintf("%v %+v %#v", err, err, err); strings.Contains(got, "MARKER") || strings.Contains(got, "SECRET") || strings.Contains(got, base64.StdEncoding.EncodeToString(archive)) {
					t.Errorf("%s, call %d (%s): %s", call, n, how, got)
				}
			}
			if failed == 0 && !(call == "health" && how == "exit") { // a bad exit is the answer "not healthy"
				t.Errorf("%s (%s): no failure was seen", call, how)
			}
		}
	}
	for _, v := range []any{push, &push, AppResult{Known: true, Log: "ASECRET"}, struct{ P AppPush }{push}} {
		if got := fmt.Sprintf("%v %+v %#v %s", v, v, v, v); strings.Contains(got, "SECRET") {
			t.Errorf("%T prints itself: %s", v, got)
		}
	}
}
