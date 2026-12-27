package platformlife

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

func certList(status map[string]any) map[string]any {
	return map[string]any{"items": []any{map[string]any{
		"metadata": map[string]any{"name": "s3-gateway", "namespace": "platform-edge"},
		"status":   status,
	}}}
}

func storeGatewayCert(t *testing.T, in *Installation, now time.Time, names ...string) *OperatorCertificate {
	t.Helper()
	is := newTestIssuer(t)
	if len(names) == 0 {
		names = []string{in.Spec.ObjectStore.Host}
	}
	chain, key := is.issue(t, names, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	c, err := SealCertificate(testCertKeys(t), in.ID, CertStore, in.Spec.ObjectStore.Host, chain, key, now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The certificate source validation: default empty mode is internal; bad email; acme-http refused with its sentence;
// upload without a stored certificate; wrong-host upload certificate; acme without a sealed token; internal with an
// email refused; and the accepted cases.
func TestObjectStoreTLSProblems(t *testing.T) {
	now := time.Now()
	in := storeRunInstallation(t)
	sec := &Secrets{}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 0 {
		t.Fatalf("absent tls: %v", got)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSInternal, ACMEEmail: "ops@example.org"}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "acmeEmail") {
		t.Fatalf("internal email: %v", got)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: "acme-http"}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "port 80") || !strings.Contains(got[0], "DNS-01") {
		t.Fatalf("acme-http: %v", got)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: "lets-encrypt"}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "must be") {
		t.Fatalf("unknown mode: %v", got)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "acmeEmail") {
		t.Fatalf("acme no email: %v", got)
	}
	in.Spec.ObjectStore.TLS.ACMEEmail = "not-an-email"
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "acmeEmail") {
		t.Fatalf("acme bad email: %v", got)
	}
	in.Spec.ObjectStore.TLS.ACMEEmail = "ops@example.org"
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "Cloudflare API token") {
		t.Fatalf("acme no token: %v", got)
	}
	sec.StoreACME = &StoreACME{Provider: "cloudflare", CloudflareToken: "cf-token-0123456789abcdef"}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 0 {
		t.Fatalf("acme ok: %v", got)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	if got := in.ObjectStoreTLSProblems(sec, now); len(got) != 1 || !strings.Contains(got[0], "no certificate of yours is stored") {
		t.Fatalf("upload no cert: %v", got)
	}
	is := newTestIssuer(t)
	wc, wk := is.issue(t, []string{"s3.other.invalid"}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	wrong, err := SealCertificate(testCertKeys(t), in.ID, CertStore, "s3.other.invalid", wc, wk, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.ObjectStoreTLSProblems(&Secrets{Certificates: map[string]*OperatorCertificate{CertStore: wrong}}, now); len(got) != 1 || !strings.Contains(got[0], "cannot serve the gateway") || !strings.Contains(got[0], "does not name s3.example.invalid") {
		t.Fatalf("upload wrong host: %q", got)
	}
	good := storeGatewayCert(t, in, now)
	if got := in.ObjectStoreTLSProblems(&Secrets{Certificates: map[string]*OperatorCertificate{CertStore: good}}, now); len(got) != 0 {
		t.Fatalf("upload ok: %v", got)
	}
	if got := in.ObjectStoreTLSProblems(&Secrets{Certificates: map[string]*OperatorCertificate{CertStore: good}}, now.AddDate(2, 0, 0)); len(got) != 1 || !strings.Contains(got[0], "expired on") {
		t.Fatalf("upload expired: %v", got)
	}
	// A wildcard certificate for the site also names the exact host.
	wild := storeGatewayCert(t, in, now, "*.example.invalid")
	if got := in.ObjectStoreTLSProblems(&Secrets{Certificates: map[string]*OperatorCertificate{CertStore: wild}}, now); len(got) != 0 {
		t.Fatalf("upload wildcard: %v", got)
	}
	in.Spec.ObjectStore.Enabled = false
	if got := in.ObjectStoreTLSProblems(sec, now); got != nil {
		t.Fatalf("disabled: %v", got)
	}
}

// The stored certificate use for the gateway checks the exact s3.<site> host: a wildcard parent covers it, another
// host does not, and a sealed gateway certificate opens only for its installation and use.
func TestStoreCertificateExactHost(t *testing.T) {
	now := time.Now()
	in := storeRunInstallation(t)
	c := storeGatewayCert(t, in, now)
	if c.DNSNames[0] != "s3.example.invalid" {
		t.Fatalf("DNS names %v", c.DNSNames)
	}
	if _, _, err := c.Open(testCertKeys(t), in.ID, CertStore); err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, _, err := c.Open(testCertKeys(t), in.ID, CertSandbox); err == nil {
		t.Fatal("gateway certificate opened as the sandbox use")
	}
	is := newTestIssuer(t)
	other, otherKey := is.issue(t, []string{"s3.other.invalid"}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	if _, refused := SealCertificate(testCertKeys(t), in.ID, CertStore, in.Spec.ObjectStore.Host, other, otherKey, now); refused == nil ||
		!strings.Contains(refused.Error(), "does not name s3.example.invalid") {
		t.Fatalf("wrong host sealed: %v", refused)
	}
	// CertificateDomain names the store host only while the store is enabled.
	if d, ok := in.CertificateDomain(CertStore); !ok || d != "s3.example.invalid" {
		t.Fatalf("domain %q %v", d, ok)
	}
	off := storeRunInstallation(t)
	off.Spec.ObjectStore.Enabled = false
	if _, ok := off.CertificateDomain(CertStore); ok {
		t.Fatal("disabled store names a domain")
	}
}

// Validate refuses a bad tls block (pure: no stored cert or token is read).
func TestValidateObjectStoreTLS(t *testing.T) {
	for name, tls := range map[string]*StoreTLS{
		"bogus":     {Mode: "bogus"},
		"acme-http": {Mode: "acme-http"},
		"email":     {Mode: StoreTLSInternal, ACMEEmail: "a@b.example"},
		"no email":  {Mode: StoreTLSACMEDnsCF},
	} {
		in := validInstallation(t)
		in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true, Host: "s3.example.invalid", TLS: tls}
		if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "spec.objectStore.tls") {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := validInstallation(t)
	in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true, Host: "s3.example.invalid", TLS: &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}}
	if err := in.Validate(); err != nil && strings.Contains(err.Error(), "spec.objectStore.tls") {
		t.Errorf("valid acme: %v", err)
	}
}

// Only the tls sub-object and pagesWithoutCookies may change on the block of a store a run built; every other diff stays
// ErrObjectStorePreserved.
func TestObjectStorePreserveAllowsOnlyGatewayChanges(t *testing.T) {
	stored := &ObjectStoreSpec{Enabled: true, TenantSizeGiB: 100, InternalCapacityGiB: 50, Host: "s3.example.invalid", GatewayIP: "10.200.200.205", PathStyle: true}
	next := &Spec{ObjectStore: stored.clone()}
	next.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}
	if err := next.PreserveObjectStore(&Spec{ObjectStore: stored}, built, false); err != nil {
		t.Fatalf("tls-only change refused: %v", err)
	}
	if next.ObjectStore.TLS == nil || next.ObjectStore.TLS.Mode != StoreTLSACMEDnsCF {
		t.Fatal("tls change not kept")
	}
	for _, on := range []bool{true, false} {
		old, req := stored.clone(), &Spec{ObjectStore: stored.clone()}
		old.PagesWithoutCookies, req.ObjectStore.PagesWithoutCookies = !on, on
		if err := req.PreserveObjectStore(&Spec{ObjectStore: old}, built, false); err != nil || req.ObjectStore.PagesWithoutCookies != on {
			t.Fatalf("pagesWithoutCookies to %v: %v", on, err)
		}
	}
	for name, edit := range map[string]func(*ObjectStoreSpec){
		"size":    func(s *ObjectStoreSpec) { s.TenantSizeGiB = 101 },
		"host":    func(s *ObjectStoreSpec) { s.Host = "s3.other.invalid" },
		"address": func(s *ObjectStoreSpec) { s.GatewayIP = "10.200.200.206" },
		"tls ref": func(s *ObjectStoreSpec) { s.TLSSecretRef = "other" },
		"profile": func(s *ObjectStoreSpec) { s.StorageProfile = "other" },
		"admin":   func(s *ObjectStoreSpec) { s.AdminSources = []string{"10.0.0.0/24"} },
	} {
		req := &Spec{ObjectStore: stored.clone()}
		req.ObjectStore.TLS, req.ObjectStore.PagesWithoutCookies = &StoreTLS{Mode: StoreTLSUpload}, true
		edit(req.ObjectStore)
		if err := req.PreserveObjectStore(&Spec{ObjectStore: stored}, built, false); !errors.Is(err, ErrObjectStorePreserved) {
			t.Errorf("%s: %v", name, err)
		}
	}
	req := &Spec{ObjectStore: stored.clone()}
	req.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSInternal}
	if err := req.PreserveObjectStore(&Spec{ObjectStore: stored}, built, false); err != nil {
		t.Fatalf("internal tls: %v", err)
	}
}

