package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	mu    sync.Mutex
	test  *testing.T
	t     time.Duration            // simulated time since the start
	up    map[string]time.Duration // realm -> when it starts to answer
	tries map[string][]time.Duration
	waits []time.Duration
	zero  bool          // a wait of zero was asked: the clock would not move
	end   time.Duration // sleep reports "context ended" from here on
	srv   *httptest.Server
}

func newFakeIdP(t *testing.T, end time.Duration, up map[string]time.Duration) *fakeIdP {
	f := &fakeIdP{test: t, up: up, tries: map[string][]time.Duration{}, end: end}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realm := strings.Split(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")[0]
		f.mu.Lock()
		f.tries[realm] = append(f.tries[realm], f.t)
		at, ok := f.up[realm]
		down := !ok || f.t < at
		f.mu.Unlock()
		if down {
			http.Error(w, "starting", http.StatusServiceUnavailable)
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
		f.zero = true
		return false // fail the test at once instead of spinning on an unchanged clock
	}
	f.waits = append(f.waits, d)
	f.t += d
	return f.t < f.end
}

// run discovers the realms "clients" (main) and, when asked, "master" (admin)
// and returns what was published last and the log.
func (f *fakeIdP) run(withAdmin bool) ([]Realm, string) {
	cfg := &config.Config{}
	cfg.Auth.Main = config.OAuth2Realm{IssuerURI: f.srv.URL + "/realms/clients", ClientID: "ui"}
	if withAdmin {
		cfg.Auth.Admin = config.OAuth2Realm{IssuerURI: f.srv.URL + "/realms/master", ClientID: "admin"}
	}
	var last []Realm
	var logged bytes.Buffer
	discoverUntilFound(context.Background(), cfg, slog.New(slog.NewTextHandler(&logged, nil)),
		func(r []Realm) { last = r }, f.now, f.sleep)
	if f.zero {
		f.test.Errorf("discovery asked for a wait of zero; the fake clock would not advance")
	}
	return last, logged.String()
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

// A fresh install: the admin realm answers late, the customer realm is
// imported 20 s after it. A realm found starts the short waits again, the found
// realm is not asked again, and the order main, admin stays.
func TestRealmFoundRestartsTheShortWaits(t *testing.T) {
	const adminUp, clientsUp = 4 * time.Minute, 4*time.Minute + 30*time.Second + 20*time.Second
	f := newFakeIdP(t, time.Hour, map[string]time.Duration{"master": adminUp, "clients": clientsUp})
	realms, _ := f.run(true)
	if len(realms) != 2 || realms[0].Name != "main" || realms[1].Name != "admin" || realms[0].Verifier == nil || realms[1].Verifier == nil {
		t.Fatalf("published %+v, want main and admin, each with a verifier", realms)
	}
	adminFound := f.tries["master"][len(f.tries["master"])-1]
	if adminFound-adminUp > slow {
		t.Errorf("admin realm found %v after it answered, want at most %v", adminFound-adminUp, slow)
	}
	// Finding the admin realm restarts the short waits for the customer realm still missing. Without it the next
	// wait would still be at the slow ceiling, so this holds the shortening itself rather than a lucky jitter.
	at, shortened := time.Duration(0), false
	for _, w := range f.waits {
		if at == adminFound {
			shortened = true
			if w > quick {
				t.Errorf("wait after the admin realm was found is %v, want at most %v", w, quick)
			}
		}
		at += w
	}
	if !shortened {
		t.Fatalf("no wait recorded after the admin realm was found at %v", adminFound)
	}
	clients := f.tries["clients"]
	if found := clients[len(clients)-1]; found-clientsUp > quick {
		t.Errorf("customer realm found %v after it answered, want at most %v", found-clientsUp, quick)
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
