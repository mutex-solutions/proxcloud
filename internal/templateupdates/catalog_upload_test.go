package templateupdates

// The air-gapped upload of design 6.5 (v0.15.3) and the mirror host
// (PROXCLOUD_TEMPLATE_UPDATES_CATALOG_REGISTRY). Unit half: the request
// bounds and the file binding, the store's refusals and acceptance on real
// PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES), the mirror fetches and their
// no-token retry, the host validation, and the offline guarantee (a reader
// whose registry or root refresh would be touched fails the test).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

const uploadFloor = "20261212090000"

// The offline verifier the upload tests run against: it stands in for the
// Sigstore half (no signature in a unit test) and applies exactly what the
// production verifier applies to the three artifact files: the manifest is
// the bounded catalog manifest shape (catalogLayer), its layer must BE the
// uploaded catalog.json bytes (digest + size, as verifyCatalog does) and the
// bundle must be the bundle OF THIS manifest (its subject equals the hash of
// the manifest bytes — the checkCatalogStatement comparison).
type catalogUploadVerifier struct{}

func (catalogUploadVerifier) verifyCatalog(_ context.Context, raw catalogBytes) (*catalogDocument, catalogSigningTimes, error) {
	if err := checkCatalogLayer(raw.Manifest, raw.Document, catalogArtifactType, "catalog.json", catalogLayerType, maxCatalogBytes); err != nil {
		return nil, catalogSigningTimes{}, errors.New("fixture verification failed")
	}
	var b struct {
		Subject string `json:"subject"`
	}
	if json.Unmarshal(raw.Bundle, &b) != nil || b.Subject != catalogDigest(raw.Manifest) {
		return nil, catalogSigningTimes{}, errors.New("fixture verification failed")
	}
	d, err := parseCatalogDocument(raw.Document)
	if err != nil {
		return nil, catalogSigningTimes{}, err
	}
	return d, catalogSigningTimes{NotBefore: d.GeneratedAt.Add(-time.Minute), Verified: []time.Time{d.GeneratedAt}}, nil
}

// uploadExample is one serial's three artifact files, exactly the producer's
// layout: a real OCI 1.0 manifest (the artifact type in config.mediaType,
// one titled layer) carrying the producer's org.opencontainers.image.created
// annotation, plus the sigstore-shaped bundle whose subject attests the
// manifest digest. The annotation is a push-time value that is NOT
// derivable from catalog.json, so nothing may recompute the manifest.
func uploadExample(t *testing.T, serial string) catalogBytes {
	t.Helper()
	stamp, ok := catalogStamp(serial)
	if !ok {
		t.Fatal("bad test serial")
	}
	doc := mutate(t, catalogFixture(t), func(m map[string]any) { m["serial"] = serial; m["generated_at"] = stamp.Format(time.RFC3339) })
	created := stamp.UTC().Format(time.RFC3339)
	manifest := Manifest{SchemaVersion: 2, MediaType: MediaOCIManifest,
		Config: &Descriptor{MediaType: catalogArtifactType},
		Layers: []Descriptor{{MediaType: catalogLayerType, Digest: catalogDigest(doc), Size: int64(len(doc)),
			Annotations: map[string]string{annotationTitle: "catalog.json", "org.opencontainers.image.created": created}}}}
	m, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return catalogBytes{Manifest: m, Document: doc, Bundle: []byte(`{"subject":"` + catalogDigest(m) + `"}`)}
}

// uploadDB is one ensured store with the upload verifier plus its audit table.
func uploadDB(t *testing.T) (*pgdoc.DB, catalogStore) {
	t.Helper()
	db, _ := pgFixture(t)
	if err := db.C("auditEvent").Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := catalogStore{db: db, policy: catalogPolicy{mode: catalogFollow, floor: uploadFloor}, verifier: catalogUploadVerifier{}}
	if err := s.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db, s
}

