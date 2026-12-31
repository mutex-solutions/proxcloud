package project

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The gate accepts one pass per key, blocks concurrent and cooldown repeats, keeps other keys independent, resets
// immediately after a write, and removes its entry after the cooldown.
func TestKamajiListRefreshGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g kamajiListRefreshGate
		key := kamajiRefreshKey("p1", "k8s1")
		entry := g.begin(key)
		if entry == nil {
			t.Fatal("first refresh refused")
		}
		if g.begin(key) != nil {
			t.Fatal("concurrent refresh accepted")
		}
		otherProject := g.begin(kamajiRefreshKey("p2", "k8s1"))
		if otherProject == nil {
			t.Fatal("another project's refresh was throttled")
		}
		otherProvider := g.begin(kamajiRefreshKey("p1", "k8s2"))
		if otherProvider == nil {
			t.Fatal("another provider's refresh was throttled")
		}
		if g.begin("p2/k8s1") != nil {
			t.Fatal("a second refresh started while the other project's pass was active")
		}
		g.end(key, entry)
		if g.begin(key) != nil {
			t.Fatal("refresh started inside the cooldown")
		}
		time.Sleep(kamajiListRefreshInterval - time.Nanosecond)
		if g.begin(key) != nil {
			t.Fatal("refresh started just before the cooldown ended")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		entry = g.begin(key)
		if entry == nil {
			t.Fatal("refresh not retried after the cooldown")
		}
		// A reset during the pass leaves no cooldown when that pass ends.
		g.reset(key)
		g.end(key, entry)
		entry = g.begin(key)
		if entry == nil {
			t.Fatal("reset during a pass did not let the next list start at once")
		}
		// A reset during the cooldown removes it; a later timer cannot delete a newer pass.
		g.end(key, entry)
		g.reset(key)
		entry = g.begin(key)
		if entry == nil {
			t.Fatal("reset left a cooldown")
		}
		// Run the older timer while the new pass is still in flight.
		time.Sleep(kamajiListRefreshInterval)
		synctest.Wait()
		if g.begin(key) != nil {
			t.Fatal("a stale cooldown timer released a newer pass")
		}
		g.end(key, entry)
		time.Sleep(kamajiListRefreshInterval)
		synctest.Wait()
		g.mu.Lock()
		_, exists := g.entries[key]
		g.mu.Unlock()
		if exists {
			t.Fatal("cooldown entry stayed in the table after its timer")
		}
		g.end(kamajiRefreshKey("p2", "k8s1"), otherProject)
		g.end(kamajiRefreshKey("p1", "k8s2"), otherProvider)
	})
}

