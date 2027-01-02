package sandboxproxy

// fn.go: function mode. The same binary, started with FUNCTION_DOMAIN, also routes
// <name>-<6 hex>.<domain> to the instances of a serverless function.
//
//	host label → the function's Deployment (label proxcloud.io/function-host) → a random ready pod
//
// Every other host takes the sandbox path as before (WithFunctions).
//
// A function with no instance is woken through the Waker (POST {URL}/{id}/wake, which only sets
// the scale) and the request is held until a pod is ready. So is a request whose only instance
// refuses the connection (its process restarts), until the instance answers. The proxy also tells
// the portal which functions have traffic (Activity), which is what keeps them from the idle
// reaper, and how much (their load), which is what the portal scales a function to more instances
// on. It only ever reads the cluster.
//
// A function with several instances gets each request on one of its ready instances picked at
// random: every instance an equal share, with no limit of its own on requests in flight (the
// function's concurrency is the portal's scaling target, not something the proxy enforces).
//
// This proxy is the edge: TLS ends in it and anyone who reaches its address can send it requests.
// So:
//   - hosts are answered from one list of the function Deployments, read every fnCacheTTL
//     (K8sFnLookup): a name nobody has costs the cluster nothing, however many are asked for, and
//     nothing of the Host header ever reaches a label selector;
//   - the requests held for an instance are bounded, per function and per replica (fnHeld): one
//     over the bound is answered 503 at once;
//   - the client address: nothing the client sent is believed (fnForwarded);
//   - function hosts can be kept to callers from a list of address ranges (InternalSources).
//
// Public mode, the second proxy that faces the internet and serves only the functions with the public mark, is in
// fn_public.go.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// What the function package writes on a function's Deployment and pods.
const (
	fnLabelID             = "proxcloud.io/function-id"
	fnLabelHost           = "proxcloud.io/function-host"
	fnAnnotationPort      = "proxcloud.io/function-port"
	fnAnnotationSuspended = "proxcloud.io/function-suspended"
)

const (
	// ponytail: LIST polling with a 2 s cache instead of a watch; replace with an informer when
	// request volume or function count makes LIST load matter.
	fnCacheTTL = 2 * time.Second
	// fnPoll is how often a held request looks for a ready pod, and how long "no ready pod" is
	// remembered.
	fnPoll = 100 * time.Millisecond
	// fnActivityBatch is the most functions one activity request names. The portal reads no more
	// than 64 KiB of a body on its internal routes and takes at most 1000 ids: a request with this
	// many ids and as many loads stays below both.
	fnActivityBatch = 500
)

// FnActivityEvery is the period of the activity report. The portal is told it with every report.
const FnActivityEvery = 5 * time.Second

// fnActivityTimeout bounds one report: half a period, so that a report that hangs costs one period
// and no more (a variable so tests need not wait for it).
var fnActivityTimeout = FnActivityEvery / 2

var fnIDRe = regexp.MustCompile(`^fn-[0-9a-f]{16}$`)

// Fn is a function as its Deployment describes it.
type Fn struct {
	ID        string // the Deployment's name
	Namespace string
	Port      int
	Suspended bool
	// Public: the Deployment carries the public mark. RPS and Burst are the rate limit it names (0 = none or
	// malformed), Auth its caller token's hash ("none": no token; "": none minted).
	Public     bool
	RPS, Burst int
	Auth       string
}

// FnLookup resolves the first label of a function host. ErrNotFound when no function has it. It
// is asked on every request, with whatever name a client made up, so it must answer from memory
// (K8sFnLookup).
type FnLookup func(ctx context.Context, host string) (Fn, error)

// FnPods returns the addresses (ip:port) of a function's ready pods: ErrNotFound when it has no
// pod, ErrNotReady when its pods are still starting.
type FnPods func(ctx context.Context, f Fn) ([]string, error)

// FnLister is the slice of kamajik8s.Client function mode uses. Read-only.
type FnLister interface {
	ListCRsAllNamespaces(ctx context.Context, group, version, plural, labelSelector string) ([]map[string]any, error)
	ListPods(ctx context.Context, ns, labelSelector string) ([]map[string]any, error)
}

// K8sFnLookup answers every host label from one LIST of the function Deployments (the ones that
// carry a host label), kept for fnCacheTTL and shared by the requests that find it old. Anyone
// can ask the proxy for any number of names: one nobody has is not in the list and costs the
// cluster nothing. A LIST that fails is kept for fnPoll, so a cluster that does not answer is not
// asked by every request.
func K8sFnLookup(c FnLister) FnLookup {
	return fnListLookup(c, fnLabelHost, fnPoll)
}