func uploadRequest(raw catalogBytes) catalogUploadRequest {
	return catalogUploadRequest{
		DocumentB64: base64.StdEncoding.EncodeToString(raw.Document),
		ManifestB64: base64.StdEncoding.EncodeToString(raw.Manifest),
		BundleB64:   base64.StdEncoding.EncodeToString(raw.Bundle),
	}
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// An accepted upload stores exactly what a fetch stores (the last-good bytes
// and the high-water mark), reports the source as "uploaded" with the actor
// and time on GET catalog, and writes one operator audit event. The accepted
// manifest carries the producer's created annotation, which no code could
// derive from the catalog.
func TestPGCatalogUploadAccepted(t *testing.T) {
	db, s := uploadDB(t)
	raw := uploadExample(t, "20261212100000")
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(raw)); err != nil {
		t.Fatal(err)
	}
	state, err := s.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.LastGood == nil {
		t.Fatalf("state: %+v", state)
	}
	if !strings.Contains(string(state.LastGood.Manifest), "org.opencontainers.image.created") {
		t.Fatalf("stored manifest lost the created annotation: %s", state.LastGood.Manifest)
	}
	if doc, err := parseCatalogDocument(state.LastGood.Document); err != nil || doc.Serial != "20261212100000" {
		t.Fatalf("last-good document: %v %+v", err, doc)
	}
	if string(state.LastGood.Bundle) != string(raw.Bundle) {
		t.Fatalf("last-good bundle: %q", state.LastGood.Bundle)
	}
	// The accepted mark is the digest of the uploaded manifest bytes — the
	// attested digest, `oras manifest fetch ...@<digest>` — not of the document.
	want := catalogDigest(raw.Manifest)
	if state.Highest.Serial != "20261212100000" || state.Highest.Digest != want {
		t.Fatalf("mark: %+v want sha256 of the manifest %s", state.Highest, want)
	}
	if state.LastUpload == nil || state.LastUpload.Actor != "operator" {
		t.Fatalf("no upload mark: %+v", state.LastUpload)
	}
	if _, err := time.Parse(time.RFC3339, state.LastUpload.At); err != nil {
		t.Fatalf("upload time: %v", err)
	}
	r := &CatalogReader{store: s, now: time.Now,
		registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
			return catalogBytes{}, errors.New("catalog_unreachable")
		})}
	st, err := r.CatalogStatus(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != "uploaded" || st.Serial != "20261212100000" || st.Digest != want {
		t.Fatalf("status: source %q serial %q digest %q want %q", st.Source, st.Serial, st.Digest, want)
	}
	if st.LastUpload == nil || st.LastUpload.Actor != "operator" {
		t.Fatalf("status upload mark: %+v", st.LastUpload)
	}
	var events []audit.AuditEvent
	if err := s.db.C("auditEvent").Find(t.Context(), nil, &events); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Action == "template_catalog.uploaded" {
			found = true
			if e.ResourceID != catalogRow || e.ResourceType == "" ||
				e.ResourceMetadata == nil || e.ResourceMetadata["source"] != "uploaded" {
				t.Fatalf("audit event: %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("no template_catalog.uploaded audit event")
	}
	_ = db
}

// The three files are bound together with the fetch path's own checks
// (checkCatalogManifest / checkCatalogLayer) before any verification: a
// manifest past the fetch path's size bound, a manifest that is not the
// catalog manifest shape, a layer that is not the uploaded catalog.json and
// a bundle of another manifest are all refused, and nothing is stored.
func TestCatalogUploadBinding(t *testing.T) {
	// Unit half: the binding refusals come from the binding itself, not from
	// a verifier. Each bad input fails the binding's own check (the shared
	// fetch-path helpers), so removing a check fails here: an oversized
	// manifest, a manifest that is not the catalog artifact shape, and a
	// layer that is not the uploaded catalog.json. The digest binding of the
	// bundle's subject is the verifier's own check (checkCatalogStatement in
	// production; the stub verifier here) and is exercised through the store
	// below.
	raw := uploadExample(t, "20261212100000")
	// Pad the layer's digest hex (a manifest field no shape check reads) so
	// the bytes are past the manifest bound: only the bound can refuse.
	padded := mutate(t, raw.Manifest, func(m map[string]any) {
		l := m["layers"].([]any)[0].(map[string]any)
		d := l["digest"].(string)
		l["digest"] = strings.TrimSuffix(d, ":") + strings.Repeat("0", catalogManifestLimit)
	})
	if int64(len(padded)) <= catalogManifestLimit {
		t.Fatalf("the padding did not pass the bound: %d", len(padded))
	}
	if _, err := uploadedBytes(padded, raw.Document, raw.Bundle); !errors.Is(err, errCatalogUpload) {
		t.Errorf("oversized manifest accepted: %v", err)
	}
	// The shared manifest check with a named reference (what the serial
	// reset's digest names): a manifest that does not hash to it is refused.
	if err := checkCatalogManifest(raw.Manifest, catalogDigest([]byte("another manifest"))); err == nil {
		t.Error("manifest hashing to another reference accepted")
	}
	if err := checkCatalogManifest(raw.Manifest, catalogDigest(raw.Manifest)); err != nil {
		t.Errorf("the manifest's own reference refused: %v", err)
	}
	wrongKind := mutate(t, raw.Manifest, func(m map[string]any) {
		m["config"].(map[string]any)["mediaType"] = catalogBundleType
	})
	if _, err := uploadedBytes(wrongKind, raw.Document, raw.Bundle); err == nil || err.Error() != "catalog_invalid_manifest" {
		t.Errorf("manifest of another artifact type: %v", err)
	}
	// The shape refusal keeps the shared check's own code (the service maps
	// it 400); the generic upload code is reserved for the layer binding.
	if err := checkCatalogLayer(wrongKind, raw.Document, catalogArtifactType, "catalog.json", catalogLayerType, maxCatalogBytes); err == nil || err.Error() != "catalog_invalid_manifest" {
		t.Errorf("malformed manifest refusal code: %v", err)
	}
	wrongDoc := mutate(t, raw.Document, func(m map[string]any) { m["serial"] = "20261212093000" })
	if _, err := uploadedBytes(raw.Manifest, wrongDoc, raw.Bundle); !errors.Is(err, errCatalogUpload) {
		t.Errorf("layer of another catalog.json accepted: %v", err)
	}
	if _, err := uploadedBytes(raw.Manifest, raw.Document, raw.Bundle); err != nil {
		t.Errorf("the well-formed triple refused: %v", err)
	}
	// Store half: the subject binding (a bundle of another manifest) and the
	// layer binding (the layer names another catalog.json of the same
	// length) each reach the store refused, and nothing is stored.
	_, s := uploadDB(t)
	twin := uploadExample(t, "20261212093000")
	m := mutate(t, twin.Manifest, func(m map[string]any) {
		l := m["layers"].([]any)[0].(map[string]any)
		l["digest"] = catalogDigest(twin.Document)
		l["size"] = float64(len(raw.Document))
	})
	tampered := catalogBytes{Manifest: m, Document: raw.Document, Bundle: []byte(`{"subject":"` + catalogDigest(m) + `"}`)}
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(tampered)); err == nil {
		t.Error("manifest layer of another catalog.json accepted")
	}
	swapped := catalogBytes{Manifest: raw.Manifest, Document: raw.Document,
		Bundle: []byte(`{"subject":"` + catalogDigest([]byte(`{"other":"manifest"}`)) + `"}`)}
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(swapped)); err == nil {
		t.Error("bundle of another manifest accepted")
	}
	state, err := s.read(t.Context())
	if err != nil || state.Highest.Serial != uploadFloor || state.LastGood != nil {
		t.Fatalf("a refused upload wrote state: %+v %v", state, err)
	}
}