// A project cluster list starts one refresh per project/provider: concurrent lists and a list inside the cooldown are
// skipped, another project/provider is not, and a failed refresh is retried after the interval. A detail read and a
// write reset stay unthrottled.
func TestKamajiListRefreshThrottleConcurrencyRetryAndDetailFreshness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var attempts atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		var blockFirst atomic.Bool
		h := &Handler{
			kamajiFor: func(es *externalservice.ExternalService) (*kamaji.Service, error) {
				attempts.Add(1)
				if es.ID == "k8s1" && blockFirst.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
				return nil, errors.New("provider unavailable")
			},
		}
		es1 := &externalservice.ExternalService{ID: "k8s1", Config: map[string]any{"provider": "kamaji", "region": "r1"}}
		es2 := &externalservice.ExternalService{ID: "k8s2", Config: map[string]any{"provider": "kamaji", "region": "r1"}}
		esDisabled := &externalservice.ExternalService{ID: "off", Status: externalservice.StatusDisabled, Config: map[string]any{"provider": "kamaji", "region": "r1"}}
		p1 := &Project{ID: "p1", Services: []any{map[string]any{"serviceId": "k8s1"}}}
		p2 := &Project{ID: "p2", Services: []any{map[string]any{"serviceId": "k8s1"}}}
		p3 := &Project{ID: "p3", Services: []any{map[string]any{"serviceId": "off"}}}
		services := map[string]*externalservice.ExternalService{"k8s1": es1, "k8s2": es2, "off": esDisabled}
		get := func(_ context.Context, id string) (*externalservice.ExternalService, error) { return services[id], nil }

		done := make(chan struct{})
		go func() {
			h.refreshKamajiClusters(ctx, p1, get)
			close(done)
		}()
		<-started
		// A second list for the same project/provider returns without starting another refresh.
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts during the in-flight list = %d, want 1", got)
		}
		// A disabled Kamaji provider on another project is not skipped by this change; it is a separate key.
		h.refreshKamajiClusters(ctx, p3, get)
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts with the disabled provider's project = %d, want 2", got)
		}
		// Another project on the same provider is not throttled.
		h.refreshKamajiClusters(ctx, p2, get)
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts with another project = %d, want 3", got)
		}
		close(release)
		<-done
		synctest.Wait()

		// p1/k8s1 is in cooldown after the failed pass: a list does not retry, and repeats do not extend it.
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts inside cooldown = %d, want 3", got)
		}
		// A detail GET during the list cooldown still refreshes its provider and re-reads the cache row.
		row := &cloud.CloudResource{ID: "row", ProjectID: p1.ID, ServiceID: es1.ID, Type: cloud.TypeKubernetesCluster}
		got := h.readListedResource(ctx, p1, es1, row, func(context.Context, string) (*cloud.CloudResource, error) { return row, nil })
		if got != row || attempts.Load() != 4 {
			t.Fatalf("detail read during list cooldown returned %+v after %d attempts, want the refreshed row and 4", got, attempts.Load())
		}
		// A write reset lets the next list reconcile at once, not wait out the old cooldown.
		h.kamajiListRefreshReset(p1.ID, es1.ID)
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 5 {
			t.Fatalf("attempts after write reset = %d, want 5", got)
		}
		time.Sleep(kamajiListRefreshInterval - time.Nanosecond)
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 5 {
			t.Fatalf("attempts just before cooldown end = %d, want 5", got)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 6 {
			t.Fatalf("attempts after cooldown = %d, want 6: failed pass was not retried", got)
		}
		// Another provider of the same project has its own key and refreshes immediately.
		p1.Services = []any{map[string]any{"serviceId": "k8s2"}}
		h.refreshKamajiClusters(ctx, p1, get)
		if got := attempts.Load(); got != 7 {
			t.Fatalf("attempts for another provider = %d, want 7", got)
		}
	})
}

// A detail GET of a Kubernetes cluster keeps the cache fallback and ownership rules while its refresh bypasses the
// list gate: updated row returned, archived row absent, failed provider leaves the cached row.
func TestKamajiDetailReadBypassesListThrottle(t *testing.T) {
	es := &externalservice.ExternalService{ID: "k8s1", Config: map[string]any{"provider": "kamaji", "region": "r1"}}
	p := &Project{ID: "p1", Services: []any{map[string]any{"serviceId": es.ID}}}
	cached := &cloud.CloudResource{ID: "row", ProjectID: p.ID, ServiceID: es.ID, Type: cloud.TypeKubernetesCluster}
	live := *cached
	live.Data = map[string]any{"cluster": map[string]any{"status": "READY"}}
	other := live
	other.ProjectID = "elsewhere"
	unavailable := errors.New("unavailable")
	for _, tc := range []struct {
		name string
		row  *cloud.CloudResource
		err  error
		want *cloud.CloudResource
	}{
		{"updated", &live, nil, &live}, {"archived", nil, nil, nil},
		{"provider unavailable", cached, nil, cached}, {"cache unavailable", nil, unavailable, cached},
		{"no longer owned", &other, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, reads := 0, 0
			h := &Handler{kamajiFor: func(got *externalservice.ExternalService) (*kamaji.Service, error) {
				if got.ID != es.ID {
					t.Fatalf("asked service %s, want %s", got.ID, es.ID)
				}
				attempts++
				return nil, unavailable
			}}
			// Seed a list cooldown for the same project/provider: the detail read must ignore it.
			h.kamajiListRefreshes.mu.Lock()
			h.kamajiListRefreshes.entries = map[string]*kamajiListRefreshEntry{
				kamajiRefreshKey(p.ID, es.ID): {},
			}
			h.kamajiListRefreshes.mu.Unlock()
			got := h.readListedResource(context.Background(), p, es, cached, func(_ context.Context, id string) (*cloud.CloudResource, error) {
				if attempts != 1 || id != cached.ID {
					t.Fatalf("read row %q after %d refresh attempts", id, attempts)
				}
				reads++
				return tc.row, tc.err
			})
			if reads != 1 || got != tc.want {
				t.Fatalf("read %d times, got %+v, want %+v", reads, got, tc.want)
			}
		})
	}
}