// fnListLookup answers every host label from one LIST of the function Deployments that selector picks, kept for
// fnCacheTTL; a LIST that fails is kept for errTTL.
func fnListLookup(c FnLister, selector string, errTTL time.Duration) FnLookup {
	all := &fnCache[map[string]Fn]{okTTL: fnCacheTTL, errTTL: errTTL}
	return func(ctx context.Context, host string) (Fn, error) {
		fns, err := all.get(ctx, "", func(ctx context.Context) (map[string]Fn, error) {
			items, err := c.ListCRsAllNamespaces(ctx, "apps", "v1", "deployments", sandbox.LabelManagedBy+"="+sandbox.ManagedByValue+","+selector)
			if err != nil {
				return nil, err
			}
			fns := make(map[string]Fn, len(items))
			for _, it := range items {
				md, _ := it["metadata"].(map[string]any)
				lbl, _ := md["labels"].(map[string]any)
				label, _ := lbl[fnLabelHost].(string)
				if f, ok := fnOf(it); ok && label != "" {
					fns[label] = f
				}
			}
			return fns, nil
		})
		if f, ok := fns[host]; ok {
			return f, nil
		}
		return Fn{}, cmp.Or(err, ErrNotFound)
	}
}

// fnOf reads a function off its Deployment: false for anything that is not the Deployment of a
// function in a function namespace, or is being deleted.
func fnOf(it map[string]any) (Fn, bool) {
	md, _ := it["metadata"].(map[string]any)
	ann, _ := md["annotations"].(map[string]any)
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	ps, _ := ann[fnAnnotationPort].(string)
	port, err := parsePort(ps)
	if err != nil || !fnIDRe.MatchString(name) || !strings.HasPrefix(ns, "fn-") || md["deletionTimestamp"] != nil {
		return Fn{}, false
	}
	f := Fn{ID: name, Namespace: ns, Port: port, Suspended: ann[fnAnnotationSuspended] == "true"}
	if lbl, _ := md["labels"].(map[string]any); lbl[fnLabelExposure] == "public" {
		f.Public = true
		rate, _ := ann[fnAnnotationRateLimit].(string)
		if l, ok := ParseRateLimit(rate); ok {
			f.RPS, f.Burst = l.RPS, l.Burst
		}
		f.Auth, _ = ann[fnAnnotationAuth].(string)
	}
	return f, true
}

// K8sFnPods lists a function's pods and keeps the ones that may get traffic: Running, Ready (the
// port accepts connections) and not being deleted. A pod that is going away counts for nothing:
// a function scaled to zero must be woken, not waited for.
//
// Each pod is reached on the port of its own snapshot (its function-port annotation): while a
// rollout changes the port, the Deployment already names the new one and the pod that is still
// serving listens on the old one. A pod without the annotation gets the Deployment's.
func K8sFnPods(c FnLister) FnPods {
	return fnListPods(c, "")
}

// fnListPods is K8sFnPods for the pods that also match selector.
func fnListPods(c FnLister, selector string) FnPods {
	return func(ctx context.Context, f Fn) ([]string, error) {
		items, err := c.ListPods(ctx, f.Namespace, fnLabelID+"="+f.ID+selector)
		if err != nil {
			return nil, err
		}
		var addrs []string
		starting := false
		for _, it := range items {
			md, _ := it["metadata"].(map[string]any)
			if md["deletionTimestamp"] != nil {
				continue
			}
			st, _ := it["status"].(map[string]any)
			ip, _ := st["podIP"].(string)
			switch phase, _ := st["phase"].(string); {
			case phase == "Running" && ip != "" && podReady(st):
				port := f.Port
				ann, _ := md["annotations"].(map[string]any)
				if ps, _ := ann[fnAnnotationPort].(string); ps != "" {
					if p, err := parsePort(ps); err == nil {
						port = p
					}
				}
				addrs = append(addrs, net.JoinHostPort(ip, strconv.Itoa(port)))
			case phase == "Pending" || phase == "Running":
				starting = true
			}
		}
		switch {
		case len(addrs) > 0:
			return addrs, nil
		case starting:
			return nil, ErrNotReady
		}
		return nil, ErrNotFound
	}
}

type fnEntry[T any] struct {
	v       T
	err     error
	expires time.Time
}

// fnCache keeps the answer of a cluster read per key: results for okTTL, ErrNotFound and
// ErrNotReady for missTTL, other errors for errTTL (0 = not at all). Callers that miss together
// share one read, so the callers held on a cold function cost one LIST per poll, not one each. A
// caller whose context ends stops waiting; the read goes on for the others.
// (Cache, the sandbox one, has neither the shared read nor a short life for "not ready".)
type fnCache[T any] struct {
	okTTL, missTTL, errTTL time.Duration
	sf                     singleflight.Group
	mu                     sync.Mutex
	m                      map[string]fnEntry[T]
}

