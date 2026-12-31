package dnsnames

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	desecDomainOne = `{"name":"example.org","published":"2018-09-18T17:21:38.348112Z","minimum_ttl":60,"status":{"nameserver_status":"other_provider","nameservers":["ns.other.example."]}}`
	desecDomainTwo = `{"name":"example.net","published":"2018-09-18T17:21:38.348112Z","minimum_ttl":900,"status":{"nameserver_status":"correctly_delegated","nameservers":["ns1.desec.io.","ns2.desec.org."]}}`
	desecForeign   = `"part 1" "part 2\013"`
)

// A token can read both domains but only write TXT at the allowed names.
func desecFake(t *testing.T, fields map[string]string) providerFake {
	t.Helper()
	sets := map[string]desecRRset{
		"example.org/rrsets/_acme-challenge/TXT/":      {Subname: "_acme-challenge", Type: "TXT", TTL: 300, Records: []string{`"foreign"`}},
		"example.org/rrsets/_acme-challenge.shop/TXT/": {Subname: "_acme-challenge.shop", Type: "TXT", TTL: 120, Records: []string{desecForeign}},
		"example.org/rrsets/_acme-challenge.api/TXT/":  {Subname: "_acme-challenge.api", Type: "TXT", TTL: 120, Records: []string{desecForeign}},
	}
	var mu sync.Mutex
	var short, lose bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Token "+fields["token"] || strings.Contains(r.URL.String(), fields["token"]) {
			t.Error("deSEC requires the token only in the Authorization header")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/domains/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			switch path {
			case "":
				switch r.URL.RawQuery {
				case "cursor=":
					w.Header().Set("Link", `<http://127.0.0.1:1/domains/?cursor=a%2Bb%2F%3D>; rel="next"`)
					fmt.Fprint(w, "["+desecDomainOne+"]")
				case "cursor=a%2Bb%2F%3D":
					if short {
						w.Header().Set("Retry-After", "11")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					fmt.Fprint(w, "["+desecDomainTwo+"]")
				default:
					t.Error("missing or changed deSEC pagination cursor")
					w.WriteHeader(http.StatusBadRequest)
				}
			case "example.org/":
				fmt.Fprint(w, desecDomainOne)
			case "example.net/":
				fmt.Fprint(w, desecDomainTwo)
			default:
				if set, ok := sets[path]; ok {
					_ = json.NewEncoder(w).Encode(set)
				} else {
					http.NotFound(w, r)
				}
			}
			return
		}
		set, exists := sets[path]
		switch r.Method {
		case http.MethodPost:
			if json.NewDecoder(r.Body).Decode(&set) != nil || !strings.HasSuffix(path, "/rrsets/") || set.Type != "TXT" || len(set.Records) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sub := set.Subname
			if sub == "" {
				sub = "@"
			}
			path += sub + "/TXT/"
			_, exists = sets[path]
			minTTL := 60
			if strings.HasPrefix(path, "example.net/") {
				minTTL = 900
			}
			if exists || set.TTL < minTTL {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		case http.MethodPatch:
			if !exists {
				http.NotFound(w, r)
				return
			}
			var patch map[string][]string
			if json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch) != 1 || patch["records"] == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			set.Records = patch["records"]
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch path {
		case "example.org/rrsets/_acme-challenge/TXT/", "example.org/rrsets/_acme-challenge.shop/TXT/", "example.org/rrsets/_acme-challenge.api/TXT/", "example.net/rrsets/@/TXT/":
		default:
			if !strings.HasPrefix(path, "example.org/rrsets/_acme-challenge.n") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		for _, v := range set.Records {
			if !strings.HasPrefix(v, `"`) || !strings.HasSuffix(v, `"`) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if len(set.Records) == 0 {
			delete(sets, path)
		} else {
			sets[path] = set
		}
		if lose {
			panic(http.ErrAbortHandler)
		}
		switch {
		case len(set.Records) == 0:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		}
		if len(set.Records) > 0 {
			_ = json.NewEncoder(w).Encode(set)
		}
	}))
	t.Cleanup(srv.Close)
	return providerFake{
		server: srv, zones: 2, addMethod: http.MethodPatch, removeMethod: http.MethodPatch,
		short: func(b bool) { mu.Lock(); defer mu.Unlock(); short = b },
		lose:  func(b bool) { mu.Lock(); defer mu.Unlock(); lose = b },
		values: func() (out []string) {
			mu.Lock()
			defer mu.Unlock()
			for _, r := range sets["example.org/rrsets/_acme-challenge/TXT/"].Records {
				out = append(out, strings.Trim(r, `"`))
			}
			return out
		},
	}
}