// Rejected and read-only actions leave a list cooldown alone; a successful write action clears it for the next list.
func TestKamajiActionRefreshResetOnlyOnSuccessfulWrite(t *testing.T) {
	api := &oneApp{app: map[string]any{
		"metadata": map[string]any{"name": "pc-c-1", "labels": map[string]any{"app.kubernetes.io/managed-by": "proxcloud"}},
		"spec": map[string]any{"source": map[string]any{"targetRevision": "0.3.3", "helm": map[string]any{"valuesObject": map[string]any{
			"kubernetesVersion": "1.35.10", "nodeGroups": []any{map[string]any{"name": "workers", "machineCount": 1}}}}}},
	}}
	ks := kamaji.NewWithAPI(api, kamaji.Config{ArgoNamespace: "argocd"}, "k8s")
	h := &Handler{kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) { return ks, nil }}
	es := &externalservice.ExternalService{ID: "k8s", Config: map[string]any{"provider": "kamaji"}}
	cr := &cloud.CloudResource{ExternalID: "pc-c-1", ServiceID: "k8s", ProjectID: "p1", Type: cloud.TypeKubernetesCluster}
	p := &Project{ID: "p1"}
	hasCooldown := func() bool {
		h.kamajiListRefreshes.mu.Lock()
		defer h.kamajiListRefreshes.mu.Unlock()
		_, ok := h.kamajiListRefreshes.entries[kamajiRefreshKey(p.ID, es.ID)]
		return ok
	}
	seed := func() {
		h.kamajiListRefreshes.mu.Lock()
		h.kamajiListRefreshes.entries = map[string]*kamajiListRefreshEntry{
			kamajiRefreshKey(p.ID, es.ID): {},
		}
		h.kamajiListRefreshes.mu.Unlock()
	}
	act := func(action string, data map[string]any) int {
		w := httptest.NewRecorder()
		if !h.kamajiAction(w, httptest.NewRequest(http.MethodPost, "/", nil), p, es, cr, action, data) {
			t.Fatalf("%s: action not handled", action)
		}
		return w.Code
	}
	// Rejected write action: nothing changed, so the cooldown stays.
	seed()
	if code := act("SET_HA", map[string]any{"ha": false}); code != http.StatusBadRequest || api.writes != 0 || !hasCooldown() {
		t.Fatalf("rejected SET_HA: code %d writes %d cooldown %v", code, api.writes, hasCooldown())
	}
	// Invalid OIDC: rejected before writing; cooldown stays.
	seed()
	if code := act("SET_OIDC", map[string]any{"oidc": map[string]any{"issuerUrl": "http://bad", "clientId": "c"}}); code != http.StatusBadRequest || api.writes != 0 || !hasCooldown() {
		t.Fatalf("rejected SET_OIDC: code %d writes %d cooldown %v", code, api.writes, hasCooldown())
	}
	// Successful write: the cooldown is cleared so the next list refreshes at once.
	seed()
	if code := act("SET_OIDC", map[string]any{"oidc": map[string]any{"issuerUrl": "https://id.example.com", "clientId": "c"}}); code != http.StatusOK || api.writes != 1 || hasCooldown() {
		t.Fatalf("successful SET_OIDC: code %d writes %d cooldown %v", code, api.writes, hasCooldown())
	}
}