func (c *fnCache[T]) cached(key string) (fnEntry[T], bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	return e, ok && time.Now().Before(e.expires)
}

func (c *fnCache[T]) forget(key string) {
	c.mu.Lock()
	delete(c.m, key)
	c.mu.Unlock()
}

func (c *fnCache[T]) get(ctx context.Context, key string, read func(context.Context) (T, error)) (T, error) {
	if e, ok := c.cached(key); ok {
		return e.v, e.err
	}
	ch := c.sf.DoChan(key, func() (any, error) {
		if e, ok := c.cached(key); ok { // a read that ended after the check above
			return e, nil
		}
		// The answer is shared, so the caller that happens to run the read must not take it
		// down with its own request. The kube client bounds the call.
		v, err := read(context.WithoutCancel(ctx))
		e := fnEntry[T]{v: v, err: err}
		switch {
		case err == nil:
			e.expires = time.Now().Add(c.okTTL)
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrNotReady):
			e.expires = time.Now().Add(c.missTTL)
		case c.errTTL > 0:
			e.expires = time.Now().Add(c.errTTL)
		default:
			return e, nil
		}
		c.mu.Lock()
		if c.m == nil || len(c.m) > 4096 { // ponytail: wholesale reset bounds memory, as in Cache
			c.m = map[string]fnEntry[T]{}
		}
		c.m[key] = e
		c.mu.Unlock()
		return e, nil
	})
	select {
	case r := <-ch:
		e := r.Val.(fnEntry[T])
		return e.v, e.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// fnHeld counts the requests held for an instance. The wake call alone is bounded by the Waker;
// without this every request for a function that has no ready pod would be parked for up to the
// Waker's Wait in the proxy that carries all sandbox traffic.
type fnHeld struct {
	mu  sync.Mutex
	per map[string]int
	all int
}

// enter takes a place for a request of function id: false when the function or the replica is at
// its bound.
func (h *fnHeld) enter(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.all >= heldPerReplica || h.per[id] >= heldPerFunction {
		return false
	}
	if h.per == nil {
		h.per = map[string]int{}
	}
	h.per[id]++
	h.all++
	return true
}

func (h *fnHeld) leave(id string) {
	h.mu.Lock()
	if h.per[id]--; h.per[id] <= 0 {
		delete(h.per, id)
	}
	h.all--
	h.mu.Unlock()
}

// fnForwarded sets what an instance is told of the client. TLS ends in this proxy and nothing in
// front of it is trusted, so nothing the client sent is believed: X-Forwarded-For is one address,
// the peer's, X-Forwarded-Proto is what this listener served, and every other X-Forwarded-*
// header (the reverse proxy itself drops only For, Host, Proto and Forwarded), True-Client-IP,
// X-Real-IP and CF-* are dropped, which a framework may believe as readily and which here are
// only ever the client's word. So are the same names written with an underscore (X_Forwarded_For):
// a CGI-style server hands both spellings to the code as one variable, and which of the two wins
// is the server's choice.
func fnForwarded(pr *httputil.ProxyRequest) {
	for h := range pr.Out.Header {
		k := strings.ReplaceAll(strings.ToLower(h), "_", "-")
		if strings.HasPrefix(k, "x-forwarded-") || k == "true-client-ip" || k == "x-real-ip" || strings.HasPrefix(k, "cf-") {
			delete(pr.Out.Header, h)
		}
	}
	pr.SetXForwarded()
}

// InternalSources serves fn only to a caller whose address is in sources. Any other caller gets the answer of a
// host nobody has, before anything is looked up, woken or counted. The address is the peer's, the one the connection
// came from: the Service keeps it (externalTrafficPolicy Local), and no header a client sends is read for it. With no
// sources fn is returned as it is.
func InternalSources(sources []netip.Prefix, fn http.Handler) http.Handler {
	if len(sources) == 0 {
		return fn
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err == nil && slices.ContainsFunc(sources, func(p netip.Prefix) bool { return p.Contains(peer.Addr().Unmap()) }) {
			fn.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "The function was not found", "code": http.StatusNotFound})
	})
}

