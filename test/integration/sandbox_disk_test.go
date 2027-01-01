//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// evict ends the sandbox's pod as the kubelet and the sandbox controller do when it goes over its disk limit.
func (c *sbxCluster) evict(ns, id string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	when := at.UTC().Format(time.RFC3339)
	c.crs[ns+"/"+id]["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "lastTransitionTime": when},
		map[string]any{"type": "Finished", "status": "True", "reason": "PodFailed", "lastTransitionTime": when}}}
}

type evictedPods struct{ *sbxCluster }

func (c evictedPods) GetCore(_ context.Context, _, _, _ string) (map[string]any, error) {
	return map[string]any{"status": map[string]any{"phase": "Failed", "reason": "Evicted", "message": `Container main exceeded its local ephemeral storage limit "10Gi". `}}, nil
}

// A sandbox evicted over its disk limit: the console's list shows its end and the reason, the E2B API answers 404 with
// the reason and lists it no more, and a delete removes it and keeps the end its charge stops at.
func TestEvictedSandboxOverTheAPIs(t *testing.T) {
	ctx := context.Background()
	f, keyA, keyB := newE2BFixture(t, gatesHold)
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(evictedPods{f.cluster}, es.SandboxConfig(), es.ID), nil
	})
	id := f.e2bCreate(keyA)
	at := time.Now().UTC().Truncate(time.Second)
	f.cluster.evict(sandbox.NamespaceFor("pa"), id, at)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/sandboxes/" + id, ""},
		{http.MethodPost, "/sandboxes/" + id + "/timeout", `{"timeout":600}`},
		{http.MethodPost, "/sandboxes/" + id + "/connect", `{"timeout":600}`},
	} {
		if code, body := f.e2b(keyA, c.method, c.path, c.body); code != http.StatusNotFound || !strings.Contains(body, "10 GiB of disk") {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
		}
		if code, body := f.e2b(keyB, c.method, c.path, c.body); code != http.StatusNotFound || strings.Contains(body, "disk") {
			t.Errorf("another project, %s %s: %d %s", c.method, c.path, code, body)
		}
	}
	if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != http.StatusOK || strings.Contains(body, id) {
		t.Errorf("list: %d %s", code, body)
	}
	if code, body := f.do(sbxA, http.MethodPost, "/project/pa/resource?type=SANDBOX", ""); code != http.StatusOK || !strings.Contains(body, `"endReason"`) {
		t.Fatalf("console list: %d %s", code, body)
	}
	row, err := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id)
	if err != nil || row == nil || row.Data["status"] != sandbox.StatusDeleted || row.Data["endedAt"] != at.Format(time.RFC3339) {
		t.Fatalf("row: %+v %v", row, err)
	}
	if code, body := f.do(sbxA, http.MethodDelete, "/project/pa/cloud/"+row.ID, ""); code >= 300 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if left, _ := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id); left != nil || f.cluster.count() != 0 {
		t.Errorf("after the delete: row %+v, %d sandboxes on the cluster", left, f.cluster.count())
	}
	bill := f.archivedBill()
	if len(bill) != 1 || bill[0].DeletedAt == nil || bill[0].DeletedAt.After(at.Add(2*time.Minute)) {
		t.Errorf("bill: %+v", bill)
	}
}