func TestDeSECRRsets(t *testing.T) {
	const token = "fake-deSEC-token"
	f := desecFake(t, map[string]string{"token": token})
	d := desec{f.server.URL, token}
	ctx := t.Context()
	zones, err := d.Zones(ctx)
	if err != nil || len(zones) != 2 || zones[0].Active || !zones[1].Active || slices.Contains(zones[0].NameServers, "ns.other.example.") {
		t.Fatalf("unexpected zones: %+v, %v", zones, err)
	}
	if c, _ := delegated([]Credential{{Provider: "desec", Zones: zones}}, proofName, Door{TokenZone: "example.org", TokenServers: "ns.other.example"}); c != nil {
		t.Fatal("matched deSEC to another provider's delegation")
	}
	if c, _ := delegated([]Credential{{Provider: "desec", Zones: zones}}, "_acme-challenge.example.net", Door{TokenZone: "example.net", TokenServers: "ns1.desec.io, ns2.desec.org"}); c == nil {
		t.Fatal("did not match deSEC delegation")
	}
	for _, tc := range []struct {
		name, zone    string
		value, record string
		ttl           int
		foreign       []string
	}{
		{"_acme-challenge.shop.example.org", "example.org", "part 1part 2\r", `"part 1part 2\013"`, 120, []string{desecForeign}},
		{"EXAMPLE.NET.", "example.net", "proof", `"proof"`, 900, nil},
	} {
		if id, err := d.AddTXT(ctx, tc.zone, tc.name, tc.value); id != "" || err != nil {
			t.Fatalf("add: %q, %v", id, err)
		}
		p, err := desecPath(tc.zone, tc.name)
		if err != nil {
			t.Fatal(err)
		}
		set, err := d.rrset(ctx, p)
		if err != nil || set.TTL != tc.ttl || !slices.Equal(set.Records, append(slices.Clone(tc.foreign), tc.record)) {
			t.Fatalf("expected TTL %d and preserved records, got %+v, %v", tc.ttl, set, err)
		}
		if found, err := d.hasTXT(ctx, tc.zone, tc.name, tc.value); !found || err != nil {
			t.Fatalf("read back: %v, %v", found, err)
		}
		for _, expected := range []bool{true, false} {
			if found, err := d.RemoveTXT(ctx, tc.zone, tc.name, tc.value, ""); found != expected || err != nil {
				t.Fatalf("remove: %v, %v, want %v", found, err, expected)
			}
		}
		set, err = d.rrset(ctx, p)
		if err != nil || !slices.Equal(set.Records, tc.foreign) {
			t.Fatalf("cleanup changed a foreign record or left ours behind: %+v, %v", set, err)
		}
	}
	_, err = d.AddTXT(ctx, "example.org", "_acme-challenge.denied.example.org", "proof")
	var no *refusal
	if !errors.As(err, &no) || !no.token() || no.status != 403 {
		t.Fatalf("write outside the exact policy: %v", err)
	}
	if _, err := d.RemoveTXT(ctx, "gone.example.org", "_acme-challenge.gone.example.org", "proof", ""); !errors.As(err, &no) || no.status != 404 {
		t.Fatalf("an inaccessible domain is not proof of an absent RRset: %v", err)
	}
}