func TestExistingIssuerSettings(t *testing.T) {
	in := storeRunInstallation(t)
	in.Spec.Registry = withRegistry()
	ref := IssuerRef{Kind: "ClusterIssuer", Name: "site.ca"}
	in.Spec.Registry.TLS = &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: ref}
	in.Spec.ObjectStore.TLS = in.Spec.Registry.TLS
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, installed := range []*BOMRef{nil, {Release: "0.18.1", SHA256: previousSHA256["0.18.1"]}} {
		in.Status.BOM = installed
		if (len(in.ObjectStoreTLSProblems(nil, time.Now())) != 0) != (installed != nil) ||
			(len(in.RegistryTLSProblems(nil, time.Now())) != 0) != (installed != nil) {
			t.Errorf("existing issuer must require the upgraded charts, installed: %+v", installed)
		}
	}
	in.Status.BOM = nil
	for _, bad := range []StoreTLS{
		{Mode: StoreTLSIssuer}, {Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "Other", Name: "site"}},
		{Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "Issuer", Name: "bad/name"}},
		{Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "Issuer", Name: strings.Repeat("a", 254)}},
		{Mode: StoreTLSIssuer, IssuerRef: ref, ACMEEmail: "ops@example.org"}, {Mode: StoreTLSUpload, IssuerRef: ref},
	} {
		in.Spec.Registry.TLS, in.Spec.ObjectStore.TLS = &bad, &bad
		if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "spec.registry.tls") || !strings.Contains(err.Error(), "spec.objectStore.tls") {
			t.Errorf("both services must refuse %+v: %v", bad, err)
		}
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "Issuer", Name: "s3-ca-issuer"}}
	in.Spec.Registry.TLS = &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "Issuer", Name: "registry-acme"}}
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "spec.registry.tls.issuerRef") || !strings.Contains(err.Error(), "spec.objectStore.tls.issuerRef") {
		t.Errorf("an Issuer the charts can remove: %v", err)
	}
}

