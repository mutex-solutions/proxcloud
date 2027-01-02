//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// fakeApps are places of the kind "app": what each owner runs, and what gets in the way.
type fakeApps struct {
	h *Handler

	mu      sync.Mutex
	runs    map[string]CertificateVersion
	keys    map[string]string // the key each was given last
	calls   map[string]int
	removed []string
	lost    bool   // a call changes nothing and nobody says so
	mute    bool   // a call is done, and its answer is lost
	late    bool   // a call starts the change and answers what the app ran before it
	why     string // the app is busy or off
	fail    error
	stuck   error                          // Remove fails
	during  func(owner string) (stop bool) // in the middle of a delivery, without the lock of this struct
}

func newFakeApps(h *Handler) *fakeApps {
	a := &fakeApps{h: h, runs: map[string]CertificateVersion{}, keys: map[string]string{}, calls: map[string]int{}}
	a.wire(h)
	return a
}

// wire gives the same apps to another replica of the API.
func (a *fakeApps) wire(h *Handler) {
	h.SetCertificateWriter("app", CertificateWriter{Deliver: a.deliver, Remove: a.remove})
}

func (a *fakeApps) deliver(ctx context.Context, p CertificatePlace, _ CertificateVersion) (CertificateVersion, string, error) {
	a.mu.Lock()
	a.calls[p.Owner]++
	has, lost, why, fail, during := a.runs[p.Owner], a.lost, a.why, a.fail, a.during
	a.mu.Unlock()
	if during != nil && during(p.Owner) {
		return CertificateVersion{}, "", ctx.Err()
	}
	if lost || why != "" || fail != nil {
		return has, why, fail
	}
	m, err := a.h.CertificateMaterial(ctx, p.ProjectID, p.Owner)
	if err != nil {
		return has, "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs[p.Owner], a.keys[p.Owner] = m.CertificateVersion, m.Key
	if a.late {
		return has, "", nil
	}
	if a.mute {
		return CertificateVersion{}, "", errors.New("no answer")
	}
	return m.CertificateVersion, "", nil
}

func (a *fakeApps) remove(_ context.Context, p CertificatePlace) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stuck != nil {
		return a.stuck
	}
	delete(a.runs, p.Owner)
	a.removed = append(a.removed, p.Owner)
	return nil
}

func (a *fakeApps) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *fakeApps) called(owner string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[owner]
}

func (a *fakeApps) run(owner string) CertificateVersion {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runs[owner]
}

func (x *certFixture) ensure(owner, id string, names ...string) string {
	x.t.Helper()
	got, _, err := x.h.CertificateEnsure(context.Background(), "p1", owner, CertificateAsk{CertificateID: id, Names: names})
	if err != nil {
		x.t.Fatalf("ensure %s: %v", owner, err)
	}
	return got
}

// ensureOn is ensure on another replica.
func (x *certFixture) ensureOn(h *Handler, apps *fakeApps, owner, id string, names ...string) {
	x.t.Helper()
	apps.wire(h)
	if _, _, err := h.CertificateEnsure(context.Background(), "p1", owner, CertificateAsk{CertificateID: id, Names: names}); err != nil {
		x.t.Fatal(err)
	}
}

func (x *certFixture) bound(owner string) (p CertificatePlace, found bool) {
	x.t.Helper()
	found, err := x.h.certPlaces().FindOne(context.Background(), pgdoc.M{"owner": owner}, &p)
	if err != nil {
		x.t.Fatal(err)
	}
	return p, found
}

func (x *certFixture) holds(id string) bool {
	x.t.Helper()
	found, err := x.h.lbCerts.Exists(context.Background(), pgdoc.M{"_id": id})
	if err != nil {
		x.t.Fatal(err)
	}
	return found
}

// logged is everything the portal logs from now to the end of the test.
func logged(t *testing.T) func() string {
	var mu sync.Mutex
	var b strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return b.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	return func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
}