// FunctionHandler returns the proxy handler for functions under domain (lowercase). waker
// (required) must point at the portal's function routes: POST {URL}/{id}/wake and POST
// {URL}/activity. lookup is asked on every request, so it must answer from memory (K8sFnLookup).
// A host that is not a function host is answered 404: WithFunctions puts the sandbox handler
// behind it.
func FunctionHandler(domain string, lookup FnLookup, pods FnPods, waker *Waker, act *Activity, log *slog.Logger) http.Handler {
	return functionHandler(domain, lookup, pods, waker, act, &fnHeld{}, log)
}

func functionHandler(domain string, lookup FnLookup, pods FnPods, waker *Waker, act *Activity, held *fnHeld, log *slog.Logger) http.Handler {
	return fnHandler(domain, lookup, pods, waker, act, held, nil, log)
}

// fnHandler is the function handler of either proxy: pub nil for the private one, the public mode's settings for the
// public one (fn_public.go).
func fnHandler(domain string, lookup FnLookup, pods FnPods, waker *Waker, act *Activity, held *fnHeld, pub *FnPublic, log *slog.Logger) http.Handler {
	tr := upstreamTransport()
	// The public proxy's rate limits: of its callers, and of the requests that failed the token.
	limits, refused := &fnLimiter{}, &fnLimiter{}
	if pub != nil {
		tr.ResponseHeaderTimeout = pub.ResponseHeaderTimeout
		limits.replicas, refused.replicas = pub.Replicas, pub.Replicas
	}
	ready := &fnCache[[]string]{okTTL: fnCacheTTL, missTTL: fnPoll}
	fail := func(w http.ResponseWriter, code int, retryAfter, msg string) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		writeJSON(w, code, map[string]any{"message": msg, "code": code})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if pub != nil && ctx.Err() != nil {
			// The client is gone, or cut (below) ended an HTTP/1 connection's context just as its last answer went out.
			// Close it: a return here would be an empty 200 to a request no instance got.
			panic(http.ErrAbortHandler)
		}
		// Nothing is looked up, and nothing is kept, for a host that is not a function host.
		hostHeader := r.Host
		if pub != nil { // the Host alone, without its port and a trailing dot
			hostHeader = strings.TrimSuffix((&url.URL{Host: r.Host}).Hostname(), ".")
		}
		host, ok := functionHost(hostHeader, domain)
		lookup, watched := lookup, ctx
		if pub != nil && pub.Domains != nil {
			name := strings.ToLower(hostHeader)
			if !pub.Domains.sameServer(r.TLS, name) {
				fail(w, http.StatusMisdirectedRequest, "", "The host is not the one of the TLS connection")
				return
			}
			if b, found := pub.Domains.find(name); found { // from here on it is the function's own host
				host, ok, lookup = b.label, true, pub.Domains.only(lookup, name, b.fnBinding)
				var stop context.CancelFunc
				watched, stop = pub.Domains.watch(ctx, name, b.fnBinding)
				defer stop()
			}
		}
		if !ok {
			fail(w, http.StatusNotFound, "", "The function was not found")
			return
		}
		// cut ends what the request still does with its client, which the end of its context alone does not: a read of its
		// body fails now, a write after a moment, in which the 404 goes out. Over HTTP/1 the server may take the failed read
		// for a client that went away and end the context of the whole connection, which then serves no further request.
		cut := func() {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now())
			_ = rc.SetWriteDeadline(time.Now().Add(fnMarkEvery))
		}
		// over reports whether c, the request's context or a child of it, has ended because the function lost the public mark
		// or its custom domain ended, which it answers 404. When the client went away it ends the handler instead: a client
		// that only closed its sending side still reads, and a return would be an empty 200 to a request no instance got.
		over := func(c context.Context) bool {
			if c.Err() == nil {
				return false
			}
			if context.Cause(c) != errFnGone {
				panic(http.ErrAbortHandler)
			}
			cut()
			if r.ProtoMajor == 1 { // over HTTP/2 it would end the other requests' connection
				w.Header().Set("Connection", "close")
			}
			fail(w, http.StatusNotFound, "", "The function was not found")
			return true
		}
		// refuse is fail for a request that is counted as activity: it does not wait for the rest of an HTTP/1 upload, which
		// the client may never send and without which neither the answer goes out nor the request ends.
		refuse := func(w http.ResponseWriter, code int, retryAfter, msg string) {
			if r.ProtoMajor == 1 && r.ContentLength != 0 {
				cut()
				w.Header().Set("Connection", "close")
			}
			fail(w, code, retryAfter, msg)
		}
		// named returns the function the host names now: false (answered, with fail) when there is none to serve, or c has
		// ended.
		named := func(c context.Context, fail func(http.ResponseWriter, int, string, string)) (Fn, bool) {
			f, err := lookup(c, host)
			if over(c) {
				return Fn{}, false
			}
			if errors.Is(err, ErrNotFound) {
				fail(w, http.StatusNotFound, "", "The function was not found")
				return Fn{}, false
			}
			if err != nil {
				log.Error("function lookup failed", "host", host, "err", err)
				fail(w, http.StatusBadGateway, "", "Function lookup failed")
				return Fn{}, false
			}
			return f, true
		}
		f, ok := named(watched, fail)
		if !ok {
			return
		}
		token := r.Header.Get(fnTokenHeader) // admit takes the header off the request
		// The public proxy's checks come before anything is woken or counted: a request they refuse costs the cluster
		// and the function's owner nothing.
		if pub != nil {
			if code, retryAfter, msg := pub.admit(w, r, f, limits, refused); code != 0 {
				fail(w, code, retryAfter, msg)
				return
			}
		}
		if f.Suspended {
			fail(w, http.StatusServiceUnavailable, "", "The function is suspended")
			return
		}
		// A held request is activity too: the instance it is waiting for must not be reaped.
		act.begin(f.ID)
		defer act.end(f.ID)

		body := &fnBody{ReadCloser: r.Body}
		// sent: the transport had a connection to an instance, so the request may have reached it.
		var sent atomic.Bool
		// served is the request as an instance gets it. On the public proxy it ends when the function loses the mark, or
		// its custom domain ends: a stream or a WebSocket opened before does not go on. A request still held for an
		// instance then is answered 404 at once (the wake and the waits below, and the ErrorHandler should it be on its
		// way to one).
		served := ctx
		if pub != nil {
			var stop context.CancelFunc
			served, stop = watchMark(watched, lookup, host, f)
			defer stop()
			cutDone := make(chan struct{})
			var stuck *time.Timer
			keep := context.AfterFunc(served, func() {
				defer close(cutDone)
				cut()
				stuck = time.AfterFunc(fnStuckAfter, func() { closeConn(ctx) })
			})
			defer func() {
				if !keep() {
					<-cutDone // w, and its connection, are another request's once this one returned
					stuck.Stop()
				}
			}()
		}
		defer body.ReadCloser.Close() // what the reverse proxy does on its way out, for the real body
		// The wrapped body goes on a copy of the request. The server looks at the Body of its own
		// request to see whether the client's connection can take another request; with a type it
		// does not know there, it would read what is left of an unread body as the next request.
		r = r.WithContext(httptrace.WithClientTrace(served, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { sent.Store(true) },
		}))
		r.Body = body
		holding := false
		// hold takes a place for a request that waits for an instance: false (answered) at the bounds.
		hold := func() bool {
			if !holding {
				if !held.enter(f.ID) {
					fail(w, http.StatusServiceUnavailable, "2", "Too many requests are waiting for the function")
					return false
				}
				holding = true
			}
			return true
		}
		release := func() {
			if holding {
				held.leave(f.ID)
				holding = false
			}
		}
		defer release()
		deadline := time.Now().Add(waker.Wait)
		woke := false
		// failed: the instance that refused the last dial; waited: the request has waited since.
		failed, waited := "", false
		for refused := 0; ; {
			var addrs []string
			for {
				var err error
				addrs, err = ready.get(served, f.ID, func(ctx context.Context) ([]string, error) { return pods(ctx, f) })
				if over(served) {
					return
				}
				if err == nil {
					break
				}
				if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrNotReady) {
					log.Error("function pod lookup failed", "function", f.ID, "err", err)
					fail(w, http.StatusBadGateway, "", "Function lookup failed")
					return
				}
				// From here the request waits for an instance: within the bounds only.
				if !hold() {
					return
				}
				switch {
				case errors.Is(err, ErrNotFound) && !woke: // no instance: ask for one, once
					werr := waker.Wake(served, f.ID, f.Port, "", "")
					var we *WakeError
					switch {
					case werr == nil:
					case errors.Is(werr, ErrNotFound): // the portal does not know it: it is being deleted
						fail(w, http.StatusNotFound, "", "The function was not found")
						return
					case errors.As(werr, &we) && we.Status == http.StatusForbidden: // suspended, or its project is
						fail(w, http.StatusServiceUnavailable, "", "The function is not available")
						return
					case errors.As(werr, &we):
						log.Warn("function wake", "function", f.ID, "err", werr)
						fail(w, http.StatusServiceUnavailable, we.RetryAfter, "The function could not be started yet")
						return
					case over(served): // while the wake was asked for
						return
					default: // no status of the portal's (a wake URL that is no URL): not the empty 200 of a handler that wrote nothing
						log.Error("function wake", "function", f.ID, "err", werr)
						fail(w, http.StatusServiceUnavailable, "2", "The function could not be started yet")
						return
					}
					woke = true
					ready.forget(f.ID)
					continue
				case !time.Now().Before(deadline):
					fail(w, http.StatusServiceUnavailable, "2", "The function is starting")
					return
				}
				select {
				case <-time.After(fnPoll):
				case <-served.Done():
					over(served)
					return
				}
			}
			if failed != "" {
				// Not the one that just refused, should the cluster still list it.
				others := slices.DeleteFunc(slices.Clone(addrs), func(a string) bool { return a == failed })
				// Another instance is tried at once, once. Otherwise the request waits for one as for
				// a start, held and within the same deadline: when the only instance refuses, its
				// process has stopped and is restarting, and the cluster lists it as ready for about
				// a second more (the rc.1 drill's F3-a: every request then was answered 502). It is
				// dialed again every fnPoll; the dial is what finds it back.
				if !waited && (len(others) == 0 || refused > 1) {
					if !time.Now().Before(deadline) {
						fail(w, http.StatusBadGateway, "", "The function instance is not reachable")
						return
					}
					if !hold() {
						return
					}
					select {
					case <-time.After(fnPoll):
					case <-served.Done():
						over(served)
						return
					}
					waited = true
					continue // the list again: the cluster may name another instance by now
				}
				if len(others) > 0 {
					addrs = others
				}
			}
			// The function may have changed while the request waited, and watchMark looks only every fnMarkEvery: what let the
			// request in must hold now, or no instance gets it.
			now, ok := named(served, refuse)
			switch {
			case !ok:
				return
			case now.ID != f.ID || (pub != nil && !now.Public):
				refuse(w, http.StatusNotFound, "", "The function was not found")
				return
			case pub != nil && !authorized(now, token):
				refuse(w, http.StatusUnauthorized, "", fnNeedsToken)
				return
			case now.Suspended:
				refuse(w, http.StatusServiceUnavailable, "", "The function is suspended")
				return
			}
			release()

			target := &url.URL{Scheme: "http", Host: addrs[rand.IntN(len(addrs))]} // an equal share each
			again := false
			(&httputil.ReverseProxy{
				Rewrite: func(pr *httputil.ProxyRequest) {
					pr.SetURL(target)
					pr.Out.Host = pr.In.Host // SetURL rewrites Host; keep the original
					fnForwarded(pr)
				},
				Transport:     tr,
				FlushInterval: -1,
				ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
					if context.Cause(served) == errFnGone && over(served) { // under the request
						return
					}
					var big *http.MaxBytesError
					if errors.As(err, &big) { // a body without a length that went past the public proxy's cap
						fail(w, http.StatusRequestEntityTooLarge, "", "The request body is too large")
						return
					}
					var oe *net.OpError
					if errors.As(err, &oe) && oe.Op == "dial" {
						// The pod is gone: look again. Once per request: one that waits re-reads the
						// list as it expires, so the dials of the waiting requests cost no LIST each.
						if failed == "" {
							ready.forget(f.ID)
						}
						// A request that never had a connection was not sent and can go to another
						// instance, or to the same one once it is back: a rollout or a scale-down stops
						// a pod while its address is still cached here, a crash while the cluster still
						// lists it. A dial error alone does not say so: the transport dials again by
						// itself for a request it may replay (a GET, say) after it was written to a
						// kept-alive connection that then failed.
						if again = !sent.Load() && !body.read.Load() && ctx.Err() == nil; again {
							return
						}
						fail(w, http.StatusBadGateway, "", "The function instance is not reachable")
						return
					}
					log.Warn("upstream error", "function", f.ID, "err", err)
					var ne net.Error
					if pub != nil && errors.As(err, &ne) && ne.Timeout() { // the public proxy's ResponseHeaderTimeout
						fail(w, http.StatusGatewayTimeout, "", "The function did not answer in time")
						return
					}
					fail(w, http.StatusBadGateway, "", "Bad gateway")
				},
			}).ServeHTTP(w, r)
			if !again {
				return
			}
			failed, waited = target.Host, false
			refused++
			body.closed.Store(false)
		}
	})
}

