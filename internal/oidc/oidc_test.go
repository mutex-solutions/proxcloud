package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/config"
)

// What the tests hold the loop to, written out and not taken from its constants:
// a realm is found at most quick after it answers while the provider may still
// be starting, and a realm that is not there is asked every slow.
const (
	quick = 4 * time.Second
	slow  = 30 * time.Second
)

// A fake identity provider on a simulated clock: a realm answers 503 until its
// time in up, and sleeping moves the clock instead of waiting.
type fakeIdP struct {
	mu       sync.Mutex
	test     *testing.T
	t        time.Duration            // simulated time since the start
	up       map[string]time.Duration // realm -> when it starts to answer
	tries    map[string][]time.Duration
	waits    []time.Duration
	zeroWait bool // a wait of zero was asked: the clock would not move
	fail     func(realm string, at time.Duration) (status int, body string)
	end      time.Duration // sleep reports "context ended" from here on
	srv      *httptest.Server
}

func newFakeIdP(t *testing.T, end time.Duration, up map[string]time.Duration) *fakeIdP {
	f := &fakeIdP{test: t, up: up, tries: map[string][]time.Duration{}, end: end}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := strings.Split(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")[0]
		f.mu.Lock()
		f.tries[realm] = append(f.tries[realm], f.t)
		at, ok := f.up[realm]
		down := !ok || f.t < at
		status, body := http.StatusServiceUnavailable, "starting"
		if down && f.fail != nil {
			status, body = f.fail(realm, f.t)
		}
		f.mu.Unlock()
		if down {
			http.Error(w, body, status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": f.srv.URL + "/realms/" + realm, "jwks_uri": f.srv.URL + "/realms/" + realm + "/certs",
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Unix(0, 0).Add(f.t)
}

func (f *fakeIdP) sleep(_ context.Context, d time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d <= 0 {
		f.zeroWait = true
		return false // fail the test at once instead of spinning on an unchanged clock
	}
	f.waits = append(f.waits, d)
	f.t += d
	return f.t < f.end
}

// run discovers the realms "clients" (main) and, when asked, "master" (admin)
// and returns what was published last and the log, with replica jitter as in production.
func (f *fakeIdP) run(withAdmin bool) ([]Realm, string) {
	return f.runWithJitter(withAdmin, replicaJitter)
}

// runWithJitter is run with an explicit wait jitter so exact backoff tests are deterministic.
func (f *fakeIdP) runWithJitter(withAdmin bool, jitter func(time.Duration) time.Duration) ([]Realm, string) {
	cfg := &config.Config{}
	cfg.Auth.Main = config.OAuth2Realm{IssuerURI: f.srv.URL + "/realms/clients", ClientID: "ui"}
	if withAdmin {
		cfg.Auth.Admin = config.OAuth2Realm{IssuerURI: f.srv.URL + "/realms/master", ClientID: "admin"}
	}
	var last []Realm
	var logged bytes.Buffer
	discoverUntilFoundWithJitter(context.Background(), cfg, slog.New(slog.NewTextHandler(&logged, nil)),
		func(r []Realm) { last = r }, f.now, f.sleep, jitter)
	if f.zeroWait {
		f.test.Errorf("discovery asked for a wait of zero; the fake clock would not advance")
	}
	return last, logged.String()
}

func noJitter(d time.Duration) time.Duration { return d }

// A zero wait must fail the fake clock instead of leaving simulated time unchanged and spinning forever.
func TestFakeClockRefusesZeroWait(t *testing.T) {
	f := newFakeIdP(t, time.Hour, nil)
	if f.sleep(context.Background(), 0) {
		t.Error("zero wait reported success")
	}
	if !f.zeroWait {
		t.Error("zero wait was not recorded")
	}
	if got := f.now(); !got.Equal(time.Unix(0, 0)) {
		t.Errorf("zero wait moved the clock to %v", got)
	}
}

// The identity provider comes up after the API: the realm is found within
// seconds, however long the provider took inside the start window, and nothing
// is asked after that.
func TestRealmFoundSecondsAfterTheProviderAnswers(t *testing.T) {
	for _, up := range []time.Duration{0, 2 * time.Second, 20 * time.Second, 45 * time.Second, 90 * time.Second, 115 * time.Second} {
		f := newFakeIdP(t, time.Hour, map[string]time.Duration{"clients": up})
		realms, logged := f.run(false)
		if len(realms) != 1 || realms[0].Name != "main" || realms[0].Verifier == nil {
			t.Fatalf("up at %v: published %+v, want realm main with a verifier", up, realms)
		}
		tries := f.tries["clients"]
		if found := tries[len(tries)-1]; found-up > quick {
			t.Errorf("up at %v: found at %v, %v later; want at most %v", up, found, found-up, quick)
		}
		if n := strings.Count(logged, "oidc realm discovered"); n != 1 {
			t.Errorf("up at %v: %d \"discovered\" lines, want 1", up, n)
		}
		if n, want := strings.Count(logged, "discovery failed"), min(len(tries)-1, 1); n != want {
			t.Errorf("up at %v: %d failure lines for %d failed tries, want %d", up, n, len(tries)-1, want)
		}
	}
}

// The provider stays down for five minutes: no busy loop, one log line, and
// after the start window the wait is the 30 s it was before.
func TestRealmNeverFoundIsAskedSlowly(t *testing.T) {
	f := newFakeIdP(t, 5*time.Minute, nil)
	realms, logged := f.run(false)
	if len(realms) != 1 || realms[0].Verifier != nil {
		t.Fatalf("published %+v, want realm main without a verifier", realms)
	}
	// 40 tries without jitter (1, 2, 4 s, then 4 s to the end of the window, then 8, 16, 30 s);
	// the jitter only shortens a wait, by a fifth at most.
	if n := len(f.tries["clients"]); n < 40 || n > 50 {
		t.Errorf("%d tries in five minutes, want 40 to 50", n)
	}
	at := time.Duration(0)
	for i, w := range f.waits {
		if w < 800*time.Millisecond || w > slow {
			t.Errorf("wait %d at %v is %v, want 0.8 s to %v", i, at, w, slow)
		}
		if at < 110*time.Second && w > quick {
			t.Errorf("wait %d at %v is %v, want at most %v in the first two minutes", i, at, w, quick)
		}
		if at > 3*time.Minute && w < slow*4/5 {
			t.Errorf("wait %d at %v is %v, want %v to %v after the first two minutes", i, at, w, slow*4/5, slow)
		}
		at += w
	}
	if n := strings.Count(logged, "discovery failed"); n != 1 {
		t.Errorf("%d failure lines for one cause, want 1:\n%s", n, logged)
	}
}

// With replica jitter removed, the fake clock holds the exact backoff schedule: 1, 2, 4 s, then every 4 s for the
// two-minute quick window, then 8, 16 s and every 30 s after it.
func TestRealmBackoffExact(t *testing.T) {
	f := newFakeIdP(t, 5*time.Minute, nil)
	_, logged := f.runWithJitter(false, noJitter)
	if len(f.waits) != 40 || len(f.tries["clients"]) != 40 {
		t.Fatalf("got %d waits and %d tries in five minutes, want 40 each", len(f.waits), len(f.tries["clients"]))
	}
	want := []time.Duration{1 * time.Second, 2 * time.Second}
	for range 30 {
		want = append(want, 4*time.Second)
	}
	want = append(want, 8*time.Second, 16*time.Second)
	for range 6 {
		want = append(want, 30*time.Second)
	}
	if !slices.Equal(f.waits, want) {
		t.Errorf("waits = %v, want exact backoff %v", f.waits, want)
	}
	if n := strings.Count(logged, "discovery failed"); n != 1 {
		t.Errorf("%d failure lines for one unchanged error text, want 1:\n%s", n, logged)
	}
}

// A fresh install: the admin realm answers late, the customer realm is
// imported 20 s after it. A realm found starts the short waits again, the found
// realm is not asked again, and the order main, admin stays.
func TestRealmFoundRestartsTheShortWaits(t *testing.T) {
	const adminUp, clientsUp = 4 * time.Minute, 4*time.Minute + 30*time.Second + 20*time.Second
	f := newFakeIdP(t, time.Hour, map[string]time.Duration{"master": adminUp, "clients": clientsUp})
	realms, _ := f.runWithJitter(true, noJitter)
	if len(realms) != 2 || realms[0].Name != "main" || realms[1].Name != "admin" || realms[0].Verifier == nil || realms[1].Verifier == nil {
		t.Fatalf("published %+v, want main and admin, each with a verifier", realms)
	}
	adminFound := f.tries["master"][len(f.tries["master"])-1]
	if adminFound != 267*time.Second {
		t.Errorf("admin realm found at %v, want exactly 267 s under the no-jitter schedule", adminFound)
	}
	// Finding the admin realm restarts the short waits for the customer realm still missing: the waits after 267 s
	// are exactly 1, 2, 4, 4, 4, 4, 4 s, not the 30 s at the slow ceiling without the restart.
	var after []time.Duration
	at := time.Duration(0)
	for _, w := range f.waits {
		if at >= adminFound {
			after = append(after, w)
		}
		at += w
	}
	wantAfter := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second}
	if !slices.Equal(after, wantAfter) {
		t.Errorf("waits after the admin realm was found = %v, want %v", after, wantAfter)
	}
	clients := f.tries["clients"]
	if found := clients[len(clients)-1]; found != clientsUp {
		t.Errorf("customer realm found at %v, want exactly %v", found, clientsUp)
	}

	// Without the restart the next wait would stay at 30 s and this test fails deterministically: check the old
	// schedule at that point is not silently accepted by our helper either.
	if after[0] == 30*time.Second {
		t.Fatal("wait after restart did not shorten")
	}
}

// The failure log is one line per realm and change of its error text, not one per changed cause category.
func TestFailureLoggedOncePerChangedErrorText(t *testing.T) {
	f := newFakeIdP(t, time.Minute, nil)
	f.fail = func(_ string, at time.Duration) (int, string) {
		if at < 20*time.Second {
			return http.StatusServiceUnavailable, "starting"
		}
		return http.StatusInternalServerError, "different failure"
	}
	_, logged := f.runWithJitter(false, noJitter)
	if n := strings.Count(logged, "oidc issuer discovery failed"); n != 2 {
		t.Errorf("%d failure lines for two error texts over one realm, want 2:\n%s", n, logged)
	}
	for _, line := range strings.Split(strings.TrimSpace(logged), "\n") {
		if strings.Contains(line, "discovery failed") && !strings.Contains(line, "realm=main") && !strings.Contains(line, "realm=clients") {
			t.Errorf("failure line does not name the realm: %s", line)
		}
	}
}

// Missing realms are attempted together in one pass: a pass no longer waits for one silent provider before asking the
// next realm. sleep returning false keeps the test to that one pass.
func TestMissingRealmsDiscoveredTogether(t *testing.T) {
	const realms = 3
	arrivals := make(chan string, realms)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := strings.Split(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")[0]
		arrivals <- realm
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() { unblock(); srv.Close() })
	cfg := &config.Config{}
	cfg.Auth.Main = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/clients", ClientID: "ui"}
	cfg.Auth.Admin = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/master", ClientID: "admin"}
	cfg.Auth.AdminAPI = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/admin-api", ClientID: "admin-api"}
	var published []Realm
	done := make(chan struct{})
	go func() {
		defer close(done)
		discoverUntilFound(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
			func(r []Realm) { published = r }, time.Now, func(context.Context, time.Duration) bool { return false })
	}()
	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < realms {
		select {
		case realm := <-arrivals:
			seen[realm] = true
		case <-deadline:
			unblock()
			t.Fatalf("only %d of %d realms were asked together: %v; discovery is still serial", len(seen), realms, seen)
		}
	}
	unblock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not finish its pass")
	}
	if len(published) != realms {
		t.Errorf("published %d realms, want %d", len(published), realms)
	}
}

// Cancelling the parent context ends every in-flight realm request in the pass, with no later attempt.
func TestDiscoveryCancellationStopsAllRealms(t *testing.T) {
	const realms = 3
	started := make(chan string, realms)
	stopped := make(chan string, realms)
	stopServer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := strings.Split(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")[0]
		started <- realm
		select {
		case <-r.Context().Done():
			stopped <- realm
		case <-stopServer:
		}
	}))
	t.Cleanup(func() { close(stopServer); srv.Close() })
	cfg := &config.Config{}
	cfg.Auth.Main = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/clients", ClientID: "ui"}
	cfg.Auth.Admin = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/master", ClientID: "admin"}
	cfg.Auth.AdminAPI = config.OAuth2Realm{IssuerURI: srv.URL + "/realms/admin-api", ClientID: "admin-api"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		discoverUntilFound(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
			func([]Realm) {}, time.Now, sleep)
	}()
	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < realms {
		select {
		case realm := <-started:
			seen[realm] = true
		case <-deadline:
			cancel()
			t.Fatalf("only %d of %d realms were in flight together: %v", len(seen), realms, seen)
		}
	}
	cancel()
	stoppedRealms := map[string]bool{}
	for len(stoppedRealms) < realms {
		select {
		case realm := <-stopped:
			stoppedRealms[realm] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("cancellation reached %d of %d in-flight requests: %v", len(stoppedRealms), realms, stoppedRealms)
		}
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not stop after cancellation")
	}
}

// The real sleep ends with the context.
func TestSleepEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleep(ctx, time.Hour) {
		t.Error("sleep returned true on an ended context")
	}
	if !sleep(context.Background(), time.Millisecond) {
		t.Error("sleep returned false without an ended context")
	}
}
