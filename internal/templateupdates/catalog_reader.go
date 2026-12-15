package templateupdates

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	catalogRefreshInterval = 15 * time.Minute
	catalogRootInterval    = 24 * time.Hour
)

type catalogSource interface {
	fetch(context.Context, string) (catalogBytes, error)
}

// A nil document means to use the built-in list. An available last-good
// document still reports why the last attempt to refresh was unsuccessful.
type catalogSelection struct {
	document  *catalogDocument
	source    string
	checkedAt time.Time
	failure   error
}

// One reader per site/configuration. A successful fetch is not itself a
// cache of authority: cached reads pass through offline verification again.
type catalogReader struct {
	store        catalogStore
	registry     catalogSource
	now          func() time.Time
	mu           sync.Mutex
	checked      time.Time
	failure      error
	flight       singleflight.Group
	fetchTimeout time.Duration // zero uses the default
}

func (r *catalogReader) read(ctx context.Context, force bool) (catalogSelection, error) {
	ref, enabled := r.store.policy.reference()
	if !enabled {
		return catalogSelection{source: "builtin"}, nil
	}
	if err := ctx.Err(); err != nil {
		return catalogSelection{}, err
	}
	// Coalesce network reads only. A forced request never joins a cached
	// lookup, while simultaneous forced requests share the same fetch.
	r.mu.Lock()
	checked, failure := r.checked, r.failure
	r.mu.Unlock()
	if !force && !checked.IsZero() && r.now().Before(checked.Add(cacheTTL)) {
		return r.fallback(ctx, checked, failure)
	}
	ch := r.flight.DoChan("refresh", func() (any, error) {
		// A caller can leave without canceling the other waiters. Don't
		// carry a request-scoped DB transaction into this shared operation.
		started := r.now().UTC()
		// If another flight completed after the initial read, use its
		// result instead of making a duplicate registry request.
		r.mu.Lock()
		latest, lastErr := r.checked, r.failure
		r.mu.Unlock()
		if latest.After(checked) && started.Before(latest.Add(cacheTTL)) {
			return catalogSelection{source: "last_good", checkedAt: latest, failure: lastErr}, nil
		}
		timeout := r.fetchTimeout
		if timeout <= 0 {
			timeout = time.Minute
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), timeout)
		raw, err := r.registry.fetch(fetchCtx, ref)
		cancel()
		var doc *catalogDocument
		if err == nil {
			acceptCtx, finish := context.WithTimeout(context.Background(), 10*time.Second)
			doc, err = r.store.accept(acceptCtx, raw)
			finish()
		}
		r.mu.Lock()
		r.checked, r.failure = started, err
		r.mu.Unlock()
		// A timed-out fetch must not cancel the last-good lookup. Each
		// remaining waiter uses its own live context for that read.
		return catalogSelection{document: doc, source: "registry", checkedAt: started, failure: err}, nil
	})
	select {
	case <-ctx.Done():
		return catalogSelection{}, ctx.Err()
	case result := <-ch:
		if result.Err != nil {
			return catalogSelection{}, result.Err
		}
		selection := result.Val.(catalogSelection)
		if selection.document == nil {
			return r.fallback(ctx, selection.checkedAt, selection.failure)
		}
		return selection, nil
	}
}

func (r *catalogReader) fallback(ctx context.Context, checked time.Time, failure error) (catalogSelection, error) {
	lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	doc, err := r.store.lastGood(lookup)
	if err == nil {
		return catalogSelection{document: doc, source: "last_good", checkedAt: checked, failure: failure}, nil
	}
	if ctx.Err() != nil {
		return catalogSelection{}, ctx.Err()
	}
	if failure == nil {
		failure = err
	}
	return catalogSelection{source: "builtin", checkedAt: checked, failure: failure}, nil
}

// run is for online mode only. Upload and cache reads never call refreshRoot.
// The caller owns the context and the worker's lifetime.
func (r *catalogReader) run(ctx context.Context, refreshRoot func(context.Context) error, report func(error)) {
	if _, enabled := r.store.policy.reference(); !enabled {
		return
	}
	refresh := time.NewTicker(catalogRefreshInterval)
	roots := time.NewTicker(catalogRootInterval)
	defer refresh.Stop()
	defer roots.Stop()
	rootFailed := false
	updateRoot := func() {
		err := refreshRoot(ctx)
		if err != nil && !rootFailed && ctx.Err() == nil {
			report(errors.New("catalog_trust_refresh_failed"))
		}
		rootFailed = err != nil
	}
	if ctx.Err() != nil {
		return
	}
	updateRoot()
	for {
		select {
		case <-ctx.Done():
			return
		case <-roots.C:
			updateRoot()
		case <-refresh.C:
			r.mu.Lock()
			next := r.checked.Add(catalogRefreshInterval)
			r.mu.Unlock()
			if r.now().Before(next) {
				continue
			}
			selection, err := r.read(ctx, false)
			if ctx.Err() != nil {
				return
			}
			if err != nil || selection.failure != nil {
				report(errors.New("catalog_refresh_failed"))
			}
		}
	}
}