// fnBody is the body of a request that may be offered to a second instance. The transport closes
// a request's body when it gives up on it, also when it never connected; Close here only stops
// further reads, so that a body nobody read is still whole for the second attempt. The handler
// closes the real body when it is done.
type fnBody struct {
	io.ReadCloser
	read, closed atomic.Bool
}

func (b *fnBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	b.read.Store(true)
	return b.ReadCloser.Read(p)
}

func (b *fnBody) Close() error {
	b.closed.Store(true)
	return nil
}

// Activity is which functions have traffic: the ones that got a request since the last report
// and the ones with a request in flight (a stream or WebSocket can outlast many reports).
//
// The periodic report alone would leave a request that ends a quiet spell unknown to the portal
// for up to a period, and the reaper would stop the instance under it. So the first request of a
// function that was in neither this period nor the last report is reported at once (first).
//
// The periodic report is sent when it is empty too, under the name of this replica: what the
// portal may take for idle is what the reports it received left out, not what it has not heard
// of. A replica whose reports do not arrive is one that may be serving anything.
//
// The periodic report also carries each function's load in the period: the most requests it had
// in flight at once (a request that outlasts the period counts in the next one too) and how many
// it started. The portal adds up the load of every replica and scales the function to it.
type Activity struct {
	replica  string // this proxy among the replicas: the host name, which in a pod is the pod's name
	mu       sync.Mutex
	inflight map[string]int
	peak     map[string]int  // the most in flight at once this period
	requests map[string]int  // started this period
	seen     map[string]bool // since the last report
	prev     map[string]bool // in the last report: stamped less than a period ago
	first    chan string     // to report now; when full the periodic report carries them
}