// The values sent to the chart per mode; an empty tlsSecretRef uses the fixed gateway Secret name.
func TestGatewayChartValuesTLSModes(t *testing.T) {
	b, in := storeRunFixture(t), storeRunInstallation(t)
	ri := storeRenderInput()
	ri.ObjectStore = in.Spec.ObjectStore
	for mode, want := range map[string]map[string]any{
		"":                {"mode": "internal"},
		StoreTLSInternal:  {"mode": "internal"},
		StoreTLSUpload:    {"mode": "upload"},
		StoreTLSIssuer:    {"mode": "issuer", "issuerRef": map[string]any{"kind": "Issuer", "name": "site"}},
		StoreTLSACMEDnsCF: {"mode": "acme-dns-cloudflare", "acmeEmail": "ops@example.org"},
	} {
		s := in.Spec.ObjectStore.clone()
		if mode == StoreTLSACMEDnsCF {
			s.TLS = &StoreTLS{Mode: mode, ACMEEmail: "ops@example.org"}
		} else if mode == StoreTLSIssuer {
			s.TLS = &StoreTLS{Mode: mode, IssuerRef: IssuerRef{Kind: "Issuer", Name: "site"}}
		} else if mode != "" {
			s.TLS = &StoreTLS{Mode: mode}
		}
		ri2 := ri
		ri2.ObjectStore = s
		v, err := gatewayChartValues(b, *comp(t, b, ClusterWorkload, servicesGateway), ri2)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		got := v["tls"].(map[string]any)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: tls %v, want %v", mode, got, want)
		}
	}
	s := in.Spec.ObjectStore.clone()
	s.TLSSecretRef = ""
	ri2 := ri
	ri2.ObjectStore = s
	v, err := gatewayChartValues(b, *comp(t, b, ClusterWorkload, servicesGateway), ri2)
	if err != nil || v["tlsSecretName"] != StoreTLSSecretDefault {
		t.Fatalf("fixed TLS Secret name: %v %v", v, err)
	}
}

func tlsTestClient(t *testing.T, seed *fakeSeed) *kamajik8s.Client {
	t.Helper()
	kc, err := kamajik8s.BuildKubeconfig("wl", seed.url, []byte(seed.caPEM()), wlAdmin)
	if err != nil {
		t.Fatal(err)
	}
	wl, err := kamajik8s.New(kc)
	if err != nil {
		t.Fatal(err)
	}
	return wl
}

// The Check rows: internal Ready/NotReady/read failure + CA sum; upload ok/expiring/expired/missing; acme solver
// failure text verbatim and ok; every read failure warns, never fails.
func TestStoreTLSCheckRows(t *testing.T) {
	b := storeRunFixture(t)
	in := storeRunInstallation(t)
	seed := newFakeSeed(t, staticCA(t), func() string { return "" })
	seed.sa = wlAdmin
	wl := tlsTestClient(t, seed)
	now := time.Now()
	certPath := "/apis/cert-manager.io/v1/namespaces/platform-edge/certificates"
	pf := Preflight{Installation: in, Workload: wl}
	rows := checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "not on the cluster") {
		t.Fatalf("internal before the Certificate exists: %+v", c)
	}
	bad := newFakeSeed(t, staticCA(t), func() string { return "" })
	bad.sa = wlAdmin
	bad.deny = append(bad.deny, denial{status: 500, message: "boom"})
	pfBad := Preflight{Installation: in, Workload: tlsTestClient(t, bad)}
	if c := checkMap(pfBad.storeTLSCheckRows(t.Context(), b, in))["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "Could not read") {
		t.Fatalf("internal read failure: %+v", c)
	}
	seed.put(certPath, certList(map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "notAfter": now.AddDate(0, 6, 0).Format(time.RFC3339)}))
	seed.put("/api/v1/namespaces/platform-edge/secrets/s3-ca", map[string]any{"data": map[string]any{
		"tls.crt": b64("-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n")}})
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckOK || !strings.Contains(c.Message, "sha256") || !strings.Contains(c.Message, "must trust it") {
		t.Fatalf("internal ok: %+v", c)
	}
	seed.put(certPath, certList(map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Issuing", "message": "waiting for ACME order"}}}))
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "Issuing: waiting for ACME order") {
		t.Fatalf("internal not ready: %+v", c)
	}
	seed.put(certPath, certList(map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "notAfter": now.AddDate(0, 2, 0).Format(time.RFC3339)}))
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "No gateway certificate") {
		t.Fatalf("upload no cert: %+v", c)
	}
	cert := storeGatewayCert(t, in, now)
	pf.Certificates = map[string]*OperatorCertificate{CertStore: cert}
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckOK || !strings.Contains(c.Message, "valid until") {
		t.Fatalf("upload ok: %+v", c)
	}
	soon := *cert
	soon.NotAfter = now.Add(10 * 24 * time.Hour)
	pf.Certificates = map[string]*OperatorCertificate{CertStore: &soon}
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "expires on") {
		t.Fatalf("upload expiring: %+v", c)
	}
	past := *cert
	past.NotAfter = now.Add(-time.Hour)
	pf.Certificates = map[string]*OperatorCertificate{CertStore: &past}
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls"]; c.Status != CheckWarn || !strings.Contains(c.Message, "expired on") {
		t.Fatalf("upload expired: %+v", c)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}
	seed.put(certPath, certList(map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Failed", "message": "ACME 403: CF token lacks DNS:Edit"}}}))
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls-acme"]; c.Status != CheckWarn || !strings.Contains(c.Message, "ACME 403: CF token lacks DNS:Edit") || !strings.Contains(c.Message, "kubectl describe challenge") {
		t.Fatalf("acme solver failure: %+v", c)
	}
	seed.put(certPath, certList(map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "notAfter": now.AddDate(0, 2, 0).Format(time.RFC3339)}))
	rows = checkMap(pf.storeTLSCheckRows(t.Context(), b, in))
	if c := rows["object-store-tls-acme"]; c.Status != CheckOK || !strings.Contains(c.Message, "succeeded") {
		t.Fatalf("acme ok: %+v", c)
	}
}

func decodeB64(v string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(v)
	return string(raw), err
}

