package pve

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// takenOver is a Proxmox where the number 101 goes to another VM after so many reads of its config: every later read has
// that VM's uuid. It checks the first of the operation's stops, and the first of the calls that destroy.
type takenOver struct {
	t                  *testing.T
	next               http.RoundTripper
	after              int
	destroys           string
	reads              int
	stopped, destroyed bool
	sweeps             bool // the destroy also takes the disks that only carry the VM's number
	changes            bool // no change of any kind may follow, not only no stop and no destroy
}

var configUUID = regexp.MustCompile(`uuid=[0-9a-z-]+`)

func (p *takenOver) RoundTrip(r *http.Request) (*http.Response, error) {
	call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json")
	stop, destroy := !p.stopped && call == "POST /nodes/pve1/qemu/101/status/stop", !p.destroyed && call == p.destroys
	p.stopped, p.destroyed = p.stopped || stop, p.destroyed || destroy
	p.sweeps = p.sweeps || destroy && r.URL.Query().Has("destroy-unreferenced-disks")
	if (stop || destroy || p.changes && r.Method != http.MethodGet) && p.reads > p.after {
		p.t.Errorf("read %d of the config found another VM, and %s was sent all the same", p.after+1, call)
	}
	res, err := p.next.RoundTrip(r)
	if err != nil || call != "GET /nodes/pve1/qemu/101/config" {
		return res, err
	}
	if p.reads++; p.reads > p.after {
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return nil, err
		}
		body = configUUID.ReplaceAll(body, []byte("uuid=another"))
		res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	return res, nil
}

// PVE gives the number of a VM that is gone to the next one. Whichever read of a bound operation finds that, the operation
// does not go on to stop the VM, or to destroy it or its disk.
func TestBoundOperationsHoldToOneVM(t *testing.T) {
	for name, op := range map[string]struct {
		cluster  func(t *testing.T) *Service
		run      func(ctx context.Context, s *Service) error
		destroys string
	}{
		"delete": {func(t *testing.T) *Service { s, _, _ := fencedCluster(t, nil); return s }, func(ctx context.Context, s *Service) error {
			_, err := s.RetireServer(ctx, "p1", "101", "", false)
			return err
		}, "DELETE /nodes/pve1/qemu/101"},
		"restore": {func(t *testing.T) *Service {
			b := newBackupCluster(t)
			b.cfg = strings.Replace(b.cfg, "{", `{"smbios1":"uuid=owned",`, 1)
			return b.s
		}, func(ctx context.Context, s *Service) error {
			_, err := s.RestoreServerBackup(ctx, "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
			return err
		}, "POST /nodes/pve1/qemu"},
		"rollback": {func(t *testing.T) *Service {
			return rebuildCluster(t, `{"name":"current","parent":"s2"},{"name":"s2","snaptime":2}`, &[]url.Values{}, &[]string{})
		}, func(ctx context.Context, s *Service) error {
			return s.RollbackServerSnapshot(ctx, "p1", "101", "s2", func(string) bool { return false },
				func(context.Context, VMConfig, VMConfig) error { return nil })
		}, "POST /nodes/pve1/qemu/101/snapshot/s2/rollback"},
		"rebuild": {func(t *testing.T) *Service {
			f := newRebuildSite(t)
			f.seed = ""
			return f.service()
		}, func(ctx context.Context, s *Service) error {
			_, err := runRebuild(ctx, s, rebuildReq)
			return err
		}, "POST /nodes/pve1/qemu/101/config"}, // the detach of the boot disk
	} {
		t.Run(name, func(t *testing.T) {
			for after := 1; ; after++ {
				s := op.cluster(t)
				p := &takenOver{t: t, next: s.C.http.Transport, after: after, destroys: op.destroys}
				s.C.http.Transport = p
				ctx := BindVM(context.Background(), "101", func(context.Context, string) error { return nil })
				err := op.run(ctx, s)
				if p.destroyed && p.reads <= after {
					break // no read is left at which the number could go
				}
				if after == 1 && err == nil || p.reads <= after || t.Failed() {
					t.Fatalf("another VM after %d of %d reads: destroyed %v, %v", after, p.reads, p.destroyed, err)
				}
			}
		})
	}
}

// An operation that found no VM has nothing to do with the one that has the number later.
func TestBoundOperationThatFoundNoVMRefusesALaterOne(t *testing.T) {
	list := `{"data":[]}`
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/cluster/resources":                  func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, list) },
		"GET /api2/json/cluster/nextid":                     nextIDOf(false),
		"GET /api2/json/nodes/pve1/qemu/101/status/current": say(`{"data":{"status":"running","name":"new"}}`),
		"GET /api2/json/nodes/pve1/qemu/101/config":         say(`{"data":{"name":"new","smbios1":"uuid=new"}}`),
	})
	s := &Service{C: c, PoolPrefix: "tp-"}
	ctx := BindVM(context.Background(), "101", func(context.Context, string) error { return nil })
	if vm, err := s.ResolveVM(ctx, "p1", "101"); vm != nil || err != nil {
		t.Fatalf("no VM: %v, %v", vm, err)
	}
	list = `{"data":[{"type":"qemu","vmid":101,"name":"new","node":"pve1","pool":"tp-p1"}]}`
	vm, err := s.ResolveVM(ctx, "p1", "101")
	if vm != nil {
		t.Fatalf("a later VM was answered: %v", vm)
	}
	wantConflict(t, err, "replaced by another one")
	if vm, err := s.ResolveVM(context.Background(), "p1", "101"); vm == nil || err != nil {
		t.Fatalf("the next operation must find it: %v, %v", vm, err)
	}
}