// fnLoad is one function's load in a report period.
type fnLoad struct {
	Peak     int `json:"peak"`
	Requests int `json:"requests"`
}

// NewActivity returns an empty Activity.
func NewActivity() *Activity {
	host, _ := os.Hostname()
	return &Activity{replica: host, inflight: map[string]int{}, peak: map[string]int{}, requests: map[string]int{},
		seen: map[string]bool{}, prev: map[string]bool{}, first: make(chan string, fnActivityBatch)}
}

func (a *Activity) begin(id string) {
	a.mu.Lock()
	a.inflight[id]++
	a.requests[id]++
	a.peak[id] = max(a.peak[id], a.inflight[id])
	quiet := !a.seen[id] && !a.prev[id]
	a.seen[id] = true
	a.mu.Unlock()
	if quiet {
		select {
		case a.first <- id:
		default:
		}
	}
}

func (a *Activity) end(id string) {
	a.mu.Lock()
	if a.inflight[id]--; a.inflight[id] <= 0 {
		delete(a.inflight, id)
	}
	a.mu.Unlock()
}

// take returns the functions to report and their load, and starts a new period.
func (a *Activity) take() ([]string, map[string]fnLoad) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.inflight {
		a.seen[id] = true
	}
	ids := slices.Collect(maps.Keys(a.seen))
	a.prev, a.seen = a.seen, map[string]bool{}
	load := make(map[string]fnLoad, len(a.peak))
	for id, p := range a.peak {
		load[id] = fnLoad{Peak: p, Requests: a.requests[id]}
	}
	a.peak, a.requests = maps.Clone(a.inflight), map[string]int{} // what is in flight goes on
	// This report carries whatever was still waiting to be sent at once.
	for pending := true; pending; {
		select {
		case <-a.first:
		default:
			pending = false
		}
	}
	return ids, load
}