// The loop asks a place until it was seen with the content of now, whatever became of a call, and then leaves it alone.
func TestCertificatePlaceUntilAcknowledged(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	log := logged(t)
	apps := newFakeApps(x.h)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	cert := x.upload("web", lbcerttest.New(t, key, until, "www.example.org"))
	x.ensure("app/a", cert.ID, "www.example.org")
	if p := x.place(cert.ID); p.State != lbPlaceUpdating || p.Kind != "app" || p.Ref != "a" {
		t.Fatalf("before the first pass: %+v", p)
	}
	pass := func(what string, called bool, state, reason string) {
		t.Helper()
		before := apps.called("app/a")
		x.h.DeliverCertificates(ctx)
		if n := apps.called("app/a") - before; (n == 1) != called || n > 1 {
			t.Errorf("%s: %d calls", what, n)
		}
		if p := x.place(cert.ID); p.State != state || !strings.Contains(p.Reason, reason) || strings.Contains(p.Reason, "secret detail") {
			t.Errorf("%s: %+v", what, p)
		}
	}
	apps.set(func() { apps.lost = true })
	pass("a call that is lost", true, lbPlaceUpdating, "")
	pass("and again", true, lbPlaceUpdating, "")
	apps.set(func() { apps.lost, apps.why = false, "The app is off" })
	pass("an app that is off", true, lbPlaceBehind, "The app is off")
	apps.set(func() { apps.why, apps.fail = "", errors.New("secret detail") })
	pass("an error", true, lbPlaceBehind, "tries again every minute")
	x.status(StatusDisabled)
	apps.set(func() { apps.fail = nil })
	pass("a suspended project", false, lbPlaceBehind, "not active")
	x.status(StatusEnabled)
	pass("after the resume", true, lbPlaceCurrent, "")
	pass("acknowledged", false, lbPlaceCurrent, "")
	if got := apps.run("app/a"); got != cert.version() || !strings.Contains(apps.keys["app/a"], "PRIVATE KEY") {
		t.Fatalf("the app runs %+v", got)
	}

	next := x.replace(cert.ID, lbcerttest.New(t, key, until.Add(time.Hour), "www.example.org"), 0)
	pass("new content", true, lbPlaceCurrent, "")
	if got := apps.run("app/a"); got != next.version() || got.Generation != 2 {
		t.Fatalf("the app runs %+v", got)
	}

	// The portal's database is an older one: the app runs a generation the portal has not counted to, and still gets the
	// next new content, and each one after it. This app answers what it ran before the call.
	apps.set(func() {
		apps.late, apps.runs["app/a"] = true, CertificateVersion{CertificateID: cert.ID, Generation: 5, File: "from before the restore"}
	})
	next = x.replace(cert.ID, lbcerttest.New(t, key, until.Add(2*time.Hour), "www.example.org"), 0)
	pass("new content after a restore", true, lbPlaceUpdating, "")
	if p, _ := x.bound("app/a"); p.Applied.Generation != 5 || next.Generation != 3 {
		t.Fatalf("seen there: %+v, the portal has generation %d", p.Applied, next.Generation)
	}
	pass("seen with it", true, lbPlaceCurrent, "")
	pass("and left alone", false, lbPlaceCurrent, "")
	if got := apps.run("app/a"); got != next.version() {
		t.Fatalf("the app runs %+v", got)
	}
	apps.set(func() { apps.late = false })

	// A certificate without content is delivered to nobody.
	wait := x.pending("waits", lbCertIssuing)
	if _, err := x.h.lbCerts.SetByID(ctx, wait, pgdoc.M{"acme": lbCertACME{Names: []string{"new.example.org"}}}, nil); err != nil {
		t.Fatal(err)
	}
	x.ensure("app/b", wait, "new.example.org")
	x.h.DeliverCertificates(ctx)
	if p := x.place(wait); apps.called("app/b") != 0 || p.State != lbPlaceWaiting {
		t.Errorf("a waiting certificate: %d calls, %+v", apps.called("app/b"), p)
	}
	if _, err := x.h.CertificateMaterial(ctx, "p1", "app/b"); !errors.Is(err, ErrCertificateWaits) {
		t.Errorf("its content: %v", err)
	}

	// A writer's words may quote what the place was given: neither the log nor the answer repeats them.
	apps.set(func() { apps.stuck = fmt.Errorf("secret detail: %w", context.DeadlineExceeded) })
	if err := x.h.CertificateRelease(ctx, "p1", "app/a"); err == nil || strings.Contains(err.Error(), "secret detail") {
		t.Errorf("a removal that failed: %v", err)
	}
	x.h.DeliverCertificates(ctx)
	if l := log(); strings.Contains(l, "secret detail") || !strings.Contains(l, "the writer failed") || !strings.Contains(l, "taken away: timeout") {
		t.Errorf("the log: %s", l)
	}
}

// An owner that gets another certificate starts anew: nothing that was seen of the one before counts, not after a change back
// and not when a writer that began before the change ends after it.
func TestCertificatePlaceBoundAnew(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	a, b := x.upload("a", lbcerttest.New(t, key, until, "www.example.org")), x.upload("b", lbcerttest.New(t, key, until.Add(time.Hour), "www.example.org"))
	bind := func(c *lbCertificate) { t.Helper(); x.ensure("app/a", c.ID, "www.example.org") }
	bind(a)
	x.h.DeliverCertificates(ctx)
	bind(b)
	if p, _ := x.bound("app/a"); p.Applied != (CertificateVersion{}) || p.LastSeenAt != nil || p.TriedAt != nil || p.Revision != 1 {
		t.Errorf("bound to another one: %+v", p)
	}
	apps.set(func() { apps.mute = true })
	x.h.DeliverCertificates(ctx)
	if apps.run("app/a") != b.version() {
		t.Fatal("the app did not take b")
	}
	apps.set(func() { apps.mute = false })
	x.ensureOn(x.handler(), apps, "app/a", a.ID, "www.example.org")
	if p := x.place(a.ID); p.State == lbPlaceCurrent {
		t.Errorf("a is not in place, b is: %+v", p)
	}
	x.h.DeliverCertificates(ctx)
	if apps.run("app/a") != a.version() || x.place(a.ID).State != lbPlaceCurrent {
		t.Errorf("after the change back the app runs %+v", apps.run("app/a"))
	}

	// b and a again while a writer is at work with a: what it says of a is of before both.
	if _, err := x.h.certPlaces().SetFields(ctx, pgdoc.M{"owner": "app/a"}, nil, []string{"applied"}); err != nil {
		t.Fatal(err)
	}
	apps.during = func(string) bool { bind(b); bind(a); return false }
	x.h.DeliverCertificates(ctx)
	apps.during = nil
	if p, _ := x.bound("app/a"); p.Applied != (CertificateVersion{}) || p.Revision != 4 {
		t.Errorf("a writer of before the change recorded %+v", p)
	}
	x.h.DeliverCertificates(ctx)
	if p := x.place(a.ID); p.State != lbPlaceCurrent {
		t.Errorf("the next pass: %+v", p)
	}
}