// A capture that unpacks past the limit is refused with words the project can use, and leaves no snapshot behind.
func TestSnapshotThatUnpacksTooLargeIsRefused(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	id := f.e2bCreate(key)
	pc.huge = true
	code, body := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"big"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "20 GiB") {
		t.Fatalf("large capture: %d %s", code, body)
	}
	if _, list := f.do(sbxA, http.MethodGet, "/project/pa/sandbox-templates", ""); strings.Contains(list, `"big"`) || len(pc.pods) != 0 {
		t.Errorf("left behind: %s, %d assembly pods", list, len(pc.pods))
	}
	if code, body := f.e2b(key, http.MethodGet, "/sandboxes/"+id, ""); code != http.StatusOK {
		t.Errorf("the sandbox runs on: %d %s", code, body)
	}
	pc.huge = false
	if code, body := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"big"}`); code != http.StatusCreated {
		t.Errorf("a small capture afterwards: %d %s", code, body)
	}
}

// syncInDelete runs a part of a sync just before the sandbox goes from the cluster, or just after.
type syncInDelete struct {
	evictedPods
	list, gone func()
}

func (c syncInDelete) DeleteCR(ctx context.Context, group, version, plural, ns, name string) error {
	if c.list != nil {
		c.list()
	}
	err := c.evictedPods.DeleteCR(ctx, group, version, plural, ns, name)
	if c.gone != nil {
		c.gone()
	}
	return err
}

// listedBefore is the sandbox sync with the list it took earlier.
type listedBefore struct {
	*sandbox.SyncProvider
	items []cloud.CloudResource
}

func (p listedBefore) List(context.Context) ([]cloud.CloudResource, error) { return p.items, nil }

// A sync that listed an evicted sandbox while it was being deleted writes no second row of the same run.
func TestDeleteOfAnEvictedSandboxIsBilledOnce(t *testing.T) {
	ctx := context.Background()
	f, key, _ := newE2BFixture(t, gatesHold)
	var startedAt time.Time
	sync := listedBefore{}
	api := syncInDelete{evictedPods: evictedPods{f.cluster}}
	api.list = func() {
		startedAt = time.Now().UTC()
		es, err := f.es.Get(ctx, "sbx")
		if err != nil {
			t.Fatal(err)
		}
		sync.SyncProvider = sandbox.NewWithAPI(api.evictedPods, es.SandboxConfig(), es.ID).SyncProvider("az1", "pa")
		if sync.items, err = sync.SyncProvider.List(ctx); err != nil || len(sync.items) != 1 {
			t.Fatalf("list: %v %v", sync.items, err)
		}
	}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(api, es.SandboxConfig(), es.ID), nil
	})
	id := f.e2bCreate(key)
	f.cluster.evict(sandbox.NamespaceFor("pa"), id, time.Now())
	row, err := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id)
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	if code, body := f.do(sbxA, http.MethodDelete, "/project/pa/cloud/"+row.ID, ""); code >= 300 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if _, err := providers.Reconcile(ctx, sync, f.rows, "sbx", startedAt); err != nil {
		t.Fatal(err)
	}
	if left, _ := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id); left != nil {
		t.Errorf("a second row: %+v", left)
	}
	if bill := f.archivedBill(); len(bill) != 1 {
		t.Errorf("billed %d times", len(bill))
	}
}

// A delete that is the first to see the eviction saves its end before the sandbox goes: a sync that finds the sandbox
// gone before the delete is done archives the row with that end, not with the time it looked.
func TestDeleteSavesTheEndOfAnEvictedSandbox(t *testing.T) {
	ctx := context.Background()
	for name, remove := range map[string]func(t *testing.T, f *sbxFixture, rowID string){
		"delete": func(t *testing.T, f *sbxFixture, rowID string) {
			if code, body := f.do(sbxA, http.MethodDelete, "/project/pa/cloud/"+rowID, ""); code >= 300 {
				t.Fatalf("delete: %d %s", code, body)
			}
		},
		"project teardown": func(t *testing.T, f *sbxFixture, _ string) {
			if err := f.h.TeardownProject(ctx, "pa"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, key, _ := newE2BFixture(t, gatesHold)
			id := f.e2bCreate(key)
			ns := sandbox.NamespaceFor("pa")
			start := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Minute) // it ran 59 seconds of that minute
			row, err := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id)
			if err != nil || row == nil || row.Data["status"] != sandbox.StatusRunning {
				t.Fatalf("row: %+v %v", row, err)
			}
			now := time.Now().UTC()
			row.Data["runningSince"], row.UpdatedAt = start.Format(time.RFC3339), &now
			if saved, err := f.rows.Update(ctx, row); err != nil || saved == nil {
				t.Fatal(saved, err)
			}
			f.cluster.mu.Lock()
			f.cluster.crs[ns+"/"+id]["metadata"].(map[string]any)["annotations"].(map[string]any)[sandbox.AnnotationRunningSince] = start.Format(time.RFC3339)
			f.cluster.mu.Unlock()
			f.cluster.evict(ns, id, start.Add(59*time.Second))

			synced := 0
			api := syncInDelete{evictedPods: evictedPods{f.cluster}}
			api.gone = func() {
				synced++
				es, err := f.es.Get(ctx, "sbx")
				if err != nil {
					t.Fatal(err)
				}
				p := sandbox.NewWithAPI(api.evictedPods, es.SandboxConfig(), es.ID).SyncProvider("az1", "pa")
				if _, err := providers.Reconcile(ctx, p, f.rows, "sbx", time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			}
			f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
				return sandbox.NewWithAPI(api, es.SandboxConfig(), es.ID), nil
			})
			remove(t, f, row.ID)
			bill := f.archivedBill()
			if synced != 1 || len(bill) != 1 || bill[0].DeletedAt == nil || !bill[0].DeletedAt.Equal(start.Add(time.Minute)) {
				t.Errorf("%d syncs; billed from %s: %+v", synced, start, bill)
			}
		})
	}
}

// stalledSync is a sandbox sync that stops before its list, or between its list and its writes.
type stalledSync struct {
	*sandbox.SyncProvider
	before, after func()
}

func (p stalledSync) List(ctx context.Context) ([]cloud.CloudResource, error) {
	if p.before != nil {
		p.before()
	}
	items, err := p.SyncProvider.List(ctx)
	if p.after != nil {
		p.after()
	}
	return items, err
}

// Two syncs overlap while the cluster removes an ended sandbox, and the one that started first lists last: it archives
// the row, and the other one, whose list still has the sandbox, writes no second row of the same run.
func TestRemovalOfAnEvictedSandboxBetweenTwoSyncsIsBilledOnce(t *testing.T) {
	ctx := context.Background()
	f, key, _ := newE2BFixture(t, gatesHold)
	id := f.e2bCreate(key)
	ns := sandbox.NamespaceFor("pa")
	at := time.Now().UTC().Truncate(time.Second)
	f.cluster.evict(ns, id, at)
	es, err := f.es.Get(ctx, "sbx")
	if err != nil {
		t.Fatal(err)
	}
	p := sandbox.NewWithAPI(evictedPods{f.cluster}, es.SandboxConfig(), es.ID).SyncProvider("az1", "pa")
	sync := func(p providers.Provider) error {
		_, err := providers.Reconcile(ctx, p, f.rows, "sbx", time.Now().UTC())
		return err
	}
	if err := sync(p); err != nil {
		t.Fatal(err)
	}
	// The first sync starts; before it lists, the second one starts and lists, and the cluster removes the sandbox.
	// The second one writes only when the first is done.
	firstDone, second := make(chan struct{}), make(chan error, 1)
	first := sync(stalledSync{p, func() {
		listed := make(chan struct{})
		go func() { second <- sync(stalledSync{p, nil, func() { close(listed); <-firstDone }}) }()
		<-listed
		if err := f.cluster.DeleteCR(ctx, "", "", "", ns, id); err != nil {
			t.Error(err)
		}
	}, nil})
	close(firstDone)
	if err := <-second; first != nil || err != nil {
		t.Fatal(first, err)
	}
	if left, err := f.rows.FindByServiceIDAndExternalID(ctx, "sbx", id); err != nil || left != nil {
		t.Errorf("a second row: %+v %v", left, err)
	}
	if err := sync(p); err != nil {
		t.Fatal(err)
	}
	if bill := f.archivedBill(); len(bill) != 1 || bill[0].DeletedAt == nil || bill[0].DeletedAt.After(at.Add(2*time.Minute)) {
		t.Errorf("bill: %+v", bill)
	}
}

// A replacement of a named snapshot that is refused leaves the snapshot before it, with its size; one that succeeds
// brings its own.
func TestRefusedSnapshotKeepsTheSizeOfTheOneBefore(t *testing.T) {
	f, pc, key, _ := newPauseFixture(t)
	small := f.e2bCreate(key)
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud", `{"type":"SANDBOX","data":{"template":"base","cpu":2,"memoryGiB":3,"timeoutSeconds":600}}`)
	var env struct{ Data cloud.CloudResource }
	if code != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil {
		t.Fatalf("create: %d %s", code, body)
	}
	large := env.Data.ExternalID
	take := func(id string, want int) {
		t.Helper()
		if code, body := f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"kept"}`); code != want {
			t.Fatalf("snapshot of %s: %d %s", id, code, body)
		}
	}
	launch := func(cpu, memory int) {
		t.Helper()
		code, body := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"kept","timeout":300}`)
		var sb struct{ SandboxID string }
		if code != http.StatusCreated || json.Unmarshal([]byte(body), &sb) != nil {
			t.Fatalf("launch: %d %s", code, body)
		}
		row, err := f.rows.FindByServiceIDAndExternalID(context.Background(), "sbx", sb.SandboxID)
		if err != nil || row == nil || fmt.Sprint(row.Data["cpu"], row.Data["memoryGiB"]) != fmt.Sprint(cpu, memory) {
			t.Errorf("launched with %+v (%v), want %d CPU and %d GiB", row, err, cpu, memory)
		}
		if code, body := f.e2b(key, http.MethodDelete, "/sandboxes/"+sb.SandboxID, ""); code != http.StatusNoContent {
			t.Fatalf("kill: %d %s", code, body)
		}
	}
	take(small, http.StatusCreated)
	launch(1, 1)
	pc.huge = true
	take(large, http.StatusBadRequest)
	launch(1, 1)
	pc.huge = false
	take(large, http.StatusCreated)
	launch(2, 3)
}