// Report sends one activity report through w: every function that has traffic, or none. Functions
// of a report that failed are sent again with the next one: a lost report would let the reaper
// stop a function that is serving. A report the portal refused (403) is the exception: reportActivity
// has sent its functions again by then, and the ones the portal refuses are not kept for the next.
//
// The request that ends the report is the one the portal takes as "this is all": the ones before
// it, and the last one too when one of them failed, are marked partial. It carries the load, of
// the fnActivityBatch functions with the highest peak; the load of a report that failed is not
// sent again (the next period has its own).
//
// ponytail: the functions of a report in several requests are stamped as each request arrives,
// the report as its last one does; exact while a proxy has at most fnActivityBatch functions with
// traffic, or its requests are answered within seconds.
func (a *Activity) Report(ctx context.Context, w *Waker, log *slog.Logger) {
	a.report(ctx, w, log, true)
}

// Stop sends the last report of a replica that shuts down, once its requests have drained: the
// functions it had traffic for since the report before, and no load. The replicas that took its
// traffic report it from now on; the load of its last period, left on record, would count on top
// of theirs for two periods and scale every loaded function up on each restart of a proxy.
func (a *Activity) Stop(ctx context.Context, w *Waker, log *slog.Logger) {
	a.report(ctx, w, log, false)
}

