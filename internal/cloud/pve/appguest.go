package pve

// appguest.go — an app inside its server: its files, its scripts and the version of its certificate. A command in the
// guest is root there, so right before each command and each file the VM is proved to be the one the app's record names
// (appShell, appVM): a call is many requests, and Proxmox gives the number of a VM that is gone to the next one.
//
// In the guest, all of it root's alone (directories 0700, files 0600):
//
//	/opt/proxcloud-app/<digest>/<role>/…   the files of one version of the app; "current" links to the one in use
//	/etc/proxcloud-app/env, secrets/, tls/ what the scripts read; tls-applied names the certificate in use
//	/run/proxcloud-app/once/, log/, push/  secrets for one run, output of a step, a push under way: gone with a restart
//
// The guest's agent gives a file it creates mode 0666, so each file is made first, empty and 0600, under a name that ends
// in .new; the agent fills it, and the last command of a push moves it in place.
//
// The commands are fixed text. Names reach them as arguments and are checked here; contents travel by GuestWriteFile
// alone. What a guest prints, and Proxmox's words about a call into it, are in no error: both can hold a secret.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AppGuest names the server of an app as its record has it. UUID is the SMBIOS uuid the server was created with.
type AppGuest struct{ ProjectID, ServerID, UUID string }

// ErrAppGuestAway: the app's server is off, paused or still starting, or its host or its guest agent does not
// answer. Nothing was found wrong: ask again later.
var ErrAppGuestAway = errors.New("pve app: the server is off, busy or does not answer")

var errAppGuestStopped = fmt.Errorf("%w: stopped", ErrAppGuestAway)

// ErrAppGuestLocked distinguishes a provider operation such as a backup from a guest that does not answer.
var ErrAppGuestLocked = errors.New("pve app: the VM is locked")

// AppPush is all that a role's scripts find in the guest. A secret, a once file or a certificate that is not in it is
// taken away.
type AppPush struct {
	Digest  string            // SHA-256 of Archive, in hex
	Archive []byte            // tar.gz
	Env     string            `json:"-"`
	Secrets map[string]string `json:"-"` // by key
	Once    map[string]string `json:"-"` // by key; EndApp takes them away
	Chain   string            `json:"-"` // PEM; "" with Key: the role has no certificate
	Key     string            `json:"-"`
}

func (AppPush) String() string       { return "[app files redacted]" }
func (AppPush) GoString() string     { return "[app files redacted]" }
func (AppPush) LogValue() slog.Value { return slog.StringValue("[app files redacted]") }

// AppStep is one attempt at the apply script of a role.
type AppStep struct {
	Run, Role string
	Attempt   int
	Timeout   time.Duration
	BootID    string // optional: do not start after a reboot that lost one-time files
}

// AppResult is how a step stands. Known is false when the guest knows no such step: it was never started, it was ended,
// or the server was restarted since, which also took the once files. Exit and Log are set when it is neither running nor
// unknown: Exit as a shell has it (128 and the signal's number), 124 when its time was over. Log is the end of what the
// script printed and can hold secrets: it goes sealed into the app's record and nowhere else.
type AppResult struct {
	Running, Known bool
	Exit           int
	Log            string `json:"-"`
}

func (r AppResult) String() string {
	return fmt.Sprintf("{Running:%t Known:%t Exit:%d Log:[redacted]}", r.Running, r.Known, r.Exit)
}
func (r AppResult) GoString() string     { return r.String() }
func (r AppResult) LogValue() slog.Value { return slog.StringValue(r.String()) }

// appCallTimeout is the limit of a whole call, which is many requests.
var appCallTimeout = time.Minute