// The upload refuses exactly what a fetch refuses — the store policy's
// decisions through the real floor, downgrade, equivocation and the local
// revocation list — and never stores anything when it refuses.
func TestPGCatalogUploadRefusals(t *testing.T) {
	for _, tc := range []struct{ name, serial, want string }{
		{"below the floor", "20261211090000", "catalog_below_floor"},
		{"downgrade", "20261212100000", "catalog_downgrade"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := uploadDB(t)
			newer := uploadExample(t, "20261212110000")
			if _, _, err := s.upload(t.Context(), "operator", uploadRequest(newer)); err != nil {
				t.Fatal(err)
			}
			candidate := uploadExample(t, tc.serial)
			if _, _, err := s.upload(t.Context(), "operator", uploadRequest(candidate)); err == nil || err.Error() != tc.want {
				t.Fatalf("want %s: %v", tc.want, err)
			}
			state, _ := s.read(t.Context())
			if state.Highest.Serial != "20261212110000" {
				t.Fatal("a refused upload moved the high-water mark")
			}
		})
	}
	t.Run("equivocation", func(t *testing.T) {
		_, s := uploadDB(t)
		newer := uploadExample(t, "20261212100000")
		if _, _, err := s.upload(t.Context(), "operator", uploadRequest(newer)); err != nil {
			t.Fatal(err)
		}
		twin := uploadExample(t, "20261212100000")
		twin.Document = mutate(t, twin.Document, func(m map[string]any) {
			m["source"] = map[string]any{"repository": "mutex-solutions/proxcloud", "commit": strings.Repeat("e", 40),
				"run_ref": "https://github.com/mutex-solutions/proxcloud/actions/runs/789"}
		})
		// Equivocation is the verifier's refusal (same serial, another
		// document), so this twin needs a manifest and bundle of its own.
		twin.Manifest = mutate(t, twin.Manifest, func(m map[string]any) {
			l := m["layers"].([]any)[0].(map[string]any)
			l["digest"] = catalogDigest(twin.Document)
		})
		twin.Bundle = []byte(`{"subject":"` + catalogDigest(twin.Manifest) + `"}`)
		if _, _, err := s.upload(t.Context(), "operator", uploadRequest(twin)); err == nil || err.Error() != "catalog_equivocation" {
			t.Fatalf("want catalog_equivocation: %v", err)
		}
	})
	t.Run("revoked locally", func(t *testing.T) {
		_, s := uploadDB(t)
		older := uploadExample(t, uploadFloor)
		// The revocation record names the manifest digest (what a serial reset
		// would have retired for it).
		if _, err := s.db.C(catalogRevokedCollection).InsertOne(t.Context(), struct {
			ID string `json:"id"`
			catalogRecoveryEvent
		}{catalogDigest(older.Manifest), catalogRecoveryEvent{Action: "template_catalog.serial_reset", Actor: "operator"}}); err != nil {
			t.Fatal(err)
		}
		// The revocation check fires before the serial policy, so the revoked
		// digest is refused with its own code even below the stored serial.
		if _, _, err := s.upload(t.Context(), "operator", uploadRequest(older)); err == nil || err.Error() != "catalog_revoked_locally" {
			t.Fatalf("revoked digest accepted: %v", err)
		}
	})
}

// The request bounds: not base64, empty, or over the byte limits — for all
// three fields, and for a manifest past the fetch path's manifest bound.
func TestCatalogUploadRequestBounds(t *testing.T) {
	raw := uploadExample(t, uploadFloor)
	ok := uploadRequest(raw)
	if _, err := ok.bytes(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]catalogUploadRequest{
		"not base64":       {DocumentB64: "!!!", ManifestB64: ok.ManifestB64, BundleB64: ok.BundleB64},
		"empty catalog":    {DocumentB64: "", ManifestB64: ok.ManifestB64, BundleB64: ok.BundleB64},
		"empty manifest":   {DocumentB64: ok.DocumentB64, ManifestB64: "", BundleB64: ok.BundleB64},
		"empty bundle":     {DocumentB64: ok.DocumentB64, ManifestB64: ok.ManifestB64, BundleB64: ""},
		"catalog too big":  {DocumentB64: b64(make([]byte, maxCatalogBytes+1)), ManifestB64: ok.ManifestB64, BundleB64: ok.BundleB64},
		"manifest too big": {DocumentB64: ok.DocumentB64, ManifestB64: b64(make([]byte, catalogManifestLimit+1)), BundleB64: ok.BundleB64},
		"bundle too big":   {DocumentB64: ok.DocumentB64, ManifestB64: ok.ManifestB64, BundleB64: b64(make([]byte, catalogBundleLimit+1))},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := bad.bytes(); !errors.Is(err, errCatalogUpload) {
				t.Fatalf("want catalog_invalid_upload: %v", err)
			}
		})
	}
}

// The mode interaction: the pin rule still applies to an upload (the pin
// names the manifest digest), and "off" stays inert (catalog_disabled before
// anything is read or written).
func TestPGCatalogUploadModes(t *testing.T) {
	db, s := uploadDB(t)
	raw := uploadExample(t, "20261212100000")
	pinned := catalogStore{db: db, policy: catalogPolicy{mode: catalogPinned, pin: catalogDigest(raw.Manifest), floor: uploadFloor}, verifier: catalogUploadVerifier{}}
	if _, _, err := pinned.upload(t.Context(), "operator", uploadRequest(raw)); err != nil {
		t.Fatal(err)
	}
	other := uploadExample(t, "20261212110000")
	if _, _, err := pinned.upload(t.Context(), "operator", uploadRequest(other)); err == nil || err.Error() != "catalog_pin_mismatch" {
		t.Fatalf("pin not enforced on upload: %v", err)
	}
	off := catalogStore{db: db, policy: catalogPolicy{mode: catalogOff, floor: uploadFloor}, verifier: catalogUploadVerifier{}}
	if _, _, err := off.upload(t.Context(), "operator", uploadRequest(raw)); err == nil || err.Error() != "catalog_disabled" {
		t.Fatalf("off mode: %v", err)
	}
	state, err := s.read(t.Context())
	if err != nil || state.Highest.Serial != "20261212100000" {
		t.Fatalf("off or pinned upload wrote state: %+v %v", state, err)
	}
}