// storeTLSPlatform is a platform on the BOM b before its first run, with the store pair, tls and what it needs in the
// settings, whose cluster answers what the store's stages read.
func storeTLSPlatform(t *testing.T, b *BOM, tls *StoreTLS, cert *OperatorCertificate, token string) *platform {
	t.Helper()
	now := time.Now()
	overrideCurrent(t, Embedded{SHA256: "store-bom", BOM: b})
	p := newPlatform(t, RunApply)
	p.r.CertificateKeys = testCertKeys(t)
	p.r.CheckAdmin = func(context.Context, client.ObjectStoreConfig) error {
		return nil
	}
	p.mutate(func(r *Run, in *Installation, sec *Secrets) {
		in.Spec.ObjectStore = storeRunInstallation(t).Spec.ObjectStore
		in.Spec.ObjectStore.TLS = tls
		in.Spec.ObjectStore.PagesWithoutCookies = tls.Mode == StoreTLSUpload
		r.BOM.SHA256 = "store-bom"
		r.ID, in.LastRunID = "pr-0123456789abcdef", "pr-0123456789abcdef"
		if cert != nil {
			if sec.Certificates == nil {
				sec.Certificates = map[string]*OperatorCertificate{}
			}
			sec.Certificates[CertStore] = cert
		}
		if token != "" {
			sec.StoreACME = &StoreACME{Provider: "cloudflare", CloudflareToken: token}
		}
	})
	// A fresh cluster, as TestStoreRunStages: the CiliumNetworkPolicy CRD and the std StorageClass exist only once
	// Cilium's and proxmox-csi's Application synced, and the gateway's Application is Healthy only while its TLS
	// Secret is on the cluster (the Deployment mounts it): in upload mode that Secret must be written before the
	// gateway's wave, not by the post-sync rewrite.
	mode := ""
	if tls != nil {
		mode = tls.Mode
	}
	p.seed.argo = func(app map[string]any) map[string]map[string]any {
		switch str(app, "spec", "source", "chart") {
		case "cilium":
			p.wl.put("/apis/apiextensions.k8s.io/v1/customresourcedefinitions/ciliumnetworkpolicies.cilium.io", map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": map[string]any{"name": "ciliumnetworkpolicies.cilium.io"}})
		case "proxmox-csi-plugin":
			p.wl.put("/apis/storage.k8s.io/v1/storageclasses/std", stdStorageClass("rv-1"))
		case servicesGatewayChart:
			switch {
			case mode == StoreTLSUpload:
				if p.wl.obj("/api/v1/namespaces/platform-edge/secrets/edge.tls") == nil {
					app["status"].(map[string]any)["health"] = map[string]any{"status": "Progressing"}
				}
			default: // cert-manager issues the serving Certificate's Secret
				p.wl.put("/api/v1/namespaces/platform-edge/secrets/edge.tls", map[string]any{"type": "kubernetes.io/tls", "data": map[string]any{
					"tls.crt": b64("-----BEGIN CERTIFICATE-----\nGATEWAY\n-----END CERTIFICATE-----\n"), "tls.key": b64("-----BEGIN PRIVATE KEY-----\nKEY\n-----END PRIVATE KEY-----\n")}})
			}
		}
		return nil
	}
	for _, path := range []string{"/api/v1/namespaces/store-green/persistentvolumeclaims", "/api/v1/namespaces/store-blue/persistentvolumeclaims", "/api/v1/persistentvolumes"} {
		kind := "PersistentVolumeClaimList"
		if strings.HasSuffix(path, "persistentvolumes") {
			kind = "PersistentVolumeList"
		}
		p.wl.put(path, map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"resourceVersion": "rv-1"}, "items": []any{}})
	}
	p.wl.put("/apis/cert-manager.io/v1/namespaces/platform-edge/certificates/s3-gateway", map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate", "metadata": map[string]any{"name": "s3-gateway", "namespace": "platform-edge"},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "notAfter": now.AddDate(0, 6, 0).Format(time.RFC3339)}})
	p.wl.put("/api/v1/namespaces/platform-edge/secrets/s3-ca", map[string]any{"data": map[string]any{
		"tls.crt": b64("-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n")}})
	return p
}

// Run: upload writes the operator's stored certificate as the gateway's TLS Secret; internal records the CA; acme
// writes the solver token before the sync; leaving acme deletes the solver Secret.
func TestStoreTLSRunWrites(t *testing.T) {
	now := time.Now()
	runStage := func(t *testing.T, tls *StoreTLS, cert *OperatorCertificate, token string) (*platform, *Installation, *Secrets) {
		t.Helper()
		p := storeTLSPlatform(t, storeRunFixture(t), tls, cert, token)
		p.upTo(stageWorkloadPlatform)
		end := ""
		for range 30 {
			end = p.once()
			if !strings.HasPrefix(end, "defer:") {
				break
			}
		}
		if end != "complete" {
			t.Fatalf("store apply: %s: %+v", end, p.stage(stageWorkloadPlatform))
		}
		_, in, sec := p.state.snapshot()
		return p, in, sec
	}

	t.Run("internal records the CA", func(t *testing.T) {
		_, in, _ := runStage(t, &StoreTLS{Mode: StoreTLSInternal}, nil, "")
		st := in.Status.ObjectStore
		if st == nil || st.TLSMode != StoreTLSInternal || st.TLSCA == "" || !strings.Contains(st.TLSCA, "BEGIN CERTIFICATE") {
			t.Fatalf("status %+v", st)
		}
		if st.TLSCASum != portalCASum(st.TLSCA) {
			t.Fatal("CA sum not the sha256 of the PEM")
		}
	})
	t.Run("upload writes the operator certificate", func(t *testing.T) {
		in0 := storeRunInstallation(t)
		cert := storeGatewayCert(t, in0, now)
		p, in, sec := runStage(t, &StoreTLS{Mode: StoreTLSUpload}, cert, "")
		s := p.wl.obj("/api/v1/namespaces/platform-edge/secrets/edge.tls")
		if s == nil || str(s, "type") != "kubernetes.io/tls" {
			t.Fatalf("TLS Secret missing: %v", s)
		}
		crt, _ := decodeB64(str(s, "data", "tls.crt"))
		key, _ := decodeB64(str(s, "data", "tls.key"))
		if !strings.Contains(crt, "BEGIN CERTIFICATE") || !strings.Contains(key, "PRIVATE KEY") {
			t.Fatal("TLS Secret does not hold the certificate and key")
		}
		p.leaks(t, key)
		if in.Status.ObjectStore == nil || in.Status.ObjectStore.TLSMode != StoreTLSUpload || in.Status.ObjectStore.TLSCA != "" || !in.Status.ObjectStore.PagesWithoutCookies {
			t.Fatalf("status after upload: %+v", in.Status.ObjectStore)
		}
		if sec.Certificates[CertStore] == nil {
			t.Fatal("upload certificate lost from secrets")
		}
	})
	t.Run("acme writes the solver token", func(t *testing.T) {
		const tok = "cf-token-0123456789abcdef0123456789abcdef"
		p, in, _ := runStage(t, &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}, nil, tok)
		s := p.wl.obj("/api/v1/namespaces/platform-edge/secrets/s3-acme-cloudflare")
		if s == nil {
			t.Fatalf("solver token Secret missing")
		}
		got, _ := decodeB64(str(s, "data", "api-token"))
		if got != tok {
			t.Fatal("solver Secret does not hold the token")
		}
		p.leaks(t, tok)
		if in.Status.ObjectStore == nil || in.Status.ObjectStore.TLSMode != StoreTLSACMEDnsCF || in.Status.ObjectStore.PagesWithoutCookies {
			t.Fatalf("status after acme: %+v", in.Status.ObjectStore)
		}
	})
}

