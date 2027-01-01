package project

// cloud_function_proxies.go — what the portal knows of the sandbox-proxy replicas that serve a provider's functions
// (the `function_proxies` records), and the bearer those replicas call it with.
//
// A replica reports every few seconds which functions have traffic and how much (functionActivity). Its last
// complete report is kept per replica and provider, at most fnProxyMax per provider, and as many apart for the public
// proxy's (fnProxy.Public). Three things read the records: scaling on load adds up the load of the replicas heard
// from lately (scaleOnLoad), the operator's gate takes a fresh report of the private proxy as the proof that a proxy
// of this provider reaches this portal with the provider's token (FunctionProxiesReporting), and the deploy sync
// forgets the replicas that are gone.

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	// activityEveryDefault is the report period, in seconds, taken for a proxy that names none or one that is out
	// of bounds. Reports that come more often than this are the normal case (sandbox-proxy reports every 5 s).
	activityEveryDefault = 30
	// fnProxyKeep is how long a replica's last report stays on record: FunctionProxyWindow.
	fnProxyKeep = FunctionProxyWindow
	// functionTokenTTL is how long the providers' function wake tokens are kept in memory (functionTokenServices).
	// A token an operator's apply replaced is therefore still accepted for this long.
	functionTokenTTL = 3 * time.Second
	// fnReaperID is the record the reaper keeps of its own last run, beside the replicas' (reaperRanLately). It has
	// no serviceId, so no read of a provider's replicas returns it.
	fnReaperID = "reaper"
	// functionReaperGap: a reaper that did not run for this long was away (the scheduler was off, the API or its
	// database was down), and so were the reports that would have kept serving functions awake. Three periods of
	// the reaper.
	functionReaperGap = 45 * time.Second
)

// FunctionProxyWindow is how old a sandbox-proxy replica's last report may be to count as "this provider's proxy
// reaches the portal", and how long that report stays on record: the gate that lets an operator switch functions on
// asks for a report younger than it (and prints it), and the deploy sync forgets a replica not heard from for as
// long. One constant for both, so a record the gate may count is never one the sync has already removed.
const FunctionProxyWindow = 90 * time.Second

// fnProxyMax is the most replica records one provider keeps: recordProxy drops the oldest past it. A sandbox-proxy
// runs a few replicas and a roll adds as many new names for FunctionProxyWindow; more names than this come from a
// holder of the token making them up, whose records would otherwise grow with every name for that window.
const fnProxyMax = 64

// fnLoad is the load of one function through one sandbox-proxy replica over a report period: the most requests it
// had in flight at once, and how many requests it started.
type fnLoad struct {
	Peak     int `json:"peak"`
	Requests int `json:"requests"`
}

// fnProxy is a `function_proxies` record: what the portal last heard of one sandbox-proxy replica of a provider (its
// id is "<serviceId>/<replica>"; the replica of a proxy that does not name itself is ""). At is when its last
// complete activity report was received, Every the period, in seconds, it reports with, and Load the load per
// function that report carried (scaleOnLoad).
//
// Public is a report of the public proxy's token: its id is "<serviceId>/<replica>/public" and it is trimmed apart,
// so that token neither replaces nor pushes out a record of the private proxy, and the operator's gate does not count
// it. Its load counts for scaling like the private proxy's.
type fnProxy struct {
	ServiceID string            `json:"serviceId"`
	Public    bool              `json:"public,omitempty"`
	At        time.Time         `json:"at"`
	Every     int               `json:"every"`
	Load      map[string]fnLoad `json:"load,omitempty"`
}

// fnProxies is the function_proxies collection.
func (h *Handler) fnProxies() *pgdoc.Store { return h.fns.DB().C("function_proxies") }

// proxiesOf are the replicas of a provider heard from within fnProxyKeep.
func (h *Handler) proxiesOf(ctx context.Context, serviceID string, now time.Time) ([]fnProxy, error) {
	var proxies []fnProxy
	err := h.fnProxies().Find(ctx, pgdoc.M{"serviceId": serviceID, "at": pgdoc.M{"$gt": now.Add(-fnProxyKeep)}}, &proxies)
	return proxies, err
}

// FunctionProxiesReporting is how many private sandbox-proxy replicas of the provider sent this portal a complete
// activity report within fnProxyKeep (the public proxy's are not counted). It is taken only with the provider's own
// function wake token, so one on record is the proof the operator's gate asks for: the proxy has the token, reaches
// this portal, and the portal's routes answer it. An empty report counts: a proxy reports before any function exists.
func (h *Handler) FunctionProxiesReporting(ctx context.Context, serviceID string) (int, error) {
	return h.proxiesReporting(ctx, serviceID, false)
}

// FunctionPublicProxiesReporting counts the public proxy's replicas in the same way, by reports taken with the public
// token only.
func (h *Handler) FunctionPublicProxiesReporting(ctx context.Context, serviceID string) (int, error) {
	return h.proxiesReporting(ctx, serviceID, true)
}

func (h *Handler) proxiesReporting(ctx context.Context, serviceID string, public bool) (int, error) {
	if h.fns == nil {
		return 0, nil
	}
	proxies, err := h.proxiesOf(ctx, serviceID, time.Now().UTC())
	return len(slices.DeleteFunc(proxies, func(p fnProxy) bool { return p.Public != public })), err
}