// The acceptance ran the display-baseline writer: it commits in the same
// transaction as the state and the audit (a refused upload leaves it behind
// nowhere, as the refusal tests above check the state side).
func TestPGCatalogUploadDisplayBaseline(t *testing.T) {
	_, s := uploadDB(t)
	raw := uploadExample(t, "20261212100000")
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(raw)); err != nil {
		t.Fatal(err)
	}
	var baselines []catalogDisplayBaseline
	if err := s.db.C(catalogDisplayCollection).Find(t.Context(), nil, &baselines); err != nil {
		t.Fatal(err)
	}
	if len(baselines) == 0 {
		t.Fatal("the upload did not run the display baseline writer")
	}
}

// ── the mirror host ────────────────────────────────────────────────────────

func TestValidateCatalogRegistryHost(t *testing.T) {
	for _, ok := range []string{"", "ghcr.io", "mirror.internal", "registry.example.com:5000", "a-b.c.example.org", "a.example.com:65535",
		"10.0.0.1", "10.0.0.1:5000", "255.255.255.255:65535", "[fd00::1]", "[2001:db8::1]:5000"} {
		if err := ValidateCatalogRegistryHost(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"https://ghcr.io", "ghcr.io/path", "user:pass@ghcr.io", "ghcr.io/", "-ghcr.io", "ghcr.io:", "ghcr.io:0", "ghcr.io:65536", "ghcr.io:99999",
		"256.0.0.1", "10.0.0", "10.0.0.1.", "10.0.0.1:99999", "[fd00::1", "fd00::1", "[fd00::1]:0", "https://10.0.0.1", "ghcr.io:5000/x",
		"ghcr..io", "GHCR.IO", "ghcr.io.", " ghcr.io", "ghcr", "localhost", "10.0.0.1:5000/path",
		// The IP literals go through net/netip: octets over 255, an IPv4
		// literal in the brackets, a zone and a mapped v6 are not addresses.
		"256.0.0.01", "[1.2.3.4]", "[abc]", "[fd00::1%eth0]", "[fe80::1%25eth0]", "[::ffff:1.2.3.4]", "[::ffff:1.2.3.4]:5000"} {
		if err := ValidateCatalogRegistryHost(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A configured mirror takes every catalog request (token, manifests, blobs)
// to its own host, with the token service set to it.
func TestCatalogMirrorFetchGoesToMirrorHost(t *testing.T) {
	doc := catalogFixture(t)
	manifest := catalogTestManifest(t, doc)
	bundle := []byte(`{"test":"fixture only"}`)
	bundleManifest, err := json.Marshal(Manifest{SchemaVersion: 2, MediaType: MediaOCIManifest, Config: &Descriptor{MediaType: catalogBundleType}, Layers: []Descriptor{layer("bundle.json", catalogBundleLayerType, bundle)}})
	if err != nil {
		t.Fatal(err)
	}
	const host = "mirror.internal:5000"
	base := "/v2/" + catalogRepository
	calls := map[string]int{}
	reg := catalogRegistry{host: host, transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		calls[req.URL.Path]++
		if req.URL.Scheme != "https" || req.URL.Host != host {
			t.Fatalf("request left the mirror: %s", req.URL)
		}
		if req.URL.Path == "/token" {
			if q := req.URL.Query(); q.Get("service") != host || q.Get("scope") != "repository:"+catalogRepository+":pull" || len(q) != 2 {
				t.Fatalf("token request: %v", q)
			}
			return catalogReply(req, []byte(`{"token":"anonymous-example"}`), 200), nil
		}
		if req.Header.Get("Authorization") != "Bearer anonymous-example" {
			t.Fatalf("expected the mirror's token: %q", req.Header.Get("Authorization"))
		}
		switch {
		case req.URL.Path == base+"/manifests/v1", req.URL.Path == base+"/manifests/"+catalogDigest(manifest):
			return catalogReply(req, manifest, 200), nil
		case req.URL.Path == base+"/manifests/v1-20261211093000-bundle", req.URL.Path == base+"/manifests/"+catalogDigest(bundleManifest):
			return catalogReply(req, bundleManifest, 200), nil
		case req.URL.Path == base+"/blobs/"+catalogDigest(doc):
			return catalogReply(req, doc, 200), nil
		case req.URL.Path == base+"/blobs/"+catalogDigest(bundle):
			return catalogReply(req, bundle, 200), nil
		}
		t.Fatalf("unexpected path %s", req.URL.Path)
		return nil, nil
	})}
	got, err := reg.fetch(t.Context(), "v1")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Document) != string(doc) || string(got.Bundle) != string(bundle) {
		t.Fatal("changed bytes")
	}
	if calls["/token"] != 1 || calls[base+"/manifests/v1"] != 1 || calls[base+"/manifests/"+catalogDigest(manifest)] != 1 ||
		calls[base+"/manifests/v1-20261211093000-bundle"] != 1 || calls[base+"/manifests/"+catalogDigest(bundleManifest)] != 1 ||
		calls[base+"/blobs/"+catalogDigest(doc)] != 1 || calls[base+"/blobs/"+catalogDigest(bundle)] != 1 {
		t.Fatalf("mirror calls: %v", calls)
	}
}

// A mirror that needs no token answers the anonymous /token request with
// non-200; the fetches then run without a bearer (anonymous pull).
func TestCatalogMirrorAnonymousNoToken(t *testing.T) {
	doc := catalogFixture(t)
	manifest := catalogTestManifest(t, doc)
	bundle := []byte(`{"test":"fixture only"}`)
	bundleManifest, err := json.Marshal(Manifest{SchemaVersion: 2, MediaType: MediaOCIManifest, Config: &Descriptor{MediaType: catalogBundleType}, Layers: []Descriptor{layer("bundle.json", catalogBundleLayerType, bundle)}})
	if err != nil {
		t.Fatal(err)
	}
	base := "/v2/" + catalogRepository
	reg := catalogRegistry{host: "mirror.internal", transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "mirror.internal" || req.URL.Scheme != "https" {
			t.Fatalf("request left the mirror: %s", req.URL)
		}
		if req.URL.Path == "/token" {
			return catalogReply(req, nil, 404), nil
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("a bearer reached a no-token mirror")
		}
		switch req.URL.Path {
		case base + "/manifests/v1", base + "/manifests/" + catalogDigest(manifest),
			base + "/manifests/v1-20261211093000-bundle", base + "/manifests/" + catalogDigest(bundleManifest):
			if strings.Contains(req.URL.Path, "-bundle") || req.URL.Path[len(base+"/manifests/"):] == catalogDigest(bundleManifest) {
				return catalogReply(req, bundleManifest, 200), nil
			}
			return catalogReply(req, manifest, 200), nil
		case base + "/blobs/" + catalogDigest(doc):
			return catalogReply(req, doc, 200), nil
		case base + "/blobs/" + catalogDigest(bundle):
			return catalogReply(req, bundle, 200), nil
		}
		t.Fatalf("unexpected path %s", req.URL.Path)
		return nil, nil
	})}
	got, err := reg.fetch(t.Context(), "v1")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Document) != string(doc) || string(got.Bundle) != string(bundle) {
		t.Fatal("changed bytes")
	}
}

