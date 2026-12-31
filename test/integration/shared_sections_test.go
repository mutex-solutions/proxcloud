//go:build integration

package integration

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
)

type cancelOnWorkerTarget struct {
	*wfwKube
	cancel context.CancelFunc
}

func (k *cancelOnWorkerTarget) GetApplication(ctx context.Context, ns, name string) (map[string]any, error) {
	k.cancel()
	return k.wfwKube.GetApplication(ctx, ns, name)
}

// With the shared lock too, a Remove that began goes on after its caller left.
func TestWorkerFirewallRemoveOutlivesItsCaller(t *testing.T) {
	g := newWFWRig(t)
	g.ps.WorkLocks = g.db
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ks := kamaji.NewWithAPI(&cancelOnWorkerTarget{&wfwKube{service: "k8s", pool: "pc-p1"}, cancel}, kamaji.Config{}, "k8s")
	if _, err := g.h.UnprotectClusterWorkers(ctx, ks, "pc-c-a"); err != nil || !slices.Contains(g.wrote(), "DELETE /cluster/firewall/groups/gcluster") {
		t.Fatalf("Remove: %v, writes %v", err, g.wrote())
	}
}

// A Remove holds a renewable lease without pinning a database connection during shutdown.
func TestWorkerFirewallRemoveDoesNotHoldUpShutdown(t *testing.T) {
	g := newWFWRig(t)
	g.ps.WorkLocks = g.db
	inside, unblock := make(chan struct{}), make(chan struct{})
	var entered bool
	g.answer = func(path string) (string, bool) {
		if !entered && strings.HasPrefix(path, "/cluster/firewall/groups") {
			entered = true
			close(inside)
			<-unblock
		}
		return "", false
	}
	ks := kamaji.NewWithAPI(&wfwKube{service: "k8s", pool: "pc-p1"}, kamaji.Config{}, "k8s")
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	done, closed := make(chan error, 1), make(chan struct{})
	go func() { _, err := g.h.UnprotectClusterWorkers(ctx, ks, "pc-c-a"); done <- err }()
	defer func() { close(unblock); <-done }()
	select {
	case <-inside:
	case <-time.After(10 * time.Second):
		t.Fatal("Remove never reached the provider")
	}
	leave()
	go func() { _ = g.db.Close(context.Background()); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the database pools did not close while a Remove was running")
	}
}