const (
	// appFileMax is what one GuestWriteFile carries here; Proxmox takes about 45 KiB.
	appFileMax = 40 << 10
	// appBadDigest is the exit code of appUnpack for an archive that is not the one that was sent.
	appBadDigest = 4

	// appDirs names the directories; at answers where a file of a push belongs.
	appDirs = `set -e
umask 077
O=/opt/proxcloud-app E=/etc/proxcloud-app R=/run/proxcloud-app
at() { case $1 in once/* | push/*) echo "$R/$1" ;; *) echo "$E/$1" ;; esac; }
`
	// appPrepare makes the directories and every file of the push, empty, and says whether the guest has the app's
	// files. What a cut push left goes. Arguments: the digest, the files.
	appPrepare = appDirs + `D=$1; shift
mkdir -p $O $E/secrets $E/tls $R/once $R/log
chmod 0700 $O $E $E/secrets $E/tls $R $R/once $R/log
rm -rf $R/push $O/*.new $E/*.new $E/secrets/*.new $E/tls/*.new $R/once/*.new
mkdir $R/push
for n; do : > "$(at "$n").new"; done
if [ -d $O/$D ]; then echo have; else echo need; fi`
	// appUnpack puts the parts together and unpacks them. The directory gets its name when it is whole.
	appUnpack = appDirs + `D=$1
cat $R/push/*.new | base64 -d > $R/push/archive
[ "$(sha256sum < $R/push/archive | cut -c1-64)" = "$D" ] || exit 4
mkdir $O/$D.new
tar -xzf $R/push/archive -C $O/$D.new --no-same-owner --no-same-permissions
sync -f $O
mv -T $O/$D.new $O/$D`
	// appInstall moves the files in place, takes away those that are not wanted any more, and makes the version the
	// current one last. Arguments: the digest, the files.
	appInstall = appDirs + `D=$1; shift
[ -d $O/$D ]
sync -f $E
for n; do mv -f "$(at "$n").new" "$(at "$n")"; done
for d in secrets tls once; do
  for f in "$(at $d/)"*; do
    [ -e "$f" ] || continue
    case " $* " in *" $d/${f##*/} "*) ;; *) rm -rf "$f" ;; esac
  done
done
rm -rf $R/push
ln -sfn $D $O/current.new
mv -fT $O/current.new $O/current`
	// appStart starts apply as a unit of its own, so that neither the agent's command nor its restart ends it, and
	// nothing of its output reaches the journal. Arguments: the unit, the role, the seconds.
	appStart = appDirs + `U=$1 A=$2 T=$3
[ -z "${4:-}" ] || [ "$4" = "$(cat /proc/sys/kernel/random/boot_id)" ]
s=$(systemctl show -p LoadState --value "$U")
[ "$s" = not-found ] || exit 0
mkdir -p $R/log
L=$R/log/$U
: > "$L"
exec systemd-run --quiet --no-block --unit="$U" -p Type=oneshot -p RemainAfterExit=yes -p TimeoutStartSec="$T" -p StandardOutput=append:"$L" -p StandardError=inherit /bin/sh $O/current/$A/apply`
	appPoll = appDirs + `systemctl show -p LoadState -p ActiveState -p Result -p ExecMainCode -p ExecMainStatus "$1"
echo log
tail -c 16384 "$R/log/$1" 2>/dev/null || :`
	// appEnd takes the secrets first: they go even when the unit does not stop in time. Stop and reset-failed also fail
	// for a unit that is not there, so what counts is that systemd answers and does not know the unit any more; it
	// forgets one a moment after its end.
	appEnd = appDirs + `rm -rf $R/once "$R/log/$1"
timeout 15 systemctl stop "$1" >/dev/null 2>&1 || :
timeout 3 systemctl reset-failed "$1" >/dev/null 2>&1 || :
for i in 1 2 3 4 5; do
  [ "$(timeout 1 systemctl show -p LoadState --value "$1" 2>/dev/null)" != not-found ] || exit 0
  sleep 0.2
done
exit 1`
	appHealthy = appDirs + `exec timeout -k 5 20 /bin/sh $O/current/$1/health </dev/null >/dev/null 2>&1`
	appBooted  = `cat /proc/sys/kernel/random/boot_id; cloud-init status 2>/dev/null || :`
	appMarkTLS = appDirs + `mkdir -p $E
echo "$1" > $E/tls-applied.new
mv -f $E/tls-applied.new $E/tls-applied`
	appReadTLS = appDirs + `cat $E/tls-applied 2>/dev/null || :`
)

var (
	appDigestRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	appRoleRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	appRunRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	appKeyRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	appVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)
	appBootIDRe  = regexp.MustCompile(`^[0-9a-f-]{36}$`)
)

// unit is the step's unit in the guest. No name holds an underscore, so two steps never share one.
func (p AppStep) unit() (string, error) {
	if !appRunRe.MatchString(p.Run) || !appRoleRe.MatchString(p.Role) || p.Attempt < 0 {
		return "", errors.New("pve app: the step has no valid name")
	}
	return fmt.Sprintf("proxcloud-app-%s_%s_%d.service", p.Run, p.Role, p.Attempt), nil
}