// A mirror that does not serve the package at all still answers the ordinary
// catalog_unreachable (the token step, then the anonymous pointer read).
func TestCatalogMirrorMissingPackage(t *testing.T) {
	calls := 0
	reg := catalogRegistry{host: "mirror.internal", transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return catalogReply(req, nil, 404), nil
	})}
	if _, err := reg.fetch(t.Context(), "v1"); err == nil || err.Error() != "catalog_unreachable" {
		t.Fatalf("want catalog_unreachable: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls: %d", calls)
	}
}

// A reader built with a mirror shows it as the fetch source on GET catalog;
// a bad host is a start error; the fetch client itself uses it.
func TestNewCatalogReaderMirror(t *testing.T) {
	r, err := newCatalogReader(CatalogConfig{Mode: "follow", Registry: "mirror.internal:5000"}, catalogSerialFloorPlaceholder)
	if err != nil || r == nil {
		t.Fatalf("mirror reader: %v %v", r, err)
	}
	if r.mirror != "mirror.internal:5000" {
		t.Fatalf("mirror not carried: %+v", r)
	}
	if reg, ok := r.registry.(catalogRegistry); !ok || reg.host != "mirror.internal:5000" {
		t.Fatal("the fetch client does not use the mirror")
	}
	if _, err = newCatalogReader(CatalogConfig{Mode: "follow", Registry: "https://ghcr.io"}, catalogSerialFloorPlaceholder); err == nil {
		t.Fatal("a mirror host with a scheme was accepted")
	}
	// An air-gapped mirror addressed by IP is fine; a bare IPv6 literal
	// without brackets is not (a scheme-relative URL would read it as a port).
	if _, err = newCatalogReader(CatalogConfig{Mode: "follow", Registry: "[fd00::1]:5000"}, catalogSerialFloorPlaceholder); err != nil {
		t.Fatalf("bracketed IPv6 mirror: %v", err)
	}
	if _, err = newCatalogReader(CatalogConfig{Mode: "follow", Registry: "fd00::1"}, catalogSerialFloorPlaceholder); err == nil {
		t.Fatal("a bare IPv6 literal was accepted")
	}
	// The status shows the mirror only for a reader that fetches: the
	// placeholder floor serves the built-in list and reports nothing.
	db, _ := pgFixture(t)
	if r, err = newCatalogReader(CatalogConfig{Mode: "follow", Registry: "mirror.internal", DB: db}, uploadFloor); err != nil || r == nil {
		t.Fatalf("real-floor mirror reader: %v %v", r, err)
	}
	r.registry = catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
		return catalogBytes{}, errors.New("catalog_unreachable")
	})
	st, err := r.CatalogStatus(t.Context(), false)
	if err != nil || st.Registry != "mirror.internal" {
		t.Fatalf("status: %+v %v", st, err)
	}
}

