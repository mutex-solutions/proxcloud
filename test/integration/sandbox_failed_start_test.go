//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// failedStartCluster is a sandbox cluster on which no sandbox turns Ready while its create waits. The wait reads the
// Sandbox with at most the startup budget (1 s here) left; a read with more left after it is the cleanup's.
// goneInWait deletes the Sandbox at the wait's first read, readyAfterWait turns its pod Ready at the first read after
// the wait, deleteFails fails that many deletes as an unreachable cluster.
type failedStartCluster struct {
	*sbxCluster
	goneInWait, readyAfterWait bool
	deleteFails                int

	muF            sync.Mutex
	id             string
	waited, turned bool
	deletes        int
}

func (c *failedStartCluster) GetCR(ctx context.Context, g, v, p, ns, name string) (map[string]any, error) {
	if p == sandbox.CRPlural {
		dl, ok := ctx.Deadline()
		inWait := ok && time.Until(dl) < 5*time.Second
		c.muF.Lock()
		c.id = name
		switch {
		case inWait && !c.waited:
			c.waited = true
			if c.goneInWait {
				_ = c.sbxCluster.DeleteCR(ctx, g, v, p, ns, name)
			}
		case !inWait && c.waited && c.readyAfterWait && !c.turned:
			c.turned = true
			c.sbxCluster.ready(ns, name, time.Now())
		}
		c.muF.Unlock()
	}
	return c.sbxCluster.GetCR(ctx, g, v, p, ns, name)
}

func (c *failedStartCluster) DeleteCR(ctx context.Context, g, v, p, ns, name string) error {
	if p == sandbox.CRPlural {
		c.muF.Lock()
		c.deletes++
		fail := c.deletes <= c.deleteFails
		c.muF.Unlock()
		if fail {
			return fmt.Errorf("%w: dial tcp 192.0.2.1:6443: i/o timeout", kamajik8s.ErrUnreachable)
		}
	}
	return c.sbxCluster.DeleteCR(ctx, g, v, p, ns, name)
}

func (c *failedStartCluster) state() (id string, turned bool, deletes int) {
	c.muF.Lock()
	defer c.muF.Unlock()
	return c.id, c.turned, c.deletes
}

const failedStartNativeCreate = `{"type":"SANDBOX","data":{"template":"base","timeoutSeconds":600}}`

// newFailedStartFixture is the E2B fixture (both creates on PostgreSQL) on c, with a startup budget of 1 s.
func newFailedStartFixture(t *testing.T, c *failedStartCluster) (*sbxFixture, string) {
	t.Helper()
	f, key, _ := newE2BFixture(t, gatesHold)
	f.cluster.autoReady = false
	c.sbxCluster = f.cluster
	if _, err := f.db.C("externalService").SetByID(context.Background(), "sbx", pgdoc.M{"config.sandbox.startup": pgdoc.M{"totalSeconds": 1, "schedulingSeconds": 1, "pullSeconds": 1, "runtimeSeconds": 1}}, nil); err != nil {
		t.Fatal(err)
	}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(c, es.SandboxConfig(), es.ID), nil
	})
	return f, key
}

// The delete after a failed start is tried again (#721): one try that cannot reach the cluster no longer leaves the
// sandbox and its PENDING row behind.
func TestFailedStartDeleteIsTriedAgain(t *testing.T) {
	c := &failedStartCluster{deleteFails: 1}
	f, _ := newFailedStartFixture(t, c)
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud", failedStartNativeCreate)
	id, _, deletes := c.state()
	row, err := f.rows.FindByServiceIDAndExternalID(context.Background(), "sbx", id)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusServiceUnavailable || deletes != 2 || c.count() != 0 || row != nil {
		t.Fatalf("answered %d %s; deletes tried %d, %d sandbox(es) left, row %v", code, body, deletes, c.count(), row)
	}
}

// Both creates give one answer for a sandbox that goes while it starts (#721): the native create answered 404
// "sandbox not found", the SDK-compatible one 503 with the phase.
func TestBothCreatesAnswerOneWayWhenTheSandboxGoesWhileItStarts(t *testing.T) {
	const want = "sandbox startup control-plane: sandbox disappeared during startup"
	for _, route := range []string{"native", "sdk"} {
		t.Run(route, func(t *testing.T) {
			c := &failedStartCluster{goneInWait: true}
			f, key := newFailedStartFixture(t, c)
			var code int
			var body string
			if route == "native" {
				code, body = f.do(sbxA, http.MethodPost, "/project/pa/cloud", failedStartNativeCreate)
			} else {
				code, body = f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"base","timeout":300}`)
			}
			if code != http.StatusServiceUnavailable || !strings.Contains(body, want) {
				t.Fatalf("%s create answered %d %s", route, code, body)
			}
		})
	}
}

// A failed create whose pod turns Ready before the cleanup's read is not billed (#721): it was left DELETED with
// runningSince, one billed minute.
func TestFailedCreateIsNotBilledWhenItsPodTurnsReadyAtTheCleanup(t *testing.T) {
	c := &failedStartCluster{readyAfterWait: true}
	f, _ := newFailedStartFixture(t, c)
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud", failedStartNativeCreate)
	id, turned, _ := c.state()
	row, err := f.rows.FindByServiceIDAndExternalID(context.Background(), "sbx", id)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusServiceUnavailable || !turned || c.count() != 0 {
		t.Fatalf("answered %d %s; pod turned Ready %v, %d sandbox(es) left", code, body, turned, c.count())
	}
	if row != nil {
		t.Fatalf("the failed create's row stays, the charge bills it: %v", row.Data)
	}
	if brs := f.archivedBill(); len(brs) != 0 {
		t.Fatalf("the failed create is billed: %d item(s)", len(brs))
	}
}