// The gateway reloads its Secret before the portal can replace the providers' trusted CA.
func TestStoreTLSIssuerRejectsInternalSwitch(t *testing.T) {
	b := embedded(t)
	p := newPlatform(t, RunApply)
	wl := tlsTestClient(t, p.wl)
	in := storeRunInstallation(t)
	x := &acq{in: in, bom: b}
	issuer := &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: IssuerRef{Kind: "ClusterIssuer", Name: "site"}}
	for _, tc := range []struct {
		applied string
		want    *StoreTLS
	}{
		{StoreTLSInternal, issuer},
		{StoreTLSIssuer, nil}, // omitted means internal
	} {
		in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: tc.applied}
		in.Spec.ObjectStore.TLS = tc.want
		before := p.wl.writeCount()
		if why := in.ObjectStoreTLSProblems(nil, time.Now()); len(why) != 1 || !strings.Contains(why[0], "internal") {
			t.Errorf("save from %s: %v", tc.applied, why)
		}
		if err := x.storeTLSPreSync(t.Context(), wl); err == nil || !strings.Contains(err.Error(), "internal") || p.wl.writeCount() != before {
			t.Errorf("apply from %s must stop before the gateway wave: %v", tc.applied, err)
		}
	}
}

func TestStoreTLSExistingIssuer(t *testing.T) {
	b := storeRunFixture(t)
	comp(t, b, ClusterWorkload, servicesGateway).Chart = comp(t, embedded(t), ClusterWorkload, servicesGateway).Chart
	ref := IssuerRef{Kind: "Issuer", Name: "site"}
	p := storeTLSPlatform(t, b, &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: ref}, nil, "")
	const certs = "/apis/cert-manager.io/v1/namespaces/platform-edge/certificates"
	cert := p.wl.obj(certs + "/s3-gateway")
	cert["spec"] = map[string]any{"issuerRef": ref.values(), "secretName": "edge.tls"}
	cert["metadata"].(map[string]any)["generation"] = 1
	cert["status"].(map[string]any)["revision"] = 1
	cond(cert, "Ready")["observedGeneration"] = 1
	p.wl.put(certs+"/s3-gateway", cert)
	p.upTo(stageWorkloadPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("apply: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	_, in, _ := p.state.snapshot()
	if st := in.Status.ObjectStore; st.TLSIssuerRef != ref || st.TLSCA != "" || p.wl.obj("/api/v1/namespaces/platform-edge/secrets/"+storeACMESecret) != nil {
		t.Fatalf("issuer mode recorded a CA or wrote a token: %+v", st)
	}
	pf := Preflight{Installation: in, Workload: tlsTestClient(t, p.wl)}
	for _, name := range []string{"site", "changed"} {
		in.Spec.ObjectStore.TLS.IssuerRef.Name = name
		rows := pf.storeTLSCheckRows(t.Context(), b, in)
		if len(rows) != 1 || (rows[0].Status == CheckOK) != (name == "site") || !strings.Contains(rows[0].Message, "Issuer/"+name) {
			t.Errorf("Check for %s: %+v", name, rows)
		}
	}
}

// The old condition may still say Ready after the Certificate was edited. Keep the serving Secret and
// the old solver until cert-manager has observed the new generation. Neither mode needs a platform token.
func TestExistingIssuerSwitch(t *testing.T) {
	b := embedded(t)
	p := newPlatform(t, RunApply)
	ref := IssuerRef{Kind: "ClusterIssuer", Name: "site"}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Spec.ObjectStore, in.Spec.Registry = storeRunInstallation(t).Spec.ObjectStore, withRegistry()
		in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSACMEDnsCF}
		st := in.registryWanted()
		in.Status.Registry = &st
		in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: ref}
		in.Spec.Registry.TLS = in.Spec.ObjectStore.TLS
	})
	run, in, sec := p.state.snapshot()
	x := &acq{run: run, in: in, sec: sec, r: p.r, j: p.job, runID: run.ID, bom: b, lost: func() bool { return false }}
	ctx, wl := t.Context(), tlsTestClient(t, p.wl)
	const gwCert = "/apis/cert-manager.io/v1/namespaces/platform-edge/certificates/s3-gateway"
	const gwSecrets = "/api/v1/namespaces/platform-edge/secrets/"
	const regSecrets = registryNS + "/secrets/"
	for _, path := range []string{gwSecrets + "edge.tls", regSecrets + registryTLSSecret, gwSecrets + storeACMESecret, regSecrets + registryACMESecret} {
		p.wl.put(path, map[string]any{"data": map[string]any{"tls.crt": b64("original")}})
	}
	p.wl.put(registryIssuer, registryChartIssuer())
	p.seed.put(registryAppObj, map[string]any{"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": registryChartValues(in.renderRegistry(nil))}}}})
	seed, err := x.seed()
	if err != nil {
		t.Fatal(err)
	}
	for _, observed := range []int{1, 2} {
		for path, secret := range map[string]string{gwCert: "edge.tls", registryCert: registryTLSSecret} {
			p.wl.put(path, map[string]any{"metadata": map[string]any{"generation": 2},
				"spec":   map[string]any{"issuerRef": ref.values(), "secretName": secret},
				"status": map[string]any{"revision": observed, "conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": observed}}}})
		}
		if err := x.storeTLSPreSync(ctx, wl); err != nil {
			t.Fatal(err)
		}
		if observed == 2 {
			// A replacement between checking ownership and deleting must survive the stale delete.
			p.seed.onRead = func(path string) {
				if path == registryAppObj {
					p.wl.put(registryIssuer, map[string]any{"metadata": map[string]any{"resourceVersion": "2"}})
				}
			}
			if err := x.registryCertificate(ctx, seed, wl); err == nil || str(p.wl.obj(registryIssuer), "metadata", "resourceVersion") != "2" {
				t.Fatalf("replaced Issuer was not protected: %v", err)
			}
			p.seed.onRead = nil
			p.wl.put(registryIssuer, registryChartIssuer())
		}
		if err := x.registryCertificate(ctx, seed, wl); err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{x.storeTLSPostSync(ctx, wl), x.registryApplied(ctx, wl)} {
			if (err == nil) != (observed == 2) || err != nil && !strings.Contains(err.Error(), "Ready") {
				t.Fatalf("observed %d: %v", observed, err)
			}
		}
		for _, path := range []string{gwSecrets + "edge.tls", regSecrets + registryTLSSecret} {
			if str(p.wl.obj(path), "data", "tls.crt") != b64("original") {
				t.Fatalf("replaced %s", path)
			}
		}
		for _, path := range []string{gwCert, registryCert} {
			if p.wl.obj(path) == nil {
				t.Fatalf("deleted %s", path)
			}
		}
		for _, path := range []string{registryIssuer, gwSecrets + storeACMESecret, regSecrets + registryACMESecret} {
			if (p.wl.obj(path) != nil) != (observed == 1) {
				t.Fatalf("observed %d, wrong cleanup of %s", observed, path)
			}
		}
	}
	_, in, _ = p.state.snapshot()
	if in.Status.ObjectStore.TLSMode != StoreTLSIssuer || in.Status.Registry.TLSMode != StoreTLSIssuer || len(in.storeTLSChanges())+len(in.registryChanges(b)) != 0 {
		t.Fatalf("wrong status after switch: %+v, %+v", in.Status.ObjectStore, in.Status.Registry)
	}
	in.Spec.ObjectStore.TLS.IssuerRef.Name, in.Spec.Registry.TLS.IssuerRef.Name = "next", "next"
	for _, rows := range [][]PlanChange{in.storeTLSChanges(), in.registryChanges(b)} {
		if len(rows) != 1 || !strings.Contains(rows[0].To, "ClusterIssuer/next") {
			t.Errorf("issuer change missing: %+v", rows)
		}
	}
}