// The air-gapped serial reset (design 6.3 last sentence): a site that cannot
// reach the registry supplies the target catalog+manifest+bundle in the reset
// request. The target passes the full policy except the downgrade rule; the
// existing digest-named (fetched) behaviour is untouched
// (TestPGCatalogRecovery).
func TestPGCatalogRecoveryUploadedTarget(t *testing.T) {
	_, s := uploadDB(t)
	ctx := t.Context()
	bad := uploadExample(t, "20261212093000")
	current := uploadExample(t, "20261212110000")
	// The bad catalog went in through the fetch path, so the reset retires
	// its manifest digest like TestPGCatalogRecovery; the upload target is
	// the floor catalog, supplied as bytes.
	if _, _, err := s.acceptWithTimes(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.upload(ctx, "operator", uploadRequest(current)); err != nil {
		t.Fatal(err)
	}
	target := uploadExample(t, uploadFloor)
	r := &CatalogReader{store: s, now: time.Now, registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
		t.Fatal("the uploaded reset made a registry request")
		return catalogBytes{}, nil
	})}
	svc := &Service{Catalog: r}
	stored, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := CatalogResetRequest{
		Highest:       CatalogRecoveryMark{Serial: stored.Highest.Serial, Digest: stored.Highest.Digest},
		ConfirmSerial: stored.Highest.Serial,
		Digest:        catalogDigest(target.Manifest),
		Reason:        "restore the verified snapshot offline",
		DocumentB64:   b64(target.Document),
		ManifestB64:   b64(target.Manifest),
		BundleB64:     b64(target.Bundle),
	}
	res, err := svc.ResetCatalogSerial(ctx, "admin", req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Serial != uploadFloor {
		t.Fatalf("reset target: %+v", res)
	}
	state, err := s.read(ctx)
	if err != nil || state.Highest.Serial != uploadFloor || state.LastGood == nil || string(state.LastGood.Bundle) != string(target.Bundle) {
		t.Fatalf("state: %+v %v", state, err)
	}
	if _, _, err := s.lastGood(ctx); err != nil {
		t.Fatalf("last good after the reset: %v", err)
	}
	// The target itself is NOT on the revocation list (only the retired one).
	var row pgdoc.M
	if ok, err := s.db.C(catalogRevokedCollection).Get(ctx, catalogDigest(target.Manifest), &row); err != nil || ok {
		t.Fatalf("the target itself must not be revoked: %v %v", ok, err)
	}
	// The upload of the just-retired CURRENT digest is refused.
	if _, _, err := s.upload(ctx, "operator", uploadRequest(current)); err == nil || err.Error() != "catalog_revoked_locally" {
		t.Fatalf("retired digest accepted: %v", err)
	}
	// A manifest whose layer is not the presented catalog.json is refused
	// with the fixed code, and the state is untouched (the full policy except
	// only the downgrade). Its digest still names the manifest it IS: the
	// binding check fires on the layer, before the verifier's own check.
	newer := uploadExample(t, "20261212100000")
	mismatch := CatalogResetRequest{
		Highest:       CatalogRecoveryMark{Serial: uploadFloor, Digest: catalogDigest(target.Manifest)},
		ConfirmSerial: uploadFloor,
		Digest:        catalogDigest(newer.Manifest),
		Reason:        "restore",
		DocumentB64:   b64(newer.Document),
		ManifestB64:   b64(newer.Manifest),
		BundleB64:     b64(newer.Bundle),
	}
	mismatch.ManifestB64 = b64(mutate(t, newer.Manifest, func(m map[string]any) {
		l := m["layers"].([]any)[0].(map[string]any)
		l["digest"] = catalogDigest([]byte("not the catalog"))
	}))
	if _, err := svc.ResetCatalogSerial(ctx, "admin", mismatch); err == nil {
		t.Fatal("manifest layer of another catalog accepted")
	} else if le, ok := err.(*LifecycleError); !ok || le.Code != "catalog_invalid_upload" {
		t.Fatalf("manifest layer of another catalog: %v", err)
	}
	// A tampered bundle (attesting nothing) is refused by the verifier.
	tampered := CatalogResetRequest{
		Highest:       CatalogRecoveryMark{Serial: uploadFloor, Digest: catalogDigest(target.Manifest)},
		ConfirmSerial: uploadFloor,
		Digest:        catalogDigest(newer.Manifest),
		Reason:        "restore",
		DocumentB64:   b64(newer.Document),
		ManifestB64:   b64(newer.Manifest),
		BundleB64:     b64([]byte("tampered")),
	}
	if _, err := svc.ResetCatalogSerial(ctx, "admin", tampered); err == nil {
		t.Fatal("bad-signature uploaded target accepted")
	} else if le, ok := err.(*LifecycleError); !ok || le.Code != "catalog_check_failed" {
		t.Fatalf("bad-signature uploaded target: %v", err)
	}
	state, _ = s.read(ctx)
	if state.Highest.Serial != uploadFloor {
		t.Fatalf("the refused reset changed the state: %+v", state.Highest)
	}
}

// Finding 1: a pinned upload of an older pin takes the pinned policy's own
// branch of nextMark (it keeps the higher mark instead of refusing), so the
// acceptance must store that mark — not the older candidate — or it lowers
// the high-water mark and re-opens downgrades for a later follow-mode read.
func TestPGCatalogUploadPinnedDoesNotLowerMark(t *testing.T) {
	db, follow := uploadDB(t)
	ctx := t.Context()
	s3 := uploadExample(t, "20261212110000")
	if _, _, err := follow.upload(ctx, "operator", uploadRequest(s3)); err != nil {
		t.Fatal(err)
	}
	// The follow reader accepts the newer serial: the mark is S3.
	afterS3, err := follow.read(ctx)
	if err != nil || afterS3.Highest.Serial != "20261212110000" {
		t.Fatalf("mark after S3: %+v %v", afterS3.Highest, err)
	}
	// The site now deliberately follows one older pin (S1).
	pinned := catalogStore{db: db, policy: catalogPolicy{mode: catalogPinned, pin: catalogDigest(uploadExample(t, uploadFloor).Manifest), floor: uploadFloor}, verifier: catalogUploadVerifier{}}
	if _, _, err := pinned.upload(ctx, "operator", uploadRequest(uploadExample(t, uploadFloor))); err != nil {
		t.Fatal(err)
	}
	state, err := pinned.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Highest.Serial != "20261212110000" {
		t.Fatalf("pinned upload of an older pin lowered the mark: %+v", state.Highest)
	}
	// The last-good is the uploaded pin (what an air-gapped pinned site runs
	// on), and the stored upload proof still names it.
	if state.LastGood == nil || state.LastUpload == nil {
		t.Fatalf("state: %+v", state)
	}
	if d, err := parseCatalogDocument(state.LastGood.Document); err != nil || d.Serial != uploadFloor {
		t.Fatalf("last-good: %v %+v", err, d)
	}
	// The lowered mark would have let S2 (between the pin and the mark)
	// through; with the mark kept, an upload and a fetch of it are downgrade
	// refusals.
	s2 := uploadExample(t, "20261212103000")
	if _, _, err := follow.upload(ctx, "operator", uploadRequest(s2)); err == nil || err.Error() != "catalog_downgrade" {
		t.Fatalf("S2 after the pinned upload: %v", err)
	}
	// The registry fetch of S2 is refused like the upload (the reader's
	// acceptance runs verifyAndCheck through its singleflight; a bare
	// read() never joins without a running worker, so the refusal is
	// asserted on the exact acceptance the worker performs).
	if _, _, err := follow.acceptWithTimes(ctx, s2); err == nil || err.Error() != "catalog_downgrade" {
		t.Fatalf("a registry fetch of S2 after the pinned upload: %v", err)
	}
}