func TestDeSECScopedTokens(t *testing.T) {
	ctx := t.Context()
	f := desecFake(t, map[string]string{"token": "fake-deSEC-token"})
	const (
		apexPath = "/domains/example.org/rrsets/_acme-challenge/TXT/"
		shopPath = "/domains/example.org/rrsets/_acme-challenge.shop/TXT/"
	)
	var denyShop atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allowed bool
		switch r.Header.Get("Authorization") {
		case "Token fake-apex-token":
			allowed = r.URL.Path == apexPath
		case "Token fake-shop-token":
			allowed = r.URL.Path == shopPath && !denyShop.Load() || r.URL.Path == "/domains/example.org/rrsets/_acme-challenge.api/TXT/"
		default:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && !allowed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		r.Header.Set("Authorization", "Token fake-deSEC-token")
		f.server.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	s.Endpoint = srv.URL
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	create := func(name string) string {
		t.Helper()
		c, err := s.create(ctx, "owner", "", credentialInput{name: name, provider: "desec", fields: map[string]string{"token": "fake-" + name + "-token"}}, func(context.Context) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	apex, shop := create("apex"), create("shop") // the apex credential is older
	const shopHost = "shop.example.org"
	const shopProof = challenge + shopHost
	check := func(id, name string, ok bool) (*Credential, *CheckResult) {
		t.Helper()
		c, res, err := s.Check(ctx, "owner", id, name)
		if err != nil || res.OK != ok {
			t.Fatalf("check %s: %+v, %v", name, res, err)
		}
		return c, res
	}
	check(shop, "example.org", false)
	check(shop, shopHost, true)
	c, denied := check(shop, "example.org", false)
	if denied.Message != "This token may not change the TXT record at "+proofName {
		t.Errorf("expected exact record in denial, got %q", denied.Message)
	}
	if z := c.Zones[0]; !z.Editable || z.ProvedFor != shopProof || c.Problem != "" {
		t.Error("the denied check erased another record's proof")
	}
	const apiHost = "api.example.org"
	const apiProof = challenge + apiHost
	check(shop, apiHost, true)
	check(apex, "example.org", true)
	if err := s.AddTXT(ctx, "owner", shop+"/desec/example.org", proofName, "denied"); err == nil || !strings.Contains(err.Error(), "deSEC") {
		t.Errorf("the scoped write refusal should name deSEC: %v", err)
	}

	d := Door{TokenZone: "example.org", TokenServers: "ns1.desec.io, ns2.desec.org"}
	choose := func(name, id string) string {
		t.Helper()
		c, z, err := s.For(ctx, "owner", name, d)
		if err != nil || c == nil || c.ID != id {
			t.Fatalf("selected the wrong token for %s: %v", name, err)
		}
		by, _, _, err := c.Writer(z)
		if err != nil {
			t.Fatal(err)
		}
		return by
	}
	for _, tc := range []struct{ name, id string }{{shopProof, shop}, {apiProof, shop}, {proofName, apex}} {
		by := choose(tc.name, tc.id)
		if err := s.AddTXT(ctx, "owner", by, tc.name, "order-value"); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveTXT(ctx, "owner", by, tc.name, "order-value"); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := s.claim(ctx, "owner", shop)
	if err != nil {
		t.Fatal(err)
	}
	denyShop.Store(true)
	if err := s.AddTXT(ctx, "owner", shop+"/desec/example.org", shopProof, "denied"); err == nil {
		t.Fatal("write after policy change succeeded")
	}
	beforeDenial := *claimed
	if err := s.save(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	choose(shopProof, apex) // saving a claim must not restore the denied proof
	choose(apiProof, shop)
	denyShop.Store(false)
	check(shop, shopHost, true)
	s.forgetTXTProof(ctx, &beforeDenial, "example.org", shopProof) // a late refusal of an old proof
	choose(shopProof, shop)
	denyShop.Store(true)
	check(shop, shopHost, false)
	choose(shopProof, apex)
	choose(apiProof, shop)

	// A rename retains the old proof, but replacing the token drops it.
	if _, err := s.Update(ctx, "owner", shop, "renamed", "", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	choose(apiProof, shop)
	in := credentialInput{fields: map[string]string{"token": "fake-shop-token"}}
	if _, err := s.update(ctx, "owner", shop, in, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	choose(apiProof, apex)
}

func TestDeSECProofLimit(t *testing.T) {
	c := Credential{Provider: "desec", Zones: []Zone{{ZoneID: "example.org"}, {ZoneID: "example.net"}}}
	for i := range 65 {
		row := c
		name := fmt.Sprintf("_acme-challenge.%d.example.org", i%64)
		c.checkedTXT = &txtProof{ZoneID: "example.org", Name: name, Check: fmt.Sprint(i)}
		c.syncTXTProofs(&row)
	}
	// Rechecking a name moves it to the end without spending another slot.
	if len(c.TXTProofs) != 64 || c.TXTProofs[0].Check != "1" || c.TXTProofs[63].Check != "64" {
		t.Fatal("expected 64 unique proofs, oldest first")
	}
	row := c
	c.checkedTXT = &txtProof{ZoneID: "example.net", Name: "_acme-challenge.example.net", Check: "65"}
	c.syncTXTProofs(&row)
	if len(c.TXTProofs) != 64 || c.TXTProofs[0].Check != "2" || c.TXTProofs[63].Check != "65" {
		t.Fatal("expected to evict the oldest proof across all zones")
	}
	if c.ProvedTXT(&c.Zones[1], c.TXTProofs[0].Name) {
		t.Fatal("a proof for one zone applied to another")
	}
}

func TestDeSECPageLimit(t *testing.T) {
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`</domains/?cursor=%d>; rel="next"`, pages.Add(1)))
		fmt.Fprint(w, "["+desecDomainOne+"]")
	}))
	defer srv.Close()
	d := desec{srv.URL, "fake-deSEC-token"}
	zones, err := d.Zones(t.Context())
	if len(zones) != 0 || !errors.Is(err, errTooMany) || pages.Load() != 40 {
		t.Fatalf("page limit: %d zones, %d pages, %v", len(zones), pages.Load(), err)
	}
	if err := providerByID("desec").listErr(err); !strings.Contains(err.Error(), "more than 2000 domains") {
		t.Fatal("unexpected message for a deSEC account with too many domains")
	}
}

func TestDeSECRetryAfter(t *testing.T) {
	const token = "fake-deSEC-token"
	f := desecFake(t, map[string]string{"token": token})
	var reads, writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.RawQuery == "cursor=" && reads.Add(1) == 1 ||
			r.Method == http.MethodPatch && writes.Add(1) > 0 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		f.server.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	d := desec{srv.URL, token}
	start := time.Now()
	if zones, err := d.Zones(t.Context()); err != nil || len(zones) != 2 || reads.Load() != 2 || time.Since(start) < time.Second {
		t.Fatalf("read did not honor Retry-After: %d calls, %d zones, %v", reads.Load(), len(zones), err)
	}
	_, err := d.AddTXT(t.Context(), "example.org", proofName, "one")
	var no *refusal
	var slow *throttled
	if !errors.Is(err, ErrUnavailable) || errors.As(err, &no) || !errors.As(err, &slow) || slow.after != time.Second || writes.Load() != 1 {
		t.Fatalf("throttled write: %d calls, %v", writes.Load(), err)
	}
}

// desecLimits puts deSEC's limits for an account with one domain before a fake: 15 writes and 50 reads in each window, which
// is a minute there. A request above them gets 429 with whole seconds to wait, and is not done.
type desecLimits struct {
	next   http.Handler
	window time.Duration

	mu        sync.Mutex
	past      map[bool][]time.Time // by whether it writes
	throttled map[bool]int
	hook      func(w http.ResponseWriter, r *http.Request) bool // true: answered
}

func (l *desecLimits) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hook != nil && l.hook(w, r) {
		return
	}
	write, most, now := r.Method != http.MethodGet, 50, time.Now()
	if write {
		most = 15
	}
	past := slices.DeleteFunc(l.past[write], func(at time.Time) bool { return now.Sub(at) >= l.window })
	if l.past[write] = past; len(past) >= most {
		l.throttled[write]++
		w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil((l.window - now.Sub(past[0])).Seconds()))))
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	l.past[write] = append(past, now)
	l.next.ServeHTTP(w, r)
}