// A release inside a transaction could be rolled back after the place was cleared, so it is refused before it does anything.
func TestCertificateReleaseNeedsItsOwnTransaction(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	cert := x.upload("web", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	x.ensure("app/a", cert.ID, "www.example.org")
	x.h.DeliverCertificates(ctx)
	if err := x.db.WithTx(ctx, func(ctx context.Context) error {
		if err := x.h.CertificateRelease(ctx, "p1", "app/a"); !errors.Is(err, pgdoc.ErrInheritedTransaction) {
			t.Errorf("released inside a transaction: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if p, found := x.bound("app/a"); !found || p.DeletingAt != nil || apps.run("app/a") != cert.version() {
		t.Errorf("the place: %+v, the app runs %+v", p, apps.run("app/a"))
	}
}

// The names an owner's own certificate is asked for: no fewer than the others that use it need, and what has no content for a
// place's names yet is not given to it.
func TestCertificateNamesOfPlaces(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	const a, b, c = "a.example.org", "b.example.org", "c.example.org"
	refused := func(what, owner, word string, ask CertificateAsk) {
		t.Helper()
		if _, err := x.h.CertificateCheck(ctx, "p1", owner, ask); err == nil || !strings.Contains(err.Error(), word) {
			t.Errorf("check, %s: %v", what, err)
		}
		if _, _, err := x.h.CertificateEnsure(ctx, "p1", owner, ask); err == nil || !strings.Contains(err.Error(), word) {
			t.Errorf("ensure, %s: %v", what, err)
		}
	}
	made := x.ensure("app/a", "", a, b)
	x.ensure("app/b", made, b)
	refused("a name another place needs", "app/a", "app b", CertificateAsk{Names: []string{a}})
	x.ensure("app/a", "", b, c)
	x.ensure("app/a", "", a, b)

	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	if _, _, _, err := x.h.lbCertNewContent(ctx, "p1", made, "", "", 0); err == nil {
		t.Error("an empty upload was taken")
	}
	theirs := lbcerttest.New(t, key, until, a, b)
	if _, _, _, err := x.h.lbCertNewContent(ctx, "p1", made, theirs.Chain, theirs.Key, 0); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "app a") {
		t.Errorf("a customer's files under the certificate of an app: %v", err)
	}
	first := x.issue(made, theirs)
	x.h.DeliverCertificates(ctx)
	if apps.run("app/a") != first.version() || apps.run("app/b") != first.version() {
		t.Fatal("not delivered")
	}
	if err := x.h.CertificateRelease(ctx, "p1", "app/b"); err != nil {
		t.Fatal(err)
	}
	// Another name, which the content of now does not have: it stays in place, and is not given out as the one for c.
	x.ensure("app/a", "", c)
	if _, err := x.h.CertificateMaterial(ctx, "p1", "app/a"); !errors.Is(err, ErrCertificateWaits) {
		t.Errorf("content without the name: %v", err)
	}
	if p := x.place(made); p.State != lbPlaceWaiting || !strings.Contains(p.Reason, c) {
		t.Errorf("the place: %+v", p)
	}
	if _, err := x.h.certPlaces().SetFields(ctx, pgdoc.M{"owner": "app/a"}, nil, []string{"applied"}); err != nil {
		t.Fatal(err)
	}
	calls := apps.called("app/a")
	x.h.DeliverCertificates(ctx)
	if apps.called("app/a") != calls || apps.run("app/a") != first.version() {
		t.Errorf("%d calls with content that lacks the name", apps.called("app/a")-calls)
	}
	refused("a name that goes with the next content", "app/b", a, CertificateAsk{CertificateID: made, Names: []string{a}})
	x.ensure("app/b", made, c)
	next := x.issue(made, lbcerttest.New(t, key, until, c))
	x.h.DeliverCertificates(ctx)
	if apps.run("app/a") != next.version() || apps.run("app/b") != next.version() {
		t.Errorf("after the new content: %+v, %+v", apps.run("app/a"), apps.run("app/b"))
	}
}

// An upload and a certificate the portal makes at the same moment count each other.
func TestCertificateLimitAgainstUpload(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	newFakeApps(x.h)
	for i := range lbMaxProjectCerts - 1 {
		x.pending(fmt.Sprintf("p%d", i), lbCertIssuing)
	}
	other, content := x.handler(), lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org")
	uploaded := make(chan error, 1)
	if err := x.h.lbCertsLocked(ctx, "p1", func(ctx context.Context) error {
		if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/a", CertificateAsk{Names: []string{"a.example.org"}}); err != nil {
			return err
		}
		go func() {
			_, _, err := other.lbCertStore(context.Background(), "p1", "sub", "web", content.Chain, content.Key)
			uploaded <- err
		}()
		select {
		case err := <-uploaded:
			t.Errorf("the upload did not wait: %v", err)
			uploaded <- err
		case <-time.After(time.Second):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-uploaded; statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "custom domain") { // not listed, and counted
		t.Errorf("the upload: %v", err)
	}
	if n, err := x.h.lbCerts.Count(ctx, pgdoc.M{}); err != nil || n != lbMaxProjectCerts {
		t.Errorf("%d certificates, %v", n, err)
	}
}

// A place that hangs, and one whose writer panics, hold up no other, and a second pass at the same time leaves alone what
// the first is at.
func TestCertificatePlacesSideBySide(t *testing.T) {
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	cert := x.upload("web", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	for i := range 12 {
		x.ensure(fmt.Sprintf("app/%d", i), cert.ID, "www.example.org")
	}
	hang, let := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(let) })
	defer letGo() // a failed test must not leave the pass waiting
	var first atomic.Bool
	apps.during = func(owner string) bool {
		if owner == "app/3" {
			panic("a writer's fault")
		}
		if owner == "app/0" && first.CompareAndSwap(false, true) {
			close(hang)
			<-let
		}
		return false
	}
	done := make(chan struct{})
	go func() { x.h.DeliverCertificates(t.Context()); close(done) }()
	<-hang
	other := x.handler()
	apps.wire(other)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n := 0
		for i := range 12 {
			if apps.run(fmt.Sprintf("app/%d", i)) == cert.version() {
				n++
			}
		}
		if n == 10 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d of 10 places have it while one hangs", n)
		}
	}
	other.DeliverCertificates(t.Context())
	if n := apps.called("app/0"); n != 1 {
		t.Errorf("%d writers at one place", n)
	}
	letGo()
	<-done
	if apps.run("app/0") != cert.version() {
		t.Error("the one that hung did not get it")
	}

	// As many as are tried at once hang at every pass: one that was not tried yet comes before them.
	apps.set(func() { clear(apps.runs) })
	if _, err := x.h.certPlaces().SetFields(t.Context(), pgdoc.M{}, nil, []string{"applied"}); err != nil {
		t.Fatal(err)
	}
	x.ensure("app/new", cert.ID, "www.example.org")
	let = make(chan struct{})
	apps.set(func() {
		apps.during = func(owner string) bool {
			if owner != "app/new" {
				<-let
			}
			return false
		}
	})
	done = make(chan struct{})
	go func() { x.h.DeliverCertificates(t.Context()); close(done) }()
	for end := time.Now().Add(10 * time.Second); apps.run("app/new") != cert.version() && !t.Failed(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Error("those that hang hold up a new place")
		}
	}
	close(let)
	<-done
}