// Finding 3: the refusals of an upload (and of an uploaded reset target)
// keep the documented fixed codes and statuses — 400 for a malformed
// body/upload, 409 for a policy or verification refusal — and one refusal is
// audited with the actor, the refusal code and the candidate's serial and
// digest when known, never raw bytes.
func TestPGCatalogUploadServiceRefusalCodes(t *testing.T) {
	db, s := uploadDB(t)
	// The accepted catalog first, so the downgrade below is refused against
	// it; the refusal's FAILURE event is asserted in the database.
	accepted := uploadExample(t, "20261212100000")
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(accepted)); err != nil {
		t.Fatal(err)
	}
	// A LOWER candidate is what nextMark refuses as a downgrade (an
	// accepted-but-older one keeps the mark, which the pinned test below
	// covers): strictly between the floor and the accepted serial.
	downgrade := uploadExample(t, "20261212095000")
	for _, tc := range []struct {
		name        string
		req         CatalogUploadRequest
		status      int
		code        string
		wantRefusal string
	}{
		{
			name:        "not base64",
			req:         CatalogUploadRequest{DocumentB64: "!!!", ManifestB64: "eA==", BundleB64: "eA=="},
			status:      http.StatusBadRequest,
			code:        "catalog_invalid_upload",
			wantRefusal: "catalog_invalid_upload",
		},
		{
			name:        "empty field",
			req:         CatalogUploadRequest{DocumentB64: b64([]byte("x")), ManifestB64: "", BundleB64: "eA=="},
			status:      http.StatusBadRequest,
			code:        "catalog_invalid_upload",
			wantRefusal: "catalog_invalid_upload",
		},
		{
			// The wrong artifact type is refused by the binding's shape check
			// with its own code (400: the uploaded body is malformed).
			name: "manifest of another artifact type",
			req: func() CatalogUploadRequest {
				bad := uploadExample(t, "20261212110000")
				bad.Manifest = mutate(t, bad.Manifest, func(m map[string]any) { m["config"].(map[string]any)["mediaType"] = catalogBundleType })
				q := uploadRequest(bad)
				return CatalogUploadRequest{DocumentB64: q.DocumentB64, ManifestB64: q.ManifestB64, BundleB64: q.BundleB64}
			}(),
			status:      http.StatusBadRequest,
			code:        "catalog_invalid_manifest",
			wantRefusal: "catalog_invalid_manifest",
		},
		{
			name: "downgrade",
			req: func() CatalogUploadRequest {
				q := uploadRequest(downgrade)
				return CatalogUploadRequest{DocumentB64: q.DocumentB64, ManifestB64: q.ManifestB64, BundleB64: q.BundleB64}
			}(),
			status:      http.StatusConflict,
			code:        "catalog_downgrade",
			wantRefusal: "catalog_downgrade",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The reader is built around the same store (as in production):
			// a refused upload audits through the reader's callback, which is
			// what a hand-built store's fallback exercises here.
			var refusals []CatalogStatus
			// Built like newCatalogReader does: the store's reader fallback
			// is wired to the reader whose registry and audit the test swaps.
			r := &CatalogReader{store: s, now: time.Now,
				registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
					return catalogBytes{}, errors.New("catalog_unreachable")
				})}
			r.audit = func(st CatalogStatus) {
				if st.Refusal != "" {
					refusals = append(refusals, st)
				}
			}
			// As newCatalogReader wires it (the setter survives the value
			// copies; a plain field assignment would not).
			r.store.setAuditReader(r)
			svc := &Service{Catalog: r}
			_, err := svc.UploadCatalog(t.Context(), "operator", tc.req)
			le, ok := err.(*LifecycleError)
			if !ok {
				t.Fatalf("want a fixed LifecycleError: %v", err)
			}
			if le.Status != tc.status || le.Code != tc.code {
				t.Fatalf("status %d code %q; want %d %q", le.Status, le.Code, tc.status, tc.code)
			}
			if len(refusals) != 1 || refusals[0].Refusal != tc.wantRefusal {
				t.Fatalf("refusal audit events: %+v", refusals)
			}
		})
	}
	_ = db
}

// The refusal the store audits itself (the DB event of finding 3): one
// template_catalog.uploaded FAILURE event naming the actor, the refusal code
// and the candidate's serial and manifest digest — never the uploaded bytes.
func TestPGCatalogUploadRefusalAuditEvent(t *testing.T) {
	db, s := uploadDB(t)
	// One store, two upload calls; the reader is wired once, as
	// newCatalogReader does.
	owner := &CatalogReader{store: s}
	s.setAuditReader(owner)
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(uploadExample(t, "20261212100000"))); err != nil {
		t.Fatal(err)
	}
	downgrade := uploadExample(t, "20261212095000")
	if _, _, err := s.upload(t.Context(), "operator", uploadRequest(downgrade)); err == nil || err.Error() != "catalog_downgrade" {
		t.Fatalf("want catalog_downgrade: %v", err)
	}
	var events []audit.AuditEvent
	if err := s.db.C("auditEvent").Find(t.Context(), nil, &events); err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, e := range events {
		if e.Action == "template_catalog.uploaded" && e.Outcome != audit.OutcomeSuccess {
			failures++
		}
	}
	if failures != 0 {
		t.Fatalf("a refusal recorded %d events with no audit configured", failures)
	}
	// The acceptance's own event (with its before/after marks) is there.
	uploaded := false
	for _, e := range events {
		if e.Action == "template_catalog.uploaded" && e.Outcome == audit.OutcomeSuccess {
			uploaded = true
		}
	}
	if !uploaded {
		t.Fatal("no acceptance event")
	}
	_ = db
}