// cert-manager can accept a matching upload as Ready without ever making a CertificateRequest.
// The first revision, unlike Ready alone, follows a successful write of the new certificate.
func TestExistingIssuerAdoptsUpload(t *testing.T) {
	b := embedded(t)
	p := newPlatform(t, RunApply)
	ref := IssuerRef{Kind: "Issuer", Name: "site"}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Spec.ObjectStore, in.Spec.Registry = storeRunInstallation(t).Spec.ObjectStore, withRegistry()
		in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSUpload}
		in.Status.Registry = &RegistryStatus{TLSMode: StoreTLSUpload, Applied: true}
		in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSIssuer, IssuerRef: ref}
		in.Spec.Registry.TLS = in.Spec.ObjectStore.TLS
	})
	run, in, sec := p.state.snapshot()
	x := &acq{run: run, in: in, sec: sec, r: p.r, j: p.job, runID: run.ID, bom: b, lost: func() bool { return false }}
	ctx, wl := t.Context(), tlsTestClient(t, p.wl)
	for _, tc := range []struct {
		cert, namespace, secret string
		apply                   func(context.Context, *kamajik8s.Client) error
	}{
		{"/apis/cert-manager.io/v1/namespaces/platform-edge/certificates/s3-gateway", "platform-edge", "edge.tls", x.storeTLSPostSync},
		{registryCert, FeatureRegistry, registryTLSSecret, x.registryApplied},
	} {
		t.Run(tc.namespace, func(t *testing.T) {
			path := seedNS + tc.namespace + "/secrets/" + tc.secret
			p.wl.put(path, map[string]any{"data": map[string]any{"tls.crt": b64("upload"), "tls.key": b64("key")}})
			status := map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": 1}}}
			cert := map[string]any{"metadata": map[string]any{"generation": 1, "resourceVersion": "1"},
				"spec": map[string]any{"issuerRef": ref.values(), "secretName": tc.secret}, "status": status}
			p.wl.put(tc.cert, cert)
			before := p.wl.writeCount()
			wantRenewal := func(generation int) {
				t.Helper()
				for range 2 {
					if err := tc.apply(ctx, wl); err == nil || !strings.Contains(err.Error(), "Waiting") {
						t.Fatalf("accepted a Ready upload without issuance: %v", err)
					}
				}
				if p.wl.writeCount() != before+generation || condition(cert, "Issuing") != "True" || condition(cert, "Ready") != "True" ||
					intAt(cond(cert, "Issuing"), "observedGeneration") != generation || len(dig(cert, "status", "conditions").([]any)) != 2 ||
					str(p.wl.obj(path), "data", "tls.crt") != b64("upload") || str(p.wl.obj(path), "data", "tls.key") != b64("key") {
					t.Fatalf("expected one renewal for generation %d and the original keypair: %+v", generation, cert)
				}
			}
			wantRenewal(1)
			cond(cert, "Issuing")["status"] = "False"
			if err := tc.apply(ctx, wl); err == nil || p.wl.writeCount() != before+1 {
				t.Fatalf("did not respect the failed request's backoff: %v", err)
			}
			// Ready follows the new issuer, but Issuing still reports the old failure.
			tls := x.in.Spec.ObjectStore.TLS
			if tc.namespace == FeatureRegistry {
				tls = x.in.Spec.Registry.TLS
			}
			tls.IssuerRef.Name = "next"
			cert["spec"].(map[string]any)["issuerRef"] = tls.IssuerRef.values()
			cert["metadata"] = map[string]any{"generation": 2, "resourceVersion": "2"}
			cond(cert, "Ready")["observedGeneration"] = 2
			wantRenewal(2)
			p.wl.put(path, map[string]any{"data": map[string]any{"tls.crt": b64("issued"), "tls.key": b64("new")}})
			cert["status"] = map[string]any{"revision": 1, "conditions": []any{cond(cert, "Ready")}}
			if err := tc.apply(ctx, wl); err != nil || p.wl.writeCount() != before+2 {
				t.Fatalf("after issuance: %v", err)
			}
		})
	}
}

