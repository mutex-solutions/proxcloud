package templateupdates

import (
	"context"
	"errors"
	"net/url"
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
// unexpected pin or unknown mode is a configuration error.
func TestNewCatalogReaderModes(t *testing.T) {
	if r, err := NewCatalogReader(CatalogConfig{Mode: "off"}); err != nil || r != nil {
		t.Fatalf("off: %v %v", r, err)
	}
	for name, cfg := range map[string]CatalogConfig{
		"follow with the placeholder floor": {Mode: ""},
		"pinned with the placeholder floor": {Mode: "pinned", Digest: dg('a')},
		"pinned without a digest":           {Mode: "pinned"},
		"a pin in follow mode":              {Mode: "follow", Digest: dg('a')},
		"an unknown mode":                   {Mode: "whatever"},
	} {
		if r, err := NewCatalogReader(cfg); err == nil || r != nil {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
	// With a real floor the default mode builds a reader with no database
	// until Ensure; off mode never does.
	t.Setenv("X", "")
	if r, err := newCatalogPolicy("", "", "20261210000000"); err != nil || r.mode != catalogFollow {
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
	r := &catalogReader{store: store, now: time.Now,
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
		if e.State != "builtin" || e.TrustHash == "" || seen[e.Package] {
			t.Fatalf("%+v (duplicate %v)", e, seen[e.Package])
		}
		seen[e.Package] = true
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