// Whoever releases a place waits for the write that is at work, and no write that was queued comes after it.
func TestCertificateReleaseAgainstQueuedWrite(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	cert := x.upload("web", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	x.ensure("app/a", cert.ID, "www.example.org")
	p, _ := x.bound("app/a")

	at, let := make(chan struct{}), make(chan struct{})
	reached, letGo := sync.OnceFunc(func() { close(at) }), sync.OnceFunc(func() { close(let) })
	defer letGo() // a failed test must not leave the write waiting
	apps.during = func(string) bool { reached(); <-let; return false }
	written := make(chan error, 1)
	go func() { written <- x.h.certPlacePass(ctx, p.ID, 0) }()
	<-at
	released := make(chan error, 1)
	other := x.handler()
	apps.wire(other)
	go func() { released <- other.CertificateRelease(ctx, "p1", "app/a") }()
	select {
	case err := <-released:
		t.Fatalf("the release did not wait for the write: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	// The binding is over from the moment the release was asked for: the write at work gets no key any more.
	if _, err := x.h.CertificateMaterial(ctx, "p1", "app/a"); statusOf(err) != http.StatusNotFound {
		t.Errorf("content for a place that is released: %v", err)
	}
	if err := x.h.lbCertsLocked(ctx, "p1", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	apps.set(func() { apps.during = nil })
	letGo()
	<-written
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	calls := apps.called("app/a")
	if err := x.h.certPlacePass(ctx, p.ID, 0); err != nil || apps.called("app/a") != calls { // a write that was queued before
		t.Errorf("a queued write after the release: %d more calls, %v", apps.called("app/a")-calls, err)
	}
	if _, found := x.bound("app/a"); found || apps.run("app/a") != (CertificateVersion{}) || !x.holds(cert.ID) {
		t.Errorf("after the release: bound %v, runs %+v, certificate there %v", found, apps.run("app/a"), x.holds(cert.ID))
	}

	// The same as a race: the release wins or waits, and nothing is there afterwards.
	for i := range 50 {
		x.ensure("app/a", cert.ID, "www.example.org")
		var both sync.WaitGroup
		both.Go(func() { x.h.DeliverCertificates(ctx) })
		both.Go(func() {
			time.Sleep(time.Duration(i%10) * 2 * time.Millisecond)
			if err := other.CertificateRelease(ctx, "p1", "app/a"); err != nil {
				t.Error(err)
			}
		})
		both.Wait()
		if _, found := x.bound("app/a"); found || apps.run("app/a") != (CertificateVersion{}) {
			t.Fatalf("round %d: bound %v, runs %+v", i, found, apps.run("app/a"))
		}
	}

	// What cannot be taken away now is not forgotten: the loop goes on with it, and the owner is not bound anew meanwhile.
	x.ensure("app/a", cert.ID, "www.example.org")
	x.h.DeliverCertificates(ctx)
	apps.set(func() { apps.stuck = errors.New("away") })
	if err := x.h.CertificateRelease(ctx, "p1", "app/a"); err == nil {
		t.Error("a release that left something said nothing")
	}
	x.h.DeliverCertificates(ctx)
	if v := x.place(cert.ID); v.State != lbPlaceBehind || !strings.Contains(v.Reason, "taken away") || apps.run("app/a") == (CertificateVersion{}) {
		t.Errorf("a removal that failed: %+v", v)
	}
	for _, ask := range []CertificateAsk{{CertificateID: cert.ID, Names: []string{"www.example.org"}}, {Names: []string{"www.example.org"}}} {
		if _, err := x.h.CertificateCheck(ctx, "p1", "app/a", ask); statusOf(err) != http.StatusConflict {
			t.Errorf("the check while it is taken away: %v", err)
		}
		if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/a", ask); statusOf(err) != http.StatusConflict {
			t.Errorf("bound anew while it is taken away: %v", err)
		}
	}
	if _, err := x.h.lbCertRemove(ctx, "p1", cert.ID); statusOf(err) != http.StatusConflict {
		t.Errorf("the certificate was deleted meanwhile: %v", err)
	}
	apps.set(func() { apps.stuck = nil })
	x.h.DeliverCertificates(ctx)
	if _, found := x.bound("app/a"); found {
		t.Error("the loop did not finish the removal")
	}
	if err := x.h.CertificateRelease(ctx, "p1", "app/a"); err != nil {
		t.Errorf("released once more: %v", err)
	}
	if _, err := x.h.lbCertRemove(ctx, "p1", cert.ID); err != nil {
		t.Errorf("delete of a certificate nothing uses: %v", err)
	}
}

// The same owner and ask have the same certificate, one that does not fit is refused, and only a certificate that was made
// for an owner goes with its last use.
func TestCertificateEnsureAndRelease(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	newFakeApps(x.h)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	own := x.upload("own", lbcerttest.New(t, key, until, "*.example.org"))
	stored := func() (n int64) {
		n, err := x.h.lbCerts.Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	release := func(owner string) {
		t.Helper()
		if err := x.h.CertificateRelease(ctx, "p1", owner); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		what, project, owner string
		ask                  CertificateAsk
		want                 int
	}{
		{"a name it does not cover", "p1", "app/a", CertificateAsk{CertificateID: own.ID, Names: []string{"a.example.org", "example.com"}}, http.StatusBadRequest},
		{"no name", "p1", "app/a", CertificateAsk{CertificateID: own.ID}, http.StatusBadRequest},
		{"a certificate that is not there", "p1", "app/a", CertificateAsk{CertificateID: "nope", Names: []string{"a.example.org"}}, http.StatusBadRequest},
		{"an unknown kind of key", "p1", "app/a", CertificateAsk{Names: []string{"a.example.org"}, KeyType: "dsa"}, http.StatusBadRequest},
		{"a project that is not there", "p2", "app/a", CertificateAsk{CertificateID: own.ID, Names: []string{"a.example.org"}}, http.StatusNotFound},
		{"a kind nobody writes to", "p1", "printer/a", CertificateAsk{CertificateID: own.ID, Names: []string{"a.example.org"}}, 0},
		{"no owner", "p1", "app/", CertificateAsk{CertificateID: own.ID, Names: []string{"a.example.org"}}, 0},
	} {
		if _, err := x.h.CertificateCheck(ctx, c.project, c.owner, c.ask); err == nil || statusOf(err) != c.want {
			t.Errorf("check, %s: %v", c.what, err)
		}
		if _, _, err := x.h.CertificateEnsure(ctx, c.project, c.owner, c.ask); err == nil || statusOf(err) != c.want {
			t.Errorf("ensure, %s: %v", c.what, err)
		}
	}
	x.status(StatusDisabled)
	if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/a", CertificateAsk{Names: []string{"a.example.org"}}); err == nil {
		t.Error("a suspended project got a certificate")
	}
	x.status(StatusEnabled)
	if _, err := x.h.CertificateCheck(ctx, "p1", "app/a", CertificateAsk{Names: []string{"a.example.org"}}); err != nil {
		t.Error(err)
	}
	if _, found := x.bound("app/a"); found || stored() != 1 {
		t.Fatalf("a refused ask or a check wrote something: %d certificates", stored())
	}

	// One that is there already is kept at the release, one that was made for the owner is not.
	x.ensure("app/a", own.ID, "a.example.org")
	release("app/a")
	if !x.holds(own.ID) {
		t.Fatal("a release took a certificate it did not make")
	}
	made := x.ensure("app/a", "", "A.example.org.", "b.example.org")
	var row lbCertificate
	if _, err := x.h.lbCerts.Get(ctx, made, &row); err != nil || !row.waits() || row.Source != certSourceACME || !pve.LBNameOK(row.Name) ||
		strings.Join(row.ACME.Names, " ") != "a.example.org b.example.org" || row.ACME.Authority != acme.LetsEncrypt.ID || row.ACME.KeyType != acme.KeyECDSA {
		t.Fatalf("made %+v %v", row, err)
	}
	if again := x.ensure("app/a", "", "b.example.org", "a.example.org"); again != made {
		t.Error("the same ask made another certificate")
	}
	if again := x.ensure("app/a", "", "c.example.org"); again != made {
		t.Error("other names made another certificate")
	}
	if _, err := x.h.lbCerts.Get(ctx, made, &row); err != nil || strings.Join(row.ACME.Names, " ") != "c.example.org" {
		t.Errorf("other names: %+v %v", row.ACME, err)
	}
	if other := x.ensure("app/b", "", "c.example.org"); other == made {
		t.Error("two owners share a certificate nobody asked them to share")
	}
	release("app/b")

	// Its owner takes another one: what was made for it is of no use any more. The other way round makes a new one.
	if x.ensure("app/a", own.ID, "a.example.org"); x.holds(made) || !x.holds(own.ID) || stored() != 1 {
		t.Errorf("after a change to a certificate of the project: made one there %v, %d certificates", x.holds(made), stored())
	}
	made = x.ensure("app/a", "", "a.example.org")

	// Another place uses it as well: it stays until that one goes too.
	x.ensure("app/b", made, "a.example.org")
	release("app/a")
	if !x.holds(made) {
		t.Fatal("a certificate that is in use was deleted")
	}
	if own := x.ensure("app/b", "", "a.example.org"); own == made || x.holds(made) {
		t.Error("an owner took over a certificate that was made for another")
	}
	release("app/b")
	if stored() != 1 {
		t.Errorf("%d certificates left, want the uploaded one", stored())
	}
	// A listener is a use as well.
	made = x.ensure("app/a", "", "a.example.org")
	lb := x.balancer("abc", "203.0.113.10")
	if err := x.save(lb, tlsListener(443, made)); err != nil {
		t.Fatal(err)
	}
	if release("app/a"); !x.holds(made) {
		t.Error("a certificate a listener names was deleted")
	}
	if x.h.DeliverCertificates(ctx); !x.holds(made) {
		t.Error("the loop deleted a certificate a listener names")
	}
	// The listener was its last use.
	if err := x.save(lb, map[string]any{"port": 80, "protocol": "http", "pool": "web"}); err != nil {
		t.Fatal(err)
	}
	if x.h.DeliverCertificates(ctx); x.holds(made) || !x.holds(own.ID) {
		t.Errorf("without its last listener: the one that was made there %v, the uploaded one %v", x.holds(made), x.holds(own.ID))
	}

	// New content has to be valid for the names a place is served under, whatever the request accepts.
	x.ensure("app/a", own.ID, "a.example.org")
	lossy := lbcerttest.New(t, key, until.Add(time.Hour), "example.com")
	if _, _, _, err := x.h.lbCertNewContent(ctx, "p1", own.ID, lossy.Chain, lossy.Key, 1); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "app a") {
		t.Errorf("content without a name in use: %v", err)
	}
	release("app/a")
	if _, _, _, err := x.h.lbCertNewContent(ctx, "p1", own.ID, lossy.Chain, lossy.Key, 1); err != nil {
		t.Errorf("the same after the release: %v", err)
	}

	// A project holds so many, however they come.
	for i := stored(); i < lbMaxProjectCerts; i++ {
		x.pending(fmt.Sprintf("p%d", i), lbCertIssuing)
	}
	if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/z", CertificateAsk{Names: []string{"z.example.org"}}); statusOf(err) != http.StatusConflict {
		t.Errorf("one more than a project holds: %v", err)
	}
}

// What the user has to do or wait for is an item and no error, before anything is written and after.
func TestCertificateItems(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	newFakeApps(x.h)
	jobs := durablejobs.New(x.db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	e := &acme.Engine{DB: x.db, Jobs: jobs, Authorities: []acme.Authority{acme.LetsEncrypt}, Site: func(context.Context) (acme.Site, error) {
		return acme.Site{Zones: []string{"apps.example.net"}}, nil
	}}
	if err := e.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	x.h.SetCertificateOrders(e)
	ask := CertificateAsk{Names: []string{"shop.apps.example.net"}}
	if items, err := x.h.CertificateCheck(ctx, "p1", "app/a", ask); err != nil || len(items) != 0 {
		t.Fatalf("nothing in the way: %+v %v", items, err)
	}
	now := time.Now().UTC()
	for i := range 5 { // what a project gets in 7 days for names of the platform
		if _, err := x.db.C("certificateOrder").InsertOne(ctx, acme.Order{ID: fmt.Sprintf("o%d", i), CertificateID: "made", Owner: "p1", Authority: acme.LetsEncrypt.ID,
			Names: []string{fmt.Sprintf("n%d.apps.example.net", i)}, Domains: []string{"example.net"}, Try: 1, CreatedAt: now, StartedAt: &now, FinalizingAt: &now, EndedAt: &now, Result: acme.Issued}); err != nil {
			t.Fatal(err)
		}
	}
	items, err := x.h.CertificateCheck(ctx, "p1", "app/a", ask)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Message, "7 days") || !strings.Contains(items[0].Message, "expected on "+now.AddDate(0, 0, 7).Format("2 January 2006")) {
		t.Fatalf("the weekly limit: %+v %v", items, err)
	}
	if _, found := x.bound("app/a"); found {
		t.Error("a check bound something")
	}
	id, items, err := x.h.CertificateEnsure(ctx, "p1", "app/a", ask)
	if err != nil || id == "" || len(items) != 1 {
		t.Fatalf("ensure under the limit: %q %+v %v", id, items, err)
	}
	// An open order says it itself, with the lines to add.
	o, err := e.Start(ctx, acme.Ask{CertificateID: id, Owner: "p1", Authority: acme.LetsEncrypt.ID, Names: ask.Names})
	if err != nil {
		t.Fatal(err)
	}
	line := `example.net CAA 0 issue "letsencrypt.org"`
	if _, err := x.db.C("certificateOrder").SetByID(ctx, o.ID, pgdoc.M{"reason": "caa", "message": "Add the record", "records": []string{line}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, items, err = x.h.CertificateEnsure(ctx, "p1", "app/a", ask); err != nil || len(items) != 1 || len(items[0].Values) != 1 || items[0].Values[0].Value != line {
		t.Fatalf("an open order: %+v %v", items, err)
	}
}

// The loop brings load balancers their certificates of now, also when the portal stopped before it could, and touches no
// balancer that has them: not one from before generations, not one whose appliance is down, and none of a suspended project.
func TestCertificateLoopAndBalancers(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	cert := x.upload("web", lbcerttest.New(t, key, until, "www.example.org"))
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, cert.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	pass := func() { x.h.DeliverCertificates(ctx) } // it ends with the last of what it began
	var asked atomic.Int32
	count := func(string, string) { asked.Add(1) }
	x.before.Store(&count)
	quiet := func(what string) {
		t.Helper()
		asked.Store(0)
		x.h.certTried = nil
		pass()
		if n := asked.Load(); n != 0 {
			t.Errorf("%s: %d requests to Proxmox", what, n)
		}
	}
	quiet("nothing changed")
	// The rows as the release before wrote them, with an appliance that is off.
	if _, err := x.h.lbCerts.SetByID(ctx, cert.ID, nil, []string{"generation", "updatedAt", "status"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.Pool.Exec(ctx, `UPDATE "cloudResource" SET doc = doc #- '{data,loadbalancer,appliances,0,certGenerations}' #- '{data,loadbalancer,appliances,1,certGenerations}'`); err != nil {
		t.Fatal(err)
	}
	x.f.set("301", func(g *lbGuest) { g.stopped = true })
	quiet("a site that was updated")
	x.f.set("301", func(g *lbGuest) { g.stopped = false })

	// New content is stored and the portal stops. The next one's loop brings it, with one reload for each appliance.
	reloads := x.reloads()
	next := x.replace(cert.ID, lbcerttest.New(t, key, until.Add(time.Hour), "www.example.org"), 0)
	x.h = x.handler()
	pass()
	if !x.serves("301", next) || !x.serves("302", next) || x.reloads() != reloads+2 {
		t.Fatalf("after the loop: %d reloads", x.reloads()-reloads)
	}
	quiet("delivered")
	x.f.set("301", func(g *lbGuest) { g.stopped = true })
	quiet("an appliance that is down with the certificate of now")
	x.f.set("301", func(g *lbGuest) { g.stopped = false })

	// A suspended project: neither a push nor a start. After the resume it gets the new one.
	x.status(StatusDisabled)
	last := x.replace(cert.ID, lbcerttest.New(t, key, until.Add(2*time.Hour), "www.example.org"), 0)
	quiet("a suspended project")
	x.status(StatusEnabled)

	// One that does not take it is asked again after five minutes, not every minute.
	x.f.set("301", func(g *lbGuest) { g.upgrading = true })
	x.h.certTried = nil
	asked.Store(0)
	pass()
	if x.row("abc").HeldSince == "" {
		t.Fatal("no try")
	}
	x.f.set("301", func(g *lbGuest) { g.upgrading = false })
	asked.Store(0)
	pass()
	if n := asked.Load(); n != 0 {
		t.Errorf("tried again at once: %d requests", n)
	}
	x.h.certTried["lb-abc"] = time.Now().Add(-certBalancerEvery)
	pass()
	if !x.serves("301", last) || !x.serves("302", last) {
		t.Error("an appliance does not serve the content of now")
	}

	// The standby takes new content and the holder cannot. By the next try the standby is off: the pass starts it and brings the
	// holder up to date, so nothing is behind any more. The platform looks at the VM it started again by itself.
	every, tries := lbRetryEvery, lbRetryTries
	lbRetryEvery, lbRetryTries = 100*time.Millisecond, 100
	defer func() { lbRetryEvery, lbRetryTries = every, tries }()
	again := func() bool { _, running := x.h.lbRetries.Load("lb-abc"); return running }
	last = x.replace(cert.ID, lbcerttest.New(t, key, until.Add(3*time.Hour), "www.example.org"), 0)
	x.f.set("302", func(g *lbGuest) { g.upgrading = true })
	x.h.certTried = nil
	if pass(); !x.serves("301", last) || x.serves("302", last) || again() {
		t.Fatalf("the holder is busy: %+v, tried again before five minutes are over: %v", x.row("abc").Appliances, again())
	}
	x.f.set("302", func(g *lbGuest) { g.upgrading = false })
	x.f.set("301", func(g *lbGuest) { g.stopped, g.agentDown = true, true })
	x.h.certTried = nil
	if pass(); !x.serves("302", last) || x.row("abc").Appliances[0].Reason != lbReasonStarting {
		t.Fatalf("the standby was off: %+v", x.row("abc").Appliances)
	}
	x.f.set("301", func(g *lbGuest) { g.agentDown = false })
	for end := time.Now().Add(20 * time.Second); x.row("abc").Status != lbStatusActive || again(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after the start of the standby: %s %q, tried again: %v", x.row("abc").Status, x.row("abc").StatusMessage, again())
		}
	}
	quiet("in order again")

	// Every appliance takes the certificate, and the standby cannot restart keepalived for an update now: nothing is behind, so
	// this loop does not come again. The platform looks at the standby by itself, as the status message says.
	if x.f.guests["301"].box == nil {
		t.Skip("the guest state script requires a POSIX shell")
	}
	lbStaleKeepalived(x.f, "301")
	x.f.set("301", func(g *lbGuest) { g.keepsOld = true })
	last = x.replace(cert.ID, lbcerttest.New(t, key, until.Add(4*time.Hour), "www.example.org"), 0)
	x.h.certTried = nil
	if pass(); !x.serves("301", last) || !x.serves("302", last) || !again() || !strings.Contains(x.row("abc").StatusMessage, lbRetrySays()) {
		t.Fatalf("an update that waits on the standby: tried again: %v, %q", again(), x.row("abc").StatusMessage)
	}
	x.f.set("301", func(g *lbGuest) { g.keepsOld = false })
	for end := time.Now().Add(20 * time.Second); x.row("abc").StatusMessage != "" || again(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after the package work: %q, tried again: %v", x.row("abc").StatusMessage, again())
		}
	}

	// The standby has the certificate and an update that waits, and stops answering while the holder catches up. Nothing is
	// behind after that pass, so only the platform's own look finds the standby when it is back.
	last = x.replace(cert.ID, lbcerttest.New(t, key, until.Add(5*time.Hour), "www.example.org"), 0)
	x.f.set("302", func(g *lbGuest) { g.upgrading = true })
	x.h.certTried = nil
	if pass(); !x.serves("301", last) || x.serves("302", last) || again() {
		t.Fatalf("the holder is busy again: %+v, tried again before five minutes are over: %v", x.row("abc").Appliances, again())
	}
	x.f.set("302", func(g *lbGuest) { g.upgrading = false })
	lbStaleKeepalived(x.f, "301")
	refreshes := x.f.count("301 refresh standby")
	x.f.during = map[string]func(){"302": func() { x.f.set("301", func(g *lbGuest) { g.agentDown = true }) }}
	x.h.certTried = nil
	if pass(); !x.serves("302", last) || x.row("abc").Converged || x.f.count("301 refresh standby") != refreshes || !again() {
		t.Fatalf("the standby went silent: %+v, tried again: %v", x.row("abc").Appliances, again())
	}
	x.f.set("301", func(g *lbGuest) { g.agentDown = false })
	for end := time.Now().Add(20 * time.Second); !x.row("abc").Converged || again(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("after the standby is back: %+v, tried again: %v", x.row("abc").Appliances, again())
		}
	}
	if x.f.count("301 refresh standby") != refreshes+1 || x.row("abc").StatusMessage != "" {
		t.Fatalf("the update of the standby: %d restarts, %q", x.f.count("301 refresh standby")-refreshes, x.row("abc").StatusMessage)
	}
}

// A pass that finds a balancer behind and then waits for its lock asks again once it has it: another replica may have brought
// the certificate meanwhile. The pass ends after that, and at once when the portal stops.
func TestCertificateLoopWaitsForABalancer(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	cert := x.upload("web", lbcerttest.New(t, key, until, "www.example.org"))
	if err := x.save(x.balancer("abc", "203.0.113.10"), tlsListener(443, cert.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	doc := func() (d string) {
		t.Helper()
		if err := x.db.Pool.QueryRow(ctx, `SELECT doc::text FROM "cloudResource"`).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	put := func(d string) {
		t.Helper()
		if _, err := x.db.Pool.Exec(ctx, `UPDATE "cloudResource" SET doc = $1::text::jsonb`, d); err != nil {
			t.Fatal(err)
		}
	}
	behind := doc()
	x.replace(cert.ID, lbcerttest.New(t, key, until.Add(time.Hour), "www.example.org"), 0)
	x.apply(lbStatusActive)
	current := doc()

	put(behind) // the other replica is at it: the appliances have the new content, and the row says so only at its end
	other := x.handler()
	_, release, ok, err := other.lbLock(ctx, "lb-abc", 0)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer release()
	var asked atomic.Int32
	count := func(string, string) { asked.Add(1) }
	x.before.Store(&count)
	begin := func(ctx context.Context) chan struct{} {
		done := make(chan struct{})
		x.h.certTried = nil
		go func() { x.h.DeliverCertificates(ctx); close(done) }()
		time.Sleep(500 * time.Millisecond)
		select {
		case <-done:
			t.Error("the pass did not wait for what it began")
		default:
		}
		return done
	}
	run, stop := context.WithCancel(ctx)
	done := begin(run)
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pass goes on after the portal stopped")
	}

	done = begin(ctx)
	put(current)
	x.f.set("301", func(g *lbGuest) { g.stopped = true })
	release()
	<-done
	x.f.set("301", func(g *lbGuest) {
		if n := asked.Load(); n != 0 || !g.stopped {
			t.Errorf("a balancer that is current by now: %d requests to Proxmox, its standby is off: %v", n, g.stopped)
		}
	})
}

// A project is not DELETED while a certificate of it is still in place somewhere, for a day at most, and nothing is bound
// behind the teardown.
func TestCertificatePlacesTeardown(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	apps := newFakeApps(x.h)
	made := x.ensure("app/a", "", "a.example.org")
	cert := x.upload("web", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	x.ensure("app/b", cert.ID, "www.example.org")
	x.h.DeliverCertificates(ctx)
	x.status(StatusDeleteInProgress)
	if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/c", CertificateAsk{CertificateID: cert.ID, Names: []string{"www.example.org"}}); !errors.Is(err, ErrProjectDeleting) {
		t.Errorf("bound in a project that is being deleted: %v", err)
	}
	status := func() string {
		t.Helper()
		p, err := x.h.svc.GetProjectByID(ctx, "p1")
		if err != nil {
			t.Fatal(err)
		}
		return p.Status
	}
	apps.set(func() { apps.stuck = errors.New("away") })
	for range 2 {
		if err := x.h.TeardownProject(ctx, "p1"); err == nil || !strings.Contains(err.Error(), "certificates") || status() != StatusDeleteInProgress {
			t.Fatalf("with a place that cannot be cleared: %v, the project is %s", err, status())
		}
	}
	if !x.holds(made) || !x.holds(cert.ID) || apps.run("app/b") == (CertificateVersion{}) {
		t.Error("a pass that failed removed something")
	}
	x.h.DeliverCertificates(ctx)
	if n := apps.called("app/b"); n != 1 {
		t.Errorf("%d deliveries to a place that is taken away", n-1)
	}
	apps.set(func() { apps.stuck = nil })
	if err := x.h.TeardownProject(ctx, "p1"); err != nil || status() != StatusDeleted {
		t.Fatalf("the next pass: %v, the project is %s", err, status())
	}
	if n, err := x.h.certPlaces().Count(ctx, pgdoc.M{}); err != nil || n != 0 || len(apps.removed) != 2 || x.holds(made) || x.holds(cert.ID) {
		t.Errorf("left: %d places (%v), %d cleared, certificates %v %v", n, err, len(apps.removed), x.holds(made), x.holds(cert.ID))
	}

	// One that cannot be cleared for a day is given up.
	x.status(StatusEnabled)
	cert = x.upload("web", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	x.ensure("app/b", cert.ID, "www.example.org")
	x.status(StatusDeleteInProgress)
	apps.set(func() { apps.stuck = errors.New("away") })
	if err := x.h.teardownCertPlaces(ctx, "p1"); err == nil {
		t.Fatal("given up at once")
	}
	if _, err := x.h.certPlaces().SetFields(ctx, pgdoc.M{"owner": "app/b"}, pgdoc.M{"deletingAt": time.Now().Add(-25 * time.Hour).UTC()}, nil); err != nil {
		t.Fatal(err)
	}
	if err := x.h.teardownCertPlaces(ctx, "p1"); err != nil {
		t.Fatalf("after a day: %v", err)
	}
	if _, found := x.bound("app/b"); found {
		t.Error("the row stays")
	}
}