// Leaving acme deletes the solver token Secret (storeTLSPreSync); upload rewrites the gateway's TLS Secret on every
// apply after the sync, even one that was cert-manager's Opaque Secret (storeTLSPostSync is unconditional in upload).
func TestStoreTLSLeavingAcmeAndUploadRewrite(t *testing.T) {
	now := time.Now()
	overrideCurrent(t, Embedded{SHA256: "store-bom", BOM: storeRunFixture(t)})
	p := newPlatform(t, RunApply)
	p.r.CertificateKeys = testCertKeys(t)
	in0 := storeRunInstallation(t)
	cert := storeGatewayCert(t, in0, now)
	p.mutate(func(_ *Run, in *Installation, sec *Secrets) {
		in.Spec.ObjectStore = in0.Spec.ObjectStore
		in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
		if sec.Certificates == nil {
			sec.Certificates = map[string]*OperatorCertificate{}
		}
		sec.Certificates[CertStore] = cert
	})
	run, in, sec := p.state.snapshot()
	x := &acq{run: run, in: in, sec: sec, r: p.r, j: p.job, runID: run.ID, lost: func() bool { return false }}
	seed := p.wl
	seed.put("/api/v1/namespaces/platform-edge/secrets/s3-acme-cloudflare", map[string]any{"data": map[string]any{"api-token": b64("cf-token-0123456789abcdef")}})
	seed.put("/api/v1/namespaces/platform-edge/secrets/edge.tls", map[string]any{"type": "Opaque", "data": map[string]any{"tls.crt": b64("old"), "tls.key": b64("old")}})
	wl := tlsTestClient(t, seed)
	x.bom = storeRunFixture(t)
	if err := x.storeTLSPreSync(context.Background(), wl); err != nil {
		t.Fatal(err)
	}
	if seed.obj("/api/v1/namespaces/platform-edge/secrets/s3-acme-cloudflare") != nil {
		t.Fatal("solver token Secret not deleted on leaving acme")
	}
	if err := x.storeTLSPostSync(context.Background(), wl); err != nil {
		t.Fatal(err)
	}
	got := seed.obj("/api/v1/namespaces/platform-edge/secrets/edge.tls")
	if got == nil || str(got, "type") != "kubernetes.io/tls" {
		t.Fatalf("TLS Secret not rewritten: %v", got)
	}
	crt, _ := decodeB64(str(got, "data", "tls.crt"))
	if !strings.Contains(crt, "BEGIN CERTIFICATE") {
		t.Fatal("TLS Secret not rewritten from the stored certificate")
	}
}

// The plan row object-store-tls shows the mode change and the CA sum, and none when settings agree.
func TestStoreTLSPlanRow(t *testing.T) {
	in := storeRunInstallation(t)
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}
	in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSInternal, TLSCASum: "abcdef0123456789"}
	rows := in.storeTLSChanges()
	if len(rows) != 1 || rows[0].Name != "object-store-tls" || rows[0].From != "internal" || rows[0].To != "acme-dns-cloudflare" || !strings.Contains(rows[0].Impact, "abcdef012345") {
		t.Fatalf("mode change row: %+v", rows)
	}
	in.Status.ObjectStore.TLSMode = StoreTLSACMEDnsCF
	in.Status.ObjectStore.TLSCASum = ""
	if rows := in.storeTLSChanges(); len(rows) != 0 {
		t.Fatalf("agreed settings: %+v", rows)
	}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSInternal}
	in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSInternal}
	if rows := in.storeTLSChanges(); len(rows) != 1 || rows[0].To != "internal CA" {
		t.Fatalf("missing CA row: %+v", rows)
	}
}