func (l *desecLimits) set(hook func(http.ResponseWriter, *http.Request) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hook = hook
}

// A certificate of 20 names in one domain needs more writes and reads than deSEC takes in a minute.
func TestDeSECOrderAboveTheLimit(t *testing.T) {
	ctx := t.Context()
	fields := map[string]string{"token": "fake-deSEC-token"}
	f := desecFake(t, fields)
	limits := &desecLimits{next: f.server.Config.Handler, window: 4 * time.Second, past: map[bool][]time.Time{}, throttled: map[bool]int{}}
	srv := httptest.NewServer(limits)
	defer srv.Close()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	s.Endpoint = srv.URL
	if err := s.Store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := s.create(ctx, "owner", "", credentialInput{name: "main", provider: "desec", fields: fields}, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	by := c.ID + "/desec/example.org"
	stands := func(name string) bool {
		t.Helper()
		ok, err := desec{f.server.URL, fields["token"]}.hasTXT(ctx, "example.org", name, "proof")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	markers := func(what string) {
		t.Helper()
		if n, err := s.Store.DB().C("dnsTXTChange").Count(ctx, nil); err != nil || n != 0 {
			t.Fatalf("%s: %d names wait for a write that is not on its way, %v", what, n, err)
		}
	}
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, add := range []bool{true, false} {
		for i := range 20 {
			name := fmt.Sprintf("_acme-challenge.n%d.example.org", i)
			change := s.RemoveTXT
			if add {
				change = s.AddTXT
			}
			if err := change(limited, "owner", by, name, "proof"); err != nil || stands(name) != add {
				t.Fatalf("add %t, value %d: %v", add, i+1, err)
			}
		}
	}
	if limits.throttled[true] == 0 {
		t.Fatal("the fake throttled no write")
	}
	markers("after the order")

	// A wait that is longer than the order has is not begun, and holds up nobody.
	const name = "_acme-challenge.n0.example.org"
	throttle := func(only func(*http.Request) bool, after string) {
		limits.set(func(w http.ResponseWriter, r *http.Request) bool {
			if !only(r) {
				limits.next.ServeHTTP(w, r)
				return true
			}
			w.Header().Set("Retry-After", after)
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		})
	}
	writes := func(r *http.Request) bool { return r.Method != http.MethodGet }
	throttle(writes, "3600")
	start := time.Now()
	if err := s.AddTXT(limited, "owner", by, name, "proof"); !errors.Is(err, ErrUnavailable) || time.Since(start) > 10*time.Second {
		t.Fatalf("an hour to wait: %v after %v", err, time.Since(start))
	}
	markers("after a throttled write")
	// The check of a token wrote nothing either, so it leaves nothing to clean up and proves nothing about the token.
	if _, _, err := s.Check(ctx, "owner", c.ID, "n0.example.org"); err == nil || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Fatalf("a throttled check: %v", err)
	}
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows[0].Pending) != 0 || rows[0].Problem != "" {
		t.Fatalf("after a throttled check: %+v, %v", rows, err)
	}

	// The write is done and only the look at it is throttled: nothing is on its way, and the value is not forgotten.
	wrote := false
	throttle(func(r *http.Request) bool {
		wrote = wrote || writes(r)
		return wrote && !writes(r)
	}, "3600")
	if err := s.AddTXT(limited, "owner", by, name, "proof"); !errors.Is(err, ErrUnavailable) || !stands(name) {
		t.Fatalf("a throttled look: %v", err)
	}
	markers("after a throttled look")
	wrote = false
	if _, _, err := s.Check(ctx, "owner", c.ID, "n1.example.org"); err == nil {
		t.Fatal("a check whose look was throttled proves nothing")
	}
	if rows, err := s.List(ctx, "owner"); err != nil || len(rows[0].Pending) != 1 {
		t.Fatalf("the test record that was written is forgotten: %+v, %v", rows, err)
	}
}
