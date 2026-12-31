package project

import (
	"context"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// kamajiListRefreshInterval is the shortest time between two cluster-list read-through refreshes of one project on one
// Kubernetes provider. A detail GET, an action's own refresh and the services sync are not throttled by it.
const kamajiListRefreshInterval = 2 * time.Second

type kamajiListRefreshEntry struct {
	active bool
	stale  bool // a write invalidated this pass while it ran: do not start a cooldown when it ends
}

// kamajiListRefreshGate holds one entry per project/provider key from the start of a list refresh until the cooldown
// timer after it ends. A write clears a cooling entry or marks a running one stale so the next list starts fresh.
type kamajiListRefreshGate struct {
	mu      sync.Mutex
	entries map[string]*kamajiListRefreshEntry
}

// begin claims key for one list refresh. It returns nil while another refresh runs or during the cooldown.
func (g *kamajiListRefreshGate) begin(key string) *kamajiListRefreshEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.entries[key]; ok {
		return nil
	}
	if g.entries == nil {
		g.entries = map[string]*kamajiListRefreshEntry{}
	}
	e := &kamajiListRefreshEntry{active: true}
	g.entries[key] = e
	return e
}

// end releases key after its list refresh. A reset during the pass leaves no cooldown; otherwise the entry is removed
// after kamajiListRefreshInterval so the next list retries. The timer removes only its own entry, never a newer one.
func (g *kamajiListRefreshGate) end(key string, e *kamajiListRefreshEntry) {
	if e == nil {
		return
	}
	g.mu.Lock()
	if g.entries[key] != e {
		g.mu.Unlock()
		return
	}
	e.active = false
	if e.stale {
		delete(g.entries, key)
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	time.AfterFunc(kamajiListRefreshInterval, func() {
		g.mu.Lock()
		if g.entries[key] == e {
			delete(g.entries, key)
		}
		g.mu.Unlock()
	})
}

// reset removes a cooling key, or marks a running pass stale, so a list right after a successful write reconciles
// live values at once as before this throttle.
func (g *kamajiListRefreshGate) reset(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[key]
	if !ok {
		return
	}
	if e.active {
		e.stale = true
		return
	}
	delete(g.entries, key)
}

func kamajiRefreshKey(projectID, serviceID string) string { return projectID + "/" + serviceID }

// refreshKamajiClusters is the project cluster list's live read-through. It starts at most one refresh per project and
// provider while one is running or for kamajiListRefreshInterval after it ends; skipped providers still answer from
// the cache below. Best-effort, as before.
func (h *Handler) refreshKamajiClusters(ctx context.Context, p *Project, get func(context.Context, string) (*externalservice.ExternalService, error)) {
	if h.kamajiFor == nil {
		return
	}
	for _, svcID := range p.ServiceIDs() {
		es, err := get(ctx, svcID)
		if err != nil || es == nil || !es.IsKamaji() {
			continue
		}
		h.refreshKamajiListProvider(ctx, p.ID, es)
	}
}

func (h *Handler) refreshKamajiListProvider(ctx context.Context, projectID string, es *externalservice.ExternalService) {
	key := kamajiRefreshKey(projectID, es.ID)
	entry := h.kamajiListRefreshes.begin(key)
	if entry == nil {
		return
	}
	defer h.kamajiListRefreshes.end(key, entry)
	ks, err := h.kamajiFor(es)
	if err != nil {
		return
	}
	h.refreshKamajiProvider(ctx, projectID, es, ks)
}

// refreshKamajiService reconciles one provider's clusters now, without the list cooldown: a detail GET and an
// action's refresh keep their freshness. It does not change any provider allow/disabled check or Reconcile.
func (h *Handler) refreshKamajiService(ctx context.Context, projectID string, es *externalservice.ExternalService) {
	if h.kamajiFor == nil || es == nil || !es.IsKamaji() {
		return
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return
	}
	h.refreshKamajiProvider(ctx, projectID, es, ks)
}

// kamajiListRefreshReset clears the list refresh cooldown for a project's provider after a write that changes the
// cluster's Application or records a new cluster, so the next list shows it without waiting out the interval. It is
// not called for read-only actions or refusals.
func (h *Handler) kamajiListRefreshReset(projectID, serviceID string) {
	h.kamajiListRefreshes.reset(kamajiRefreshKey(projectID, serviceID))
}