// The switch for pages from buckets is a plan row while the gateway was not given it, in both directions. A store from
// before the field has no row.
func TestStorePagesPlanRow(t *testing.T) {
	in := storeRunInstallation(t)
	if rows := in.storePagesChanges(); rows != nil {
		t.Fatalf("a store that was never built: %+v", rows)
	}
	in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSInternal, TLSCA: "RECORDED"}
	if rows := in.storePagesChanges(); rows != nil {
		t.Fatalf("a store from before the field: %+v", rows)
	}
	in.Status.ObjectStore.PagesChanging = true
	if rows := in.storePagesChanges(); len(rows) != 1 || rows[0].From != "not known" || rows[0].To != "with cookies" || !strings.Contains(rows[0].Impact, "has not finished with the gateway") {
		t.Fatalf("a run ended before the gateway settled: %+v", rows)
	}
	in.Status.ObjectStore.PagesChanging = false
	for _, on := range []bool{true, false} {
		in.Spec.ObjectStore.PagesWithoutCookies, in.Status.ObjectStore.PagesWithoutCookies = on, !on
		rows, to := in.storePagesChanges(), "with cookies"
		if on {
			to = "without cookies"
		}
		if len(rows) != 1 || rows[0].Name != "object-store-pages" || rows[0].To != to || !strings.Contains(rows[0].Impact, "one after the other") {
			t.Fatalf("to %v: %+v", on, rows)
		}
	}
}

// What the gateway has is recorded with the gateway's own wave: a run that ends later leaves the record right, and one that
// ends before the gateway settled leaves "not known". So the settings taken back are a row of the plan either way, and the
// next apply gives the gateway the old value again.
func TestStorePagesRecordedWithTheGateway(t *testing.T) {
	b := storeRunFixture(t)
	last := *comp(t, b, ClusterWorkload, "mariadb-operator") // in a wave after the gateway's, as in the BOM
	last.Wave = comp(t, b, ClusterWorkload, servicesGateway).Wave + 1
	b.Components = append(slices.DeleteFunc(b.Components, func(c Component) bool { return c.Name == last.Name }), last)
	comp(t, b, ClusterWorkload, servicesGateway).Chart.Version = storePagesChart
	p := storeTLSPlatform(t, b, &StoreTLS{Mode: StoreTLSInternal}, nil, "")
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.Databases = withMariaDB() })
	held, argo := "", p.seed.argo
	p.seed.argo = func(app map[string]any) map[string]map[string]any {
		if str(app, "metadata", "name") == ClusterName+"-"+held {
			app["status"].(map[string]any)["health"] = map[string]any{"status": "Progressing"}
		}
		return argo(app)
	}
	complete := func(what string) {
		t.Helper()
		p.upTo(stageWorkloadPlatform)
		if end := p.until(30); end != "complete" {
			t.Fatalf("%s: %s: %+v", what, end, p.stage(stageWorkloadPlatform))
		}
	}
	live := func() any {
		return dig(p.seed.obj(appsPath+ClusterName+"-"+servicesGateway), "spec", "source", "helm", "valuesObject", "s3", "pagesWithoutCookies")
	}
	row := func() *PlanChange {
		t.Helper()
		_, in, _ := p.state.snapshot()
		plan, err := PlanFor(in, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range plan.Changes {
			if c.Name == "object-store-pages" {
				return &c
			}
		}
		return nil
	}
	set := func(on bool) {
		p.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Spec.ObjectStore.PagesWithoutCookies = on })
	}
	complete("the first apply")
	if row() != nil {
		t.Fatalf("a row for a store that agrees: %+v", row())
	}
	for _, tc := range []struct {
		held, from string
		recorded   ObjectStoreStatus
	}{
		{last.Name, "without cookies", ObjectStoreStatus{PagesWithoutCookies: true}},
		{servicesGateway, "not known", ObjectStoreStatus{PagesChanging: true}},
	} {
		set(true)
		held = tc.held
		p.start(t, "", "")
		p.upTo(stageWorkloadPlatform)
		for range 10 {
			p.once()
		}
		if s := p.stage(stageWorkloadPlatform); !strings.Contains(s.Message, "Waiting for "+ClusterName+"-"+tc.held) || live() != true {
			t.Fatalf("%s held: the gateway has %v, stage %+v", tc.held, live(), s)
		}
		p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.CancelRequested = true })
		p.once()
		_, in, _ := p.state.snapshot()
		if got := in.Status.ObjectStore; got == nil || got.PagesWithoutCookies != tc.recorded.PagesWithoutCookies || got.PagesChanging != tc.recorded.PagesChanging {
			t.Fatalf("%s held, cancelled: recorded %+v", tc.held, got)
		}
		set(false)
		if r := row(); r == nil || r.From != tc.from || r.To != "with cookies" {
			t.Fatalf("%s held, cancelled, set back: the plan's row %+v", tc.held, r)
		}
		held = ""
		p.start(t, "", "")
		complete("the apply after " + tc.held)
		if live() != nil || row() != nil {
			t.Fatalf("after the apply the gateway has %v, the plan %+v", live(), row())
		}
	}
}

// The portal's admin path and the rustfs row trust the operator's caCert when set, else in internal mode the CA a
// run recorded: without it the register stage cannot verify a gateway the platform certified itself.
func TestStoreTrustBundle(t *testing.T) {
	in := &Installation{}
	in.Spec.ObjectStore = &ObjectStoreSpec{Enabled: true}
	if got := in.storeTrustBundle(); got != "" {
		t.Fatalf("no CA recorded yet: %q", got)
	}
	in.Status.ObjectStore = &ObjectStoreStatus{TLSMode: StoreTLSInternal, TLSCA: "RECORDED"}
	if got := in.storeTrustBundle(); got != "RECORDED" {
		t.Fatalf("internal mode: %q", got)
	}
	in.Spec.ObjectStore.CACert = "OPERATOR"
	if got := in.storeTrustBundle(); got != "OPERATOR" {
		t.Fatalf("operator caCert wins: %q", got)
	}
	in.Spec.ObjectStore.CACert = ""
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	if got := in.storeTrustBundle(); got != "" {
		t.Fatalf("upload mode trusts the system roots: %q", got)
	}
}