// isAppVM is nil while vmid is the VM of uuid, ErrOtherVM once it is another one. It reads the values in effect: a uuid
// that somebody only set for the next start does not make a running VM the record's.
func (s *Service) isAppVM(ctx context.Context, node string, vmid int, uuid string) error {
	cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid)
	if err == nil && vmConfigUUID(cfg) != uuid {
		return ErrOtherVM
	}
	return err
}

// appVM is the VM the record names, by pool, number and uuid; it may be off. ErrOtherVM when the number holds another VM.
func (s *Service) appVM(ctx context.Context, g AppGuest) (*ClusterResource, error) {
	if g.ProjectID == "" || g.UUID == "" {
		return nil, errors.New("pve app: the record does not say which VM the app's server is")
	}
	vm, err := s.ResolveVM(ctx, g.ProjectID, g.ServerID)
	switch {
	case err != nil:
		return nil, err
	case vm == nil:
		return nil, fmt.Errorf("%w: server %s", ErrNotInProject, g.ServerID)
	case vm.NodeDown || vm.StatusErr != nil:
		return nil, ErrAppGuestAway
	}
	if err := s.isAppVM(ctx, vm.Node, vm.VMID, g.UUID); err != nil {
		return nil, err
	}
	if vm.Lock != "" {
		return nil, ErrAppGuestLocked
	}
	return vm, nil
}

// appShell is the one way into an app's server. Each of its calls proves the VM first (vm).
type appShell struct {
	s *Service
	g AppGuest
}

// vm is the record's VM (appVM), and it runs.
func (v appShell) vm(ctx context.Context) (*ClusterResource, error) {
	vm, err := v.s.appVM(ctx, v.g)
	if err == nil && vm.Status != "running" {
		if vm.Status == "stopped" {
			return nil, errAppGuestStopped
		}
		return nil, ErrAppGuestAway
	}
	return vm, err
}

// write fills a file that appPrepare made.
func (v appShell) write(ctx context.Context, step, path, content string) error {
	vm, err := v.vm(ctx)
	if err != nil {
		return err
	}
	return appCallError(step, v.s.C.GuestWriteFile(ctx, vm.Node, vm.VMID, path, content))
}

// run runs one of the scripts above. step says in an error what was being done.
func (v appShell) run(ctx context.Context, step, script string, args ...string) (exit int, out string, err error) {
	return v.runFor(ctx, guestTimeout, step, script, args...)
}

func (v appShell) runFor(ctx context.Context, limit time.Duration, step, script string, args ...string) (exit int, out string, err error) {
	vm, err := v.vm(ctx)
	if err != nil {
		return 0, "", err
	}
	exit, out, _, err = v.s.C.GuestRun(ctx, vm.Node, vm.VMID, limit, append([]string{"sh", "-c", script, "sh"}, args...)...)
	return exit, out, appCallError(step, err)
}

// must is run for a script whose every exit code but 0 is an error.
func (v appShell) must(ctx context.Context, step, script string, args ...string) (string, error) {
	exit, out, err := v.run(ctx, step, script, args...)
	if err == nil && exit != 0 {
		err = fmt.Errorf("pve app: %s: the command ended with exit code %d", step, exit)
	}
	return out, err
}

// appCallError says how a call into the guest failed, without a word of the guest's or of Proxmox's about it.
func appCallError(step string, err error) error {
	var ae *APIError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("pve app: %s: %w", step, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("pve app: %s did not finish in time: %w", step, context.DeadlineExceeded)
	case IsForbidden(err):
		return conflictf("The provider's API token cannot run commands in the app's server (it needs VM.GuestAgent.Unrestricted and VM.GuestAgent.Audit)")
	case errors.As(err, &ae) && ae.Status < 500:
		return fmt.Errorf("pve app: %s: Proxmox refused the call with status %d", step, ae.Status)
	}
	return fmt.Errorf("%w (%s)", ErrAppGuestAway, step)
}

// AppVMThere says whether the app's VM still exists: false when its number is free or another VM has it, an error when
// that cannot be told. The VM may be off.
func (s *Service) AppVMThere(ctx context.Context, g AppGuest) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	vmid, err := strconv.Atoi(g.ServerID)
	if err != nil || g.ProjectID == "" || g.UUID == "" {
		return false, errors.New("pve app: the record does not say which VM the app's server is")
	}
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return false, err
	}
	if rows == nil {
		return false, errors.New("pve: the VM list came back without data")
	}
	for _, r := range rows {
		if r.Type == "qemu" && r.VMID == vmid && r.Pool == s.PoolFor(g.ProjectID) {
			switch err := s.isAppVM(ctx, r.Node, vmid, g.UUID); {
			case err == nil:
				return true, nil
			case !errors.Is(err, ErrOtherVM):
				return false, err
			}
		}
	}
	return false, s.VMGone(ctx, rows, vmid, g.UUID)
}

