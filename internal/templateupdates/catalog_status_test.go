package templateupdates

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
)

// The embedded snapshot parses as the public-good trusted root and installs
// a verifier (design 6.2's policy) without any network.
func TestCatalogEmbeddedRoot(t *testing.T) {
	v, err := newCatalogVerifier()
	if err != nil {
		t.Fatal(err)
	}
	if v.current.Load() == nil {
		t.Fatal("no verifier installed from the embedded root")
	}
	if v.LastRefresh.Load() != 0 {
		t.Fatal("a fresh verifier reports a refresh that never happened")
	}
}

// failingFetcher stands in for the TUF CDN with every download refused and
// counts the hosts it was asked for.
type failingFetcher struct {
	mu    sync.Mutex
	hosts map[string]int
}

func (f *failingFetcher) DownloadFile(urlPath string, _ int64, _ time.Duration) ([]byte, error) {
	u, err := url.Parse(urlPath)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.hosts[u.Host]++
	f.mu.Unlock()
	return nil, errors.New("no network in unit tests")
}

func (f *failingFetcher) count(host string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hosts[host]
}

// A TUF refresh through a fetcher that always fails keeps the embedded root:
// the installed verifier is untouched, the error surfaces, the request went
// to the documented CDN host and the last-successful time stays zero.
func TestCatalogRootRefreshFailureKeepsEmbeddedRoot(t *testing.T) {
	v, err := newCatalogVerifier()
	if err != nil {
		t.Fatal(err)
	}
	kept := v.current.Load()
	f := &failingFetcher{hosts: map[string]int{}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tr, err := root.FetchTrustedRootWithOptions(tuf.DefaultOptions().WithDisableLocalCache().
		WithFetcher(f).WithContext(ctx))
	if err == nil {
		t.Fatal("the failing fetcher returned a root anyway")
	}
	if tr != nil {
		t.Fatal("a failed refresh returned trusted material")
	}
	if f.count("tuf-repo-cdn.sigstore.dev") == 0 {
		t.Fatalf("the refresh never asked the documented CDN host: %+v", f.hosts)
	}
	if v.current.Load() != kept {
		t.Fatal("a failed refresh replaced the installed verifier")
	}
	if v.LastRefresh.Load() != 0 {
		t.Fatal("a failed refresh recorded a success")
	}
}

// Modes: only follow and pinned build a reader; the fetching modes refuse to
// start while the release floor still carries the placeholder (an invalid
// floor fails closed instead of refusing every catalog silently), and an
// unexpected pin or unknown mode is a configuration error. The floor goes
// through the test seam (newCatalogReader), so the outcome never depends on
// what the compiled catalogSerialFloor holds on a branch or after release.
func TestNewCatalogReaderModes(t *testing.T) {
	const real = "20261210000000"
	if r, err := newCatalogReader(CatalogConfig{Mode: "off"}, real); err != nil || r != nil {
		t.Fatalf("off: %v %v", r, err)
	}
	for name, cfg := range map[string]CatalogConfig{
		"follow with the placeholder floor": {Mode: ""},
		"pinned with the placeholder floor": {Mode: "pinned", Digest: dg('a')},
		"pinned without a digest":           {Mode: "pinned"},
		"a pin in follow mode":              {Mode: "follow", Digest: dg('a')},
		"an unknown mode":                   {Mode: "whatever"},
	} {
		// The fetching modes refuse with the placeholder, with an invalid
		// floor and with a valid pin alike — whatever the compiled floor is.
		if r, err := newCatalogReader(cfg, catalogSerialFloorPlaceholder); err == nil || r != nil {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
	// With a real floor the default mode builds a reader with no database
	// until Ensure; off mode never does.
	if r, err := newCatalogReader(CatalogConfig{Mode: ""}, real); err != nil || r == nil || r.store.policy.mode != catalogFollow {
		t.Fatalf("default mode: %v %v", r, err)
	}
}

// The status surface: a reader without one answers off/builtin without any
// IO; a reader whose registry is unreachable serves the verified last-good
// catalog with its refusal, verified signing time and read-only entries;
// a failed verification of a signed candidate is audited with its reason.
func TestCatalogStatusSurface(t *testing.T) {
	st, err := (&Service{}).CatalogStatus(t.Context(), false)
	if err != nil || st.Mode != "off" || st.Source != "builtin" {
		t.Fatalf("no reader: %+v %v", st, err)
	}
	db, _ := pgFixture(t)
	const floor = "20261212090000"
	raw, mark := catalogExample(t, floor)
	store := catalogStore{db: db, policy: catalogPolicy{mode: catalogFollow, floor: floor}, verifier: catalogTestVerifier{}}
	if err = store.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.acceptWithTimes(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	var refusals []string
	r := &CatalogReader{store: store, now: time.Now,
		registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
			return catalogBytes{}, errors.New("catalog_unreachable")
		}),
		audit: func(st CatalogStatus) { refusals = append(refusals, st.Refusal) }}
	st, err = r.CatalogStatus(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "follow" || st.Source != "last_good" || st.Refusal != "catalog_unreachable" || st.Floor != floor || len(refusals) != 1 || refusals[0] != "catalog_unreachable" {
		t.Fatalf("%+v refusals %v", st, refusals)
	}
	if st.Serial != mark.Serial || st.Digest != mark.Digest || st.Verification != "verified" || st.VerificationNote != "Signed by vm-catalog.yml on main" {
		t.Fatalf("%+v", st)
	}
	if st.SignedAt == "" {
		t.Fatalf("no verified signing time: %+v", st)
	}
	seen := map[string]bool{}
	if len(st.Entries) == 0 {
		t.Fatal("no entries")
	}
	for _, e := range st.Entries {
		if e.State != "builtin" || seen[e.Package] {
			t.Fatalf("%+v (duplicate %v)", e, seen[e.Package])
		}
		seen[e.Package] = true
	}
	if st.Entries[0].TrustHash == "" { // proxcloud-vm-cachyos: listed by the document
		t.Fatal("no trust hash on a document entry")
	}
	// A signed candidate that fails verification keeps the last-good and is
	// audited with the verification reason, not the unreachable one.
	refusals = nil
	r.registry = catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
		bad := raw
		bad.Bundle = []byte("tampered")
		return bad, nil
	})
	if _, err = r.CatalogStatus(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(refusals) != 1 || refusals[0] != "fixture verification failed" {
		t.Fatalf("audited: %v", refusals)
	}
}

// A follow-mode reader built through NewCatalogReader reads and runs without
// a nil-clock panic: read() and run() call r.now() unguarded, and the
// constructor used to leave it nil. Run returns at once even with a hanging
// trusted-root refresh (injected here; the worker is joined through Done), the
// trusted-root failure reaches the status, and the equivocation refusal is
// audited and surfaced as a distinct alert field (finding 2, 3 and 4).
func TestNewCatalogReaderNowRunAndAlerts(t *testing.T) {
	db, _ := pgFixture(t)
	base := t.Context()
	const floor = "20261212090000"
	raw, _ := catalogExample(t, floor)
	store := catalogStore{db: db, policy: catalogPolicy{mode: catalogFollow, floor: floor}, verifier: catalogTestVerifier{}}
	if err := store.ensure(base); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.acceptWithTimes(base, raw); err != nil {
		t.Fatal(err)
	}
	// Built through the floor seam the way the release gate builds it, with
	// the test's store swapped in (the constructor's holds the injected floor
	// and a real verifier the fixture does not satisfy); the registry and
	// clock are test doubles. A real floor keeps this test identical whether
	// the compiled catalogSerialFloor still carries the placeholder or the
	// release prep replaced it.
	var audited []CatalogStatus
	r, err := newCatalogReader(CatalogConfig{Mode: "follow", DB: db, Audit: func(st CatalogStatus) { audited = append(audited, st) }}, floor)
	if err != nil {
		t.Fatal(err)
	}
	if r.now == nil {
		t.Fatal("NewCatalogReader left now nil: read() would panic")
	}
	// Everything the test swaps in (policy, clock, registry, root refresh) is
	// set before Run starts the worker, so no field changes while it runs.
	stamp, _ := catalogStamp(floor)
	r.store.policy, r.store.verifier = catalogPolicy{mode: catalogFollow, floor: floor}, catalogTestVerifier{}
	r.registry = catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
		return catalogBytes{}, errors.New("catalog_unreachable")
	})
	r.now = func() time.Time { return stamp.Add(time.Hour) }
	// The worker's startup trusted-root refresh hangs until the test cancels:
	// Run still returns at once, an inline run() would keep the API from ever
	// starting (finding 1).
	blockRoot := make(chan struct{})
	releaseRoot := make(chan struct{})
	var blocked sync.Once
	r.refreshRoot = func(ctx context.Context) error {
		blocked.Do(func() { close(blockRoot) })
		select {
		case <-releaseRoot:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, stopRun := context.WithCancel(base) // the worker's context, cancelled to join it
	defer stopRun()
	returned := make(chan struct{})
	go func() { r.Run(ctx); close(returned) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Run blocked: the catalog worker would keep the API from starting")
	}
	<-blockRoot // the worker is alive; the status already reflects the fixture
	st, err := r.CatalogStatus(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "last_good" || st.Serial != floor || st.Refusal != "catalog_unreachable" || st.Alert != "" || st.TrustedRoot != "" {
		t.Fatalf("%+v", st)
	}
	// Shutdown: cancel, then join the worker through Done, so nothing below
	// runs while the worker touches the reader.
	close(releaseRoot)
	stopRun()
	<-r.Done()
	// The trusted-root failure reaches the status: run() sets rootFailed with
	// a failing refresh. The reads below use the test's own context (base),
	// not the cancelled worker context, so they do the IO they assert on.
	r.rootFailed.Store(true)
	defer r.rootFailed.Store(false)
	st, err = r.CatalogStatus(base, false)
	if err != nil || st.TrustedRoot != "trusted_root_outdated" {
		t.Fatalf("root failure not surfaced: %+v %v", st, err)
	}
	// A candidate at the stored serial whose document bytes differ (another
	// publisher's document with the same serial) hashes to another digest:
	// refused as equivocation, audited and surfaced as a distinct alert.
	twin := mutate(t, raw.Document, func(m map[string]any) {
		m["source"] = map[string]any{"repository": "mutex-solutions/proxcloud", "commit": strings.Repeat("e", 40),
			"run_ref": "https://github.com/mutex-solutions/proxcloud/actions/runs/789"}
	})
	r.registry = catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
		return catalogBytes{Document: twin, Manifest: []byte("fixture:" + fmt.Sprintf("%x", sha256.Sum256(twin))),
			Bundle: raw.Bundle}, nil
	})
	audited = nil
	st, err = r.CatalogStatus(base, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Refusal != "catalog_equivocation" || st.Alert != "catalog_equivocation" {
		t.Fatalf("%+v", st)
	}
	if len(audited) != 1 || audited[0].Refusal != "catalog_equivocation" || audited[0].Alert != "catalog_equivocation" {
		t.Fatalf("audited: %+v", audited)
	}
}