func (a *Activity) report(ctx context.Context, w *Waker, log *slog.Logger, withLoad bool) {
	all, load := a.take()
	if !withLoad {
		load = map[string]fnLoad{}
	}
	chunks := slices.Collect(slices.Chunk(all, fnActivityBatch))
	if len(chunks) == 0 {
		chunks = [][]string{{}}
	}
	if len(load) > fnActivityBatch { // ponytail: the busiest only, as many as the portal takes
		ids := slices.SortedFunc(maps.Keys(load), func(x, y string) int { return load[y].Peak - load[x].Peak })
		for _, id := range ids[fnActivityBatch:] {
			delete(load, id)
		}
	}
	failed := false
	for i, ids := range chunks {
		last := i == len(chunks)-1
		var l map[string]fnLoad
		if last {
			l = load
		}
		if err := w.reportActivity(ctx, a.replica, ids, failed || !last, l); err != nil {
			log.Warn("function activity report", "functions", len(ids), "err", err)
			failed = true
			if errors.Is(err, errReportRefused) {
				continue // its other functions went in the halves; sent again it would be refused again
			}
			a.mu.Lock()
			for _, id := range ids {
				a.seen[id] = true
			}
			a.mu.Unlock()
		}
	}
}

// Run reports every interval, and a function's first request after a quiet spell at once, until
// ctx ends.
func (a *Activity) Run(ctx context.Context, w *Waker, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Report(ctx, w, log)
		case id := <-a.first:
			ids := []string{id}
			for more := true; more && len(ids) < fnActivityBatch; {
				select {
				case id := <-a.first:
					ids = append(ids, id)
				default:
					more = false
				}
			}
			// On failure they are still in seen: the next periodic report carries them.
			if err := w.reportActivity(ctx, a.replica, ids, true, nil); err != nil {
				log.Warn("function activity report", "functions", len(ids), "err", err)
			}
		}
	}
}

// errReportRefused is a report the portal refused whole for what it names (403): the public proxy's report of a
// function that lost its mark while a request of it was served, which the portal takes for a function that is not
// public. reportActivity sends the others again without it.
var errReportRefused = errors.New("activity report refused")

// reportActivity sends one request of a report. When the portal refuses it, its functions (ids and the load's) go
// again in halves as partial requests, each half the portal takes stamped, until every function it refuses is alone;
// a request that is not partial then goes again without those, with the load of the others. A refused function so
// costs no other function its stamp, nor its load unless that last request is refused as well (another function
// lost its mark after its half was taken): reportActivity then returns errReportRefused, the stamps of the halves
// stand, and the load of that period is not sent again.
//
// ponytail: about 2*log2(n) requests more for each refused function of n, about 2n when the portal refuses them
// all (as it does while it cannot read a provider's settings).
func (w *Waker) reportActivity(ctx context.Context, replica string, ids []string, partial bool, load map[string]fnLoad) error {
	err := w.postActivity(ctx, replica, ids, partial, load)
	if !errors.Is(err, errReportRefused) {
		return err
	}
	fns := slices.Clone(ids)
	for id := range load {
		if !slices.Contains(ids, id) {
			fns = append(fns, id)
		}
	}
	refused := map[string]bool{}
	if err := w.refusedOf(ctx, replica, fns, refused); err != nil || partial {
		return err
	}
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return refused[id] })
	load = maps.Clone(load)
	maps.DeleteFunc(load, func(id string, _ fnLoad) bool { return refused[id] })
	return w.postActivity(ctx, replica, ids, false, load)
}

// refusedOf sends fns, functions the portal refused together, again in two halves as partial requests, and adds
// to refused each one it refuses alone.
func (w *Waker) refusedOf(ctx context.Context, replica string, fns []string, refused map[string]bool) error {
	if len(fns) <= 1 {
		for _, id := range fns {
			refused[id] = true
		}
		return nil
	}
	for _, half := range [][]string{fns[:len(fns)/2], fns[len(fns)/2:]} {
		err := w.postActivity(ctx, replica, half, true, nil)
		if errors.Is(err, errReportRefused) {
			err = w.refusedOf(ctx, replica, half, refused)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// postActivity: POST {URL}/activity {"ids": [...], "every": seconds, "replica": name, "partial":
// bool, "load": {id: {"peak": n, "requests": n}}}, same bearer as the wake. partial says the ids
// are not all the replica has traffic for; load is absent from a partial report.
func (w *Waker) postActivity(ctx context.Context, replica string, ids []string, partial bool, load map[string]fnLoad) error {
	ctx, cancel := context.WithTimeout(ctx, fnActivityTimeout)
	defer cancel()
	b := map[string]any{"ids": ids, "every": int(FnActivityEvery / time.Second), "replica": replica, "partial": partial}
	if load != nil {
		b["load"] = load
	}
	body, _ := json.Marshal(b)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL+"/activity", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: status %d", errReportRefused, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("activity report: status %d", resp.StatusCode)
	}
	return nil
}