// AppGuestBooted answers the boot id and the IPv4 addresses of a guest that has finished its start, cloud-init included;
// how cloud-init ended is the scripts' business. ErrAppGuestAway until then. The addresses are the guest's own word.
func (s *Service) AppGuestBooted(ctx context.Context, g AppGuest) (bootID string, addresses []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	v := appShell{s, g}
	const step = "reading the start of the server"
	out, err := v.must(ctx, step, appBooted)
	if err != nil {
		return "", nil, err
	}
	// The plain form, which every version of cloud-init prints: "status: done".
	boot, rest, _ := strings.Cut(out, "\n")
	status := ""
	for line := range strings.Lines(rest) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "status:"); ok {
			status = strings.TrimSpace(v)
		}
	}
	if !appBootIDRe.MatchString(boot) || !slices.Contains([]string{"done", "degraded", "degraded done", "degraded error", "disabled", "error"}, status) {
		return "", nil, fmt.Errorf("%w (cloud-init has not finished)", ErrAppGuestAway)
	}
	vm, err := v.vm(ctx)
	if err != nil {
		return "", nil, err
	}
	ifaces, err := s.C.AgentNetworkInterfaces(ctx, vm.Node, vm.VMID)
	if err != nil {
		return "", nil, appCallError(step, err)
	}
	for _, i := range ifaces {
		for _, a := range i.IPAddresses {
			if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Is4() && !ip.IsLoopback() {
				addresses = append(addresses, ip.String())
			}
		}
	}
	return boot, addresses, nil
}

// PushApp brings the app's files, settings, secrets and certificate into the guest and starts nothing. The archive is
// sent only when the guest does not have it. It may run again at any time; one that was cut leaves every file under its
// final name whole.
func (s *Service) PushApp(ctx context.Context, g AppGuest, p AppPush) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	if sum := sha256.Sum256(p.Archive); !appDigestRe.MatchString(p.Digest) || hex.EncodeToString(sum[:]) != p.Digest {
		return errors.New("pve app: the app's archive is not the one its digest names")
	}
	if (p.Chain == "") != (p.Key == "") {
		return errors.New("pve app: the certificate has no key, or the key no certificate")
	}
	files := map[string]string{"env": p.Env}
	for dir, in := range map[string]map[string]string{"secrets/": p.Secrets, "once/": p.Once} {
		for key, value := range in {
			if !appKeyRe.MatchString(key) {
				return errors.New("pve app: a secret has no valid name")
			}
			files[dir+key] = value
		}
	}
	if p.Chain != "" {
		files["tls/fullchain.pem"], files["tls/privkey.pem"] = p.Chain, p.Key
	}
	names := slices.Sorted(maps.Keys(files))
	for _, n := range names {
		if len(files[n]) > appFileMax {
			return fmt.Errorf("pve app: %s is larger than %d KiB", n, appFileMax>>10)
		}
	}
	var parts []string
	for part := range slices.Chunk([]byte(base64.StdEncoding.EncodeToString(p.Archive)), appFileMax) {
		n := fmt.Sprintf("push/%03d", len(parts))
		parts, files[n] = append(parts, n), string(part)
	}

	v := appShell{s, g}
	write := func(step string, names []string) error {
		for _, n := range names {
			dir := "/etc/proxcloud-app/"
			if strings.HasPrefix(n, "once/") || strings.HasPrefix(n, "push/") {
				dir = "/run/proxcloud-app/"
			}
			if files[n] == "" {
				continue // it was made empty
			}
			if err := v.write(ctx, step, dir+n+".new", files[n]); err != nil {
				return err
			}
		}
		return nil
	}
	out, err := v.must(ctx, "preparing the app's directories", appPrepare, slices.Concat([]string{p.Digest}, parts, names)...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "have" {
		const step = "bringing the app's files"
		if err := write(step, parts); err != nil {
			return err
		}
		switch exit, _, err := v.run(ctx, step, appUnpack, p.Digest); {
		case err != nil:
			return err
		case exit == appBadDigest:
			return errors.New("pve app: the app's archive reached the server damaged")
		case exit != 0:
			return fmt.Errorf("pve app: %s: the command ended with exit code %d", step, exit)
		}
	}
	if err := write("bringing the app's settings", names); err != nil {
		return err
	}
	_, err = v.must(ctx, "putting the app's files in place", appInstall, append([]string{p.Digest}, names...)...)
	return err
}

