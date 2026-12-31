package templateupdates

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// GHCR serves a repository-scoped bearer, the same manifest by tag and by
// digest, and the artifact's three blobs. No REST listing or Basic auth.
func publicRegistry(t *testing.T, entry catalogEntry, status map[string]int) Options {
	t.Helper()
	raw, sums, disk := golden(t, "cachyos")
	manifest, err := json.Marshal(artifactManifest(raw, sums, disk, false))
	if err != nil {
		t.Fatal(err)
	}
	repo := Owner + "/" + entry.Package
	paths := map[string][]byte{
		"manifests/" + entry.Images[0].Tag:     manifest,
		"manifests/" + catalogDigest(manifest): manifest,
		"blobs/" + catalogDigest(raw):          raw,
		"blobs/" + catalogDigest(sums):         sums,
		"blobs/" + catalogDigest(disk):         disk,
	}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a registry token reached blob storage")
		}
		_, _ = w.Write(paths[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	t.Cleanup(storage.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/token" {
			if auth != "" || r.URL.Query().Get("scope") != "repository:"+repo+":pull" || r.URL.Query().Get("service") != DefaultRegistry {
				t.Error("wrong anonymous token request")
			}
			if code := status["token"]; code != 0 {
				w.WriteHeader(code)
				return
			}
			fmt.Fprintf(w, `{"token":%q}`, realGHCRToken)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v2/"+repo+"/")
		body, ok := paths[path]
		if !ok {
			t.Errorf("unexpected registry request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if auth != "Bearer "+realGHCRToken {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="ghcr.io",scope="repository:`+repo+`:pull"`)
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Docker-Content-Digest", catalogDigest(body))
		switch code := status[path]; code {
		case 0:
			if strings.HasPrefix(path, "blobs/") {
				http.Redirect(w, r, storage.URL+"/"+path, http.StatusTemporaryRedirect)
				return
			}
		case 307:
			http.Redirect(w, r, "/v2/"+repo+"/manifests/"+catalogDigest(manifest), http.StatusTemporaryRedirect)
			return
		case 200: // substituted content, even though the header still names the pin
			body = append([]byte(" "), body...)
		default:
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return Options{APIBase: srv.URL, Registry: strings.TrimPrefix(srv.URL, "http://"), RegistryScheme: "http"}
}

func TestPublicVMRegistry(t *testing.T) {
	entry := lineExample(t, &catalogLineRegistry{}, "cachyos")
	img := entry.Images[0]
	for _, tc := range []struct {
		name, path string
		status     int
		want       string
	}{
		{"public", "", 0, ""},
		{"private", "token", 403, "read:packages"},
		{"rate limited", "manifests/" + img.Tag, 429, "read:packages"},
		{"tag moved", "manifests/" + img.Tag, 200, "do not match"},
		{"redirected tag", "manifests/" + img.Tag, 307, "307"},
		{"immutable digest changed", "manifests/" + img.Digest, 200, "do not match"},
		{"disk unavailable", "blobs/sha256:" + img.DiskSHA256, 404, "missing or private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRegistryClient("", publicRegistry(t, entry, map[string]int{tc.path: tc.status}))
			if _, err := c.ListVersions(t.Context(), entry.Package); !errors.Is(err, ErrNoToken) {
				t.Fatalf("unauthenticated REST listing: %v", err)
			}
			v, err := c.verifyPublicVM(t.Context(), entry, img, img.Tag)
			if tc.want == "" {
				if err != nil || v.Digest != img.Digest {
					t.Fatalf("public image: %v, %v", v, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			var rate *RateLimitError
			if tc.status == 429 && !errors.As(err, &rate) {
				t.Fatalf("lost 429: %v", err)
			}
		})
	}
}

func TestPublicVMWorkerRefusal(t *testing.T) {
	// Access can change after enqueue. Keep retrying, then say what to do.
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		r, jobs, _, receipts := runnerFixture(t)
		jobs.job.Attempts = jobs.job.MaxAttempts
		srv := httptest.NewServer(&fakeGHCR{tokenStatus: status})
		t.Cleanup(srv.Close)
		x, _ := r.Build(t.Context(), VMPayload{})
		x.Blobs = newRegistryClient("", Options{Registry: strings.TrimPrefix(srv.URL, "http://"), RegistryScheme: "http"})
		if _, err := r.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		got, _ := receipts.Load(t.Context(), testJob)
		if got.Code != "attempts_exhausted" || !strings.Contains(got.Message, "read:packages") {
			t.Fatalf("status %d: %s %q", status, got.Code, got.Message)
		}
	}
}

func TestPGImportDuringCatalogRefresh(t *testing.T) {
	ctx := t.Context()
	db, _ := pgFixture(t)
	store, _ := withdrawStore(t, db)
	initial, _ := catalogExample(t, "20261212110000")
	doc, err := store.accept(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Catalog: noCatalogFetch(store)}
	refresh := func(next catalogBytes) error {
		// Refresh during the inventory read, after currentDocument returned.
		v := &concurrentCatalogVerifier{}
		v.before = func() {
			v.before = func() {
				if _, err := store.accept(ctx, next); err != nil {
					t.Fatal(err)
				}
			}
		}
		s.Catalog.store.verifier = v
		req := cachyRequest("node1")
		_, err := s.catalogGate(ctx, req.Package, req.Digest)
		return err
	}
	unchanged, _ := catalogExample(t, "20261212120000")
	if err := refresh(unchanged); err != nil {
		t.Errorf("a new catalog with the same image stopped the import: %v", err)
	}
	withdrawn, _ := withdrawFixture(t, "20261212130000")
	requireWithdrawnRefusal(t, refresh(withdrawn))

	// Discovery that started on the initial snapshot must see the same withdrawal.
	rows, err := (catalogSelection{document: doc, store: store}).discoverVM(ctx, &catalogLineRegistry{}, PortalVersion, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Package == "proxcloud-vm-cachyos" && len(row.Skipped) > 0 && row.Skipped[0].Reason == "digest_withdrawn_upstream" {
			return
		}
	}
	t.Fatal("the refreshed inventory used stale withdrawals")
}

func TestPGPublicVM(t *testing.T) {
	ctx := t.Context()
	db, jobs := pgFixture(t)
	store, _ := withdrawStore(t, db)
	entry := lineExample(t, &catalogLineRegistry{}, "cachyos")
	img := entry.Images[0]
	accept := func(serial string, change func(map[string]any)) {
		t.Helper()
		raw, _ := catalogExample(t, serial)
		raw.Document = mutate(t, raw.Document, func(m map[string]any) {
			e := m["entries"].([]any)[0]
			m["entries"] = []any{e}
			i := e.(map[string]any)["images"].([]any)[0].(map[string]any)
			i["digest"], i["tag"], i["build_version"] = img.Digest, img.Tag, img.BuildVersion
			i["disk_sha256"], i["virtual_size_bytes"], i["manifest_sha256"] = img.DiskSHA256, img.VirtualSizeBytes, img.ManifestSHA256
			if change != nil {
				change(i)
			}
		})
		raw.Manifest = []byte(fmt.Sprintf("fixture:%x", sha256.Sum256(raw.Document)))
		if _, err := store.accept(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	status := map[string]int{}
	s := &Service{Token: func(context.Context) (string, string, error) { return "", "", nil }, Options: publicRegistry(t, entry, status),
		Jobs: jobs, DB: db, Receipts: PGReceipts{DB: db}, VMEnabled: true, Catalog: noCatalogFetch(store)}
	req := cachyRequest("node1")
	_, err := s.EnqueueVM(ctx, req, "admin")
	requireWithdrawnRefusal(t, err)
	accept("20261212110000", nil)
	d, err := s.Discover(ctx, nil, []string{"base"}, false)
	if err != nil || len(d.VM) != 1 || d.VM[0].Latest == nil || d.VM[0].Latest.Digest != img.Digest || len(d.Sandbox) != 0 {
		t.Fatalf("anonymous VM discovery: %+v, %v", d, err)
	}
	if _, _, err := s.registry(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("sandbox listing enabled without integration: %v", err)
	}
	_, err = s.EnqueueVM(ctx, req, "admin")
	for _, got := range []error{err, s.CheckPublicVM(ctx, req.Package, req.Digest, img.Tag)} {
		var le *LifecycleError
		if !errors.As(got, &le) || le.Status != 409 || le.Code != "catalog_image_missing" ||
			le.Message != "This version is not in the signed catalog; save a classic GitHub token with read:packages under Integrations to import it." {
			t.Fatalf("digest missing from catalog: %v", got)
		}
	}
	req.Digest, req.ConfirmDigest = img.Digest, img.Digest
	if err := s.CheckPublicVM(ctx, req.Package, img.Digest, img.Tag); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckPublicVM(ctx, req.Package, img.Digest, img.Tag+"-other"); !errors.Is(err, ErrRefused) {
		t.Fatalf("wrong BOM tag: %v", err)
	}
	status["manifests/"+img.Tag] = 404
	if _, err := s.EnqueueVM(ctx, req, "admin"); err == nil {
		t.Fatal("a digest without a live tag was accepted")
	}
	delete(status, "manifests/"+img.Tag)
	rec, err := s.EnqueueVM(ctx, req, "admin")
	if err != nil || rec.Payload.Tag != img.Tag || rec.Payload.Digest != img.Digest || rec.Payload.DiskDigest != "sha256:"+img.DiskSHA256 || rec.Payload.MinVCPU != 0 {
		t.Fatalf("anonymous enqueue: %+v, %v", rec, err)
	}
	client, err := s.VMClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := client.OpenBlob(ctx, req.Package, rec.Payload.DiskDigest)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if _, err := io.Copy(io.Discard, NewVerifyingReader(disk, rec.Payload.DiskDigest, rec.Payload.DiskBytes)); err != nil {
		t.Fatal(err)
	}
	req.Node = "node2"
	s.Catalog.store.policy.floor = "20261212120000"
	if d, err := s.Discover(ctx, nil, []string{"base"}, false); !errors.Is(err, ErrNotConfigured) || d != nil {
		t.Fatalf("discovery below the catalog floor: %v", err)
	}
	if _, err := s.EnqueueVM(ctx, req, "admin"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("import below the catalog floor: %v", err)
	}
	accept("20261212120000", func(i map[string]any) { i["run_ref"] = catalogRepoURL + "/actions/runs/456" })
	if _, err := s.EnqueueVM(ctx, req, "admin"); !errors.Is(err, ErrRefused) {
		t.Fatalf("stale catalog or ignored provenance mismatch: %v", err)
	}
	if _, err := s.Receipts.Block(ctx, BlockedDigest{Digest: img.Digest, Reason: "withdrawn"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueVM(ctx, req, "admin"); !errors.Is(err, ErrBlocklisted) {
		t.Fatalf("local block: %v", err)
	}
}