// recordProxy keeps a replica's complete report as its record, then deletes the provider's records past its
// fnProxyMax newest, the private and the public proxy's each apart. A replica that reports is the newest, so only
// names that went quiet are dropped.
func (h *Handler) recordProxy(ctx context.Context, replica string, p fnProxy) error {
	id, which := p.ServiceID+"/"+replica, pgdoc.M{"serviceId": p.ServiceID, "public": pgdoc.M{"$exists": false}}
	if p.Public {
		id, which = id+"/public", pgdoc.M{"serviceId": p.ServiceID, "public": true}
	}
	if err := h.fnProxies().Upsert(ctx, id, p); err != nil {
		return err
	}
	var old []struct {
		ID string `json:"id"`
	}
	err := h.fnProxies().Find(ctx, which, &old,
		pgdoc.Sort(pgdoc.DescK("at", pgdoc.KTime), pgdoc.Asc("_id")), pgdoc.Skip(fnProxyMax))
	if err == nil && len(old) > 0 {
		ids := make([]string, len(old))
		for i := range old {
			ids[i] = old[i].ID
		}
		_, err = h.fnProxies().DeleteMany(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}})
	}
	if err != nil { // the report is on record; the next one trims again
		slog.Warn("function activity: drop the oldest sandbox-proxy replicas", "service", p.ServiceID, "err", err)
	}
	return nil
}

// forgetProxies deletes the records of the replicas not heard from for fnProxyKeep (every proxy pod that ever
// reported has one), and the reaper's own when it is as old.
func (h *Handler) forgetProxies(ctx context.Context, now time.Time) {
	if _, err := h.fnProxies().DeleteMany(ctx, pgdoc.M{"at": pgdoc.M{"$lt": now.Add(-fnProxyKeep)}}); err != nil {
		slog.Warn("function sync: forget the sandbox-proxy replicas that are gone", "err", err)
	}
}

// reaperRanLately records this run of the reaper and reports whether the one before it was within functionReaperGap.
// Where it was not, nobody took activity reports either, or nobody acted on them: every function's lastActiveAt is
// as old as the gap, whatever it is serving. That run stops nothing for being idle; the replicas report every few
// seconds, so by the next run the functions with traffic are stamped again.
//
// ponytail: one period of grace after a gap. A replica whose first report takes longer than a reaper period to
// arrive after the portal is back can still lose a serving function to the idle rule; compare each function with
// its replicas' reports if that is ever seen.
func (h *Handler) reaperRanLately(ctx context.Context, now time.Time) bool {
	var last fnProxy
	found, err := h.fnProxies().Get(ctx, fnReaperID, &last)
	if uerr := h.fnProxies().Upsert(ctx, fnReaperID, pgdoc.M{"at": now}); uerr != nil {
		slog.Warn("function reaper: record the run", "err", uerr)
	}
	return err == nil && found && now.Sub(last.At) <= functionReaperGap
}

// fnTokens are the function wake tokens of the sandbox providers, by provider id, as last read: the private proxy's
// (tokens) and the public proxy's (public).
type fnTokens struct {
	mu             sync.Mutex
	at             time.Time
	tokens, public map[string]string
}

// functionTokenServices returns the ids of the sandbox providers whose function wake token (secret
// functionWakeToken) is bearer: none for a bearer no provider has. It is what both proxy routes check before they
// look anything up. The token is the functions' own: a provider's proxyWakeToken (the sandbox wake route's bearer)
// is never compared, so neither token opens the other's route.
//
// public says the bearer is the public proxy's token (secret functionPublicWakeToken) of the providers returned, and
// no provider's private one: the routes then take it for functions served on the public address alone.
//
// Both routes are reachable without a user credential, so the providers are not read from the database on each
// call: the tokens are kept in memory for functionTokenTTL. Every token is compared, in constant time each, so the
// time taken does not say which one matched.
func (h *Handler) functionTokenServices(ctx context.Context, bearer string) (ids []string, public bool) {
	if h.esSvc == nil || bearer == "" {
		return nil, false
	}
	h.fnTokens.mu.Lock()
	tokens, publics := h.fnTokens.tokens, h.fnTokens.public
	if tokens == nil || time.Since(h.fnTokens.at) > functionTokenTTL {
		es, err := h.esSvc.List(ctx)
		if err != nil {
			h.fnTokens.mu.Unlock()
			slog.Warn("function: read the providers' wake tokens", "err", err)
			return nil, false
		}
		tokens, publics = map[string]string{}, map[string]string{}
		for i := range es {
			if !es[i].IsSandbox() {
				continue
			}
			cfg := es[i].SandboxConfig()
			if cfg.FunctionWakeToken != "" {
				tokens[es[i].ID] = cfg.FunctionWakeToken
			}
			if cfg.FunctionPublicWakeToken != "" {
				publics[es[i].ID] = cfg.FunctionPublicWakeToken
			}
		}
		h.fnTokens.tokens, h.fnTokens.public, h.fnTokens.at = tokens, publics, time.Now()
	}
	h.fnTokens.mu.Unlock()
	var pub []string
	for _, set := range []struct {
		tokens map[string]string
		ids    *[]string
	}{{tokens, &ids}, {publics, &pub}} {
		for id, tok := range set.tokens {
			if subtle.ConstantTimeCompare([]byte(bearer), []byte(tok)) == 1 {
				*set.ids = append(*set.ids, id)
			}
		}
	}
	if len(ids) > 0 { // a private token is never taken for less than it is
		return ids, false
	}
	return pub, len(pub) > 0
}

// ForgetFunctionTokens drops the tokens kept in memory: the next call of a proxy route reads the providers again.
// For whoever writes a provider's token in this process; another API replica keeps its copy for functionTokenTTL.
func (h *Handler) ForgetFunctionTokens() {
	h.fnTokens.mu.Lock()
	h.fnTokens.tokens = nil
	h.fnTokens.mu.Unlock()
}