// StartApp starts the apply script of the files last pushed and does not wait for it. The same step again starts nothing
// while the guest knows it, ended or not.
func (s *Service) StartApp(ctx context.Context, g AppGuest, p AppStep) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	unit, err := p.unit()
	if err != nil {
		return err
	}
	if p.Timeout < time.Second { // 0 would be no limit to systemd
		return errors.New("pve app: the step has no time limit")
	}
	if p.BootID != "" && !appBootIDRe.MatchString(p.BootID) {
		return errors.New("pve app: the step has no valid boot ID")
	}
	args := []string{unit, p.Role, strconv.Itoa(int(p.Timeout.Seconds()))}
	if p.BootID != "" {
		args = append(args, p.BootID)
	}
	v := appShell{s, g}
	_, err = v.must(ctx, "starting the app's script", appStart, args...)
	return err
}

// PollApp reads how a step stands. It does not wait for its end.
func (s *Service) PollApp(ctx context.Context, g AppGuest, p AppStep) (AppResult, error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	unit, err := p.unit()
	if err != nil {
		return AppResult{}, err
	}
	v := appShell{s, g}
	out, err := v.must(ctx, "reading the app's script", appPoll, unit)
	if err != nil {
		return AppResult{}, err
	}
	return parseAppPoll(out)
}

// parseAppPoll reads what appPoll prints: systemd's properties, a line "log", the end of the script's output.
func parseAppPoll(out string) (AppResult, error) {
	head, log, ok := strings.Cut(out, "\nlog\n")
	prop := map[string]string{}
	for line := range strings.SplitSeq(head, "\n") {
		k, v, _ := strings.Cut(line, "=")
		prop[k] = strings.TrimSpace(v)
	}
	if ok && prop["LoadState"] == "not-found" {
		return AppResult{}, nil
	}
	status, err := strconv.Atoi(prop["ExecMainStatus"])
	if !ok || err != nil || prop["LoadState"] != "loaded" || prop["ActiveState"] == "" {
		return AppResult{}, errors.New("pve app: the server does not say how the app's script stands")
	}
	if a := prop["ActiveState"]; a != "active" && a != "failed" { // queued, at work, or being stopped
		return AppResult{Running: true, Known: true}, nil
	}
	r := AppResult{Known: true, Exit: status, Log: strings.ToValidUTF8(log, "")}
	switch {
	case prop["Result"] == "timeout":
		r.Exit = 124
	case prop["ExecMainCode"] == "2" || prop["ExecMainCode"] == "3": // killed by a signal, with or without a core
		r.Exit = 128 + status
	case prop["Result"] != "success" && status == 0: // it never ran
		r.Exit = 1
	}
	return r, nil
}

// EndApp takes the once files, the step's output and its unit away, and stops the script when it still runs. Twice is no
// error.
func (s *Service) EndApp(ctx context.Context, g AppGuest, p AppStep) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	unit, err := p.unit()
	if err != nil {
		return err
	}
	v := appShell{s, g}
	_, err = v.must(ctx, "ending the app's script", appEnd, unit)
	return err
}

// AppHealth runs the health script of a role, 20 seconds at most, and says whether it ended with 0. Its output is thrown
// away.
func (s *Service) AppHealth(ctx context.Context, g AppGuest, role string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	if !appRoleRe.MatchString(role) {
		return false, errors.New("pve app: the role has no valid name")
	}
	v := appShell{s, g}
	exit, _, err := v.run(ctx, "checking the app's health", appHealthy, role)
	return err == nil && exit == 0, err
}

// MarkAppTLS records in the guest the version of the certificate that an apply brought into use. PushApp never does: a
// certificate that was only pushed is not served yet.
func (s *Service) MarkAppTLS(ctx context.Context, g AppGuest, version string) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	if !appVersionRe.MatchString(version) {
		return errors.New("pve app: the certificate has no valid version")
	}
	v := appShell{s, g}
	_, err := v.must(ctx, "marking the certificate in use", appMarkTLS, version)
	return err
}

// AppTLSVersion is the version MarkAppTLS wrote last, "" when there is none.
func (s *Service) AppTLSVersion(ctx context.Context, g AppGuest) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	v := appShell{s, g}
	out, err := v.must(ctx, "reading the certificate in use", appReadTLS)
	if out = strings.TrimSpace(out); err != nil || !appVersionRe.MatchString(out) {
		return "", err
	}
	return out, nil
}