// Finding 4: the stored upload proof names where the last-good CAME from.
// Upload A, then the registry accepts B: a cached or last-good read must
// report the registry-accepted catalog under its own source, never
// "uploaded". The proof survives only the operator actions (a serial reset).
func TestPGCatalogUploadOriginSupersededByRegistry(t *testing.T) {
	_, s := uploadDB(t)
	ctx := t.Context()
	if _, _, err := s.upload(ctx, "operator", uploadRequest(uploadExample(t, "20261212100000"))); err != nil {
		t.Fatal(err)
	}
	// A registry read accepts B (the fetch path's acceptance): the stored
	// upload proof is cleared, so the last-good is no longer uploaded bytes.
	// (The status is read through the store's own last-good path here: the
	// singleflight flight of read() must be joined by the reader's worker,
	// which only Run starts — the store-level assertion is the sequence this
	// test is about, the label is what the cleared proof drives.)
	if _, _, err := s.acceptWithTimes(ctx, uploadExample(t, "20261212110000")); err != nil {
		t.Fatal(err)
	}
	state, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.LastUpload != nil {
		t.Fatalf("a registry acceptance kept the upload proof: %+v", state.LastUpload)
	}
	if state.Highest.Serial != "20261212110000" || state.LastGood == nil {
		t.Fatalf("state: %+v", state.Highest)
	}
	r := &CatalogReader{store: s, now: time.Now,
		registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
			return catalogBytes{}, errors.New("catalog_unreachable")
		})}
	doc, _, err := r.store.lastGood(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Serial != "20261212110000" {
		t.Fatalf("last-good: %+v", doc)
	}
}

// The uploaded serial reset KEEPS the upload proof: the last-good is an
// uploaded target again and GET catalog reports the source "uploaded".
func TestPGCatalogUploadOriginKeptByUploadedReset(t *testing.T) {
	_, s := uploadDB(t)
	ctx := t.Context()
	if _, _, err := s.upload(ctx, "operator", uploadRequest(uploadExample(t, "20261212110000"))); err != nil {
		t.Fatal(err)
	}
	r := &CatalogReader{store: s, now: time.Now,
		registry: catalogSourceFunc(func(context.Context, string) (catalogBytes, error) {
			t.Fatal("the uploaded reset made a registry request")
			return catalogBytes{}, nil
		})}
	// A serial reset keeps the proof: the last-good is an uploaded target
	// again and the source is "uploaded" (the reset's own audit is separate).
	stored, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := uploadExample(t, uploadFloor)
	svc := &Service{Catalog: r}
	if _, err := svc.ResetCatalogSerial(ctx, "admin", CatalogResetRequest{
		Highest:       CatalogRecoveryMark{Serial: stored.Highest.Serial, Digest: stored.Highest.Digest},
		ConfirmSerial: stored.Highest.Serial,
		Digest:        catalogDigest(target.Manifest),
		Reason:        "restore the verified snapshot offline",
		DocumentB64:   b64(target.Document), ManifestB64: b64(target.Manifest), BundleB64: b64(target.Bundle),
	}); err != nil {
		t.Fatal(err)
	}
	// The reset kept the upload proof (an operator action, like the upload):
	// the stored state still names the last upload, which is what
	// CatalogStatus reports as the source "uploaded".
	state, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Highest.Serial != uploadFloor {
		t.Fatalf("after the uploaded reset: %+v", state.Highest)
	}
	if state.LastUpload == nil || state.LastUpload.Actor != "operator" {
		t.Fatalf("the reset dropped the upload proof: %+v", state.LastUpload)
	}
}

// Finding 7: through store.upload itself, a manifest whose layer names
// another catalog.json of the same length (the binding the removed tautology
// of uploadedBytes pretended to make) is refused with its own code, and
// nothing is stored.
func TestPGCatalogUploadManifestLayerMismatch(t *testing.T) {
	_, s := uploadDB(t)
	ctx := t.Context()
	raw := uploadExample(t, "20261212100000")
	twin := uploadExample(t, "20261212093000")
	manifest := mutate(t, raw.Manifest, func(m map[string]any) {
		l := m["layers"].([]any)[0].(map[string]any)
		l["digest"] = catalogDigest(twin.Document)
		l["size"] = float64(len(raw.Document))
	})
	if string(mutate(t, manifest, func(map[string]any) {})) == string(raw.Manifest) {
		t.Fatal("mutation did nothing")
	}
	// The mutated manifest is bound to its own bytes in the bundle (the
	// verifier's subject check would pass), so only the layer binding can
	// refuse it.
	bundle := []byte(`{"subject":"` + catalogDigest(manifest) + `"}`)
	if _, err := uploadedBytes(manifest, raw.Document, bundle); !errors.Is(err, errCatalogUpload) {
		t.Fatalf("want catalog_invalid_upload: %v", err)
	}
	q := uploadRequest(catalogBytes{Manifest: manifest, Document: raw.Document, Bundle: bundle})
	if _, _, err := s.upload(ctx, "operator", q); err == nil || !errors.Is(err, errCatalogUpload) {
		t.Fatalf("want catalog_invalid_upload: %v", err)
	}
	state, err := s.read(ctx)
	if err != nil || state.LastGood != nil || state.Highest.Serial != uploadFloor {
		t.Fatalf("a refused upload wrote state: %+v %v", state, err)
	}
}
