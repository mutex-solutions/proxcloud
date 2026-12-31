package metal_test

import (
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// The script runs to its end against programs that only write down their arguments. Of all files it removes the CNI
// configuration only: Cilium leaves the machine's cgroup tree mounted under /run/cilium, where rm fails.
func TestWorkerResetScript(t *testing.T) {
	bin := t.TempDir()
	for name, body := range map[string]string{
		"id": "echo 0", "systemctl": `echo "systemctl $*"`, "kubeadm": `echo "kubeadm $*"`, "rm": `echo "rm $*"`, "ip": "exit 1",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh")
	cmd.Env = []string{"PATH=" + bin}
	cmd.Stdin = strings.NewReader(metal.WorkerResetScript)
	out, err := cmd.CombinedOutput()
	want := "systemctl disable --now kubelet\n" +
		"kubeadm reset --force --cri-socket unix:///run/containerd/containerd.sock\n" +
		"rm -f /etc/cni/net.d/05-cilium.conflist\n" +
		"Done. "
	if err != nil || !strings.HasPrefix(string(out), want) || !strings.HasPrefix(metal.WorkerResetScript, "#!/bin/sh\n") {
		t.Fatalf("%v: %s", err, out)
	}
}

// A binding ends only through its detach: once, never backwards, and with the cluster API blocked for as long as a
// certificate of the machine can live.
func TestDetachWorker(t *testing.T) {
	ctx, db, s, l, in, c, hold := plannedWorker(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func() metal.WorkerIntent {
		t.Helper()
		out, err := s.WorkerIntent(ctx, l.ID, "w")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	blocked := func(want ...string) {
		t.Helper()
		if got, err := s.BlockedEndpoints(ctx, l.ID); err != nil || !slices.Equal(got, want) {
			t.Fatalf("blocked %v, want %v: %v", got, want, err)
		}
	}
	guard := func() error { return s.GuardWorkerDetach(ctx, "k8s", "p", "c", "app", "w") }
	detach := func(ref string, force bool) (metal.WorkerIntent, bool, error) {
		return s.DetachWorker(ctx, l.ID, "w", metal.DetachRequest{EvidenceRef: ref, Force: force}, "operator")
	}
	if _, _, err := detach("OPS-1", true); !workerConflict(err) {
		t.Fatal("a planning hold was detached", err)
	}
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 5, netip.MustParseAddr("192.0.2.5"), "operator"); err != nil {
		t.Fatal(err)
	}
	// Bound, but the machine never joined: this is the way out.
	out, changed, err := detach("OPS-1", false)
	if err != nil || !changed || out.State != metal.WorkerLeaving || out.Detach.Step != metal.DetachDrain || out.ResetScript != "" {
		t.Fatalf("%+v %t %v", out, changed, err)
	}
	if _, changed, err := detach("OPS-1", false); err != nil || changed {
		t.Fatal("a repeat", changed, err)
	}
	if _, _, err := detach("OPS-2", false); !workerConflict(err) {
		t.Fatal("other evidence without force", err)
	}
	blocked() // the drain needs the kubelet
	if err := s.ReleaseWorker(ctx, read()); !workerConflict(err) {
		t.Fatal("released before the fence", err)
	}
	if guard() != nil || !workerConflict(s.GuardWorkerBinding(ctx, "k8s", "p", "c", "app", "w")) {
		t.Fatal("writer of a leaving binding", guard())
	}
	if err := s.StepWorkerDetach(ctx, read(), metal.DetachReset, "the reset"); err != nil {
		t.Fatal(err)
	}
	now := read()
	if now.Detach.WaitingFor != "the reset" || now.Detach.EvidenceRef != "OPS-1" || now.ResetScript == "" {
		t.Fatalf("%+v", now.Detach)
	}
	if out, changed, err := detach("OPS-3", true); err != nil || !changed || out.Detach.Step != metal.DetachFence || !out.Detach.Force {
		t.Fatalf("force for a machine that died: %+v %t %v", out, changed, err)
	}
	if err := s.StepWorkerDetach(ctx, now, metal.DetachReset, ""); !workerConflict(err) {
		t.Fatal("a pass from before the force went back", err)
	}
	blocked("192.0.2.5")
	lost := func(force bool) (metal.WorkerIntent, bool, error) {
		return s.DetachWorker(ctx, l.ID, "w", metal.DetachRequest{EvidenceRef: "OPS-9", Force: force, ClusterLost: true}, "operator")
	}
	if _, _, err := lost(false); !errors.Is(err, metal.ErrInvalid) {
		t.Fatal("a lost cluster cannot be drained", err)
	}
	if out, changed, err := lost(true); err != nil || !changed || !out.Detach.ClusterLost || out.Detach.Step != metal.DetachFence {
		t.Fatalf("the cluster is lost during the fence: %+v %t %v", out, changed, err)
	}
	if _, changed, err := lost(true); err != nil || changed {
		t.Fatal("a repeat", changed, err)
	}
	if _, _, err := detach("OPS-10", true); !workerConflict(err) || !read().Detach.ClusterLost {
		t.Fatal("a later request took it back", err)
	}
	for range 2 {
		if err := s.ReleaseWorker(ctx, read()); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := s.LeavingWorkers(ctx); err != nil || len(left) != 0 {
		t.Fatal(left, err)
	}
	if now, err := s.Lease(ctx, l.ID); err != nil || now.Revision != 10 {
		t.Fatal("bind, detach, force, lost and release are one revision each:", now.Revision, err)
	}
	if err := s.GuardWorkerRelease(ctx, "k8s", "p", "c", "app"); err != nil {
		t.Fatal("the cluster stays held", err)
	}
	if !workerConflict(guard()) {
		t.Fatal("a released intent still writes")
	}

	// Never joined and no credential: nothing to block. After that the certificate decides, or the lease if its end is
	// not known.
	blocked()
	exec(`UPDATE metal_worker_intents SET node_uid='uid'`)
	blocked("192.0.2.5")
	exec(`UPDATE metal_worker_intents SET access_until=now()+interval '1 hour',node_uid=''`)
	blocked("192.0.2.5")

	// The same cluster again: its block goes with the binding, not with the hold.
	in.Revision, in.RequestID = 10, "w2"
	hold = recordWorker(t, ctx, s, l, in, c)
	blocked("192.0.2.5")
	if _, err := s.BeginWorkerBinding(ctx, hold, c, 11, netip.MustParseAddr("192.0.2.5"), "operator"); err != nil {
		t.Fatal(err)
	}
	blocked()
	exec(`UPDATE metal_worker_intents SET endpoint='192.0.2.6' WHERE id='w2'`)
	blocked("192.0.2.5")
	exec(`UPDATE metal_worker_intents SET access_until=$1 WHERE id='w'`, time.Now().Add(-time.Minute))
	blocked()

	// A Node that another pass recorded is never replaced.
	exec(`UPDATE metal_worker_intents SET state='active',node_uid='uid' WHERE id='w2'`)
	if _, _, err := s.DetachWorker(ctx, l.ID, "w2", metal.DetachRequest{EvidenceRef: "OPS-4"}, "operator"); err != nil {
		t.Fatal(err)
	}
	stale, err := s.WorkerIntent(ctx, l.ID, "w2")
	if err != nil {
		t.Fatal(err)
	}
	stale.NodeUID = "other"
	if err := s.StepWorkerDetach(ctx, stale, metal.DetachReset, ""); !workerConflict(err) {
		t.Fatal(err)
	}
}
