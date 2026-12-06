package platformlife

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// testIssuer is a certificate authority of the tests that issues an operator's certificates.
type testIssuer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test issuer"}, NotBefore: now.Add(-48 * time.Hour), NotAfter: now.AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testIssuer{cert: c, key: key}
}

// issue is a certificate of the issuer for names, valid from notBefore to notAfter (an authority's with ca), and its
// key, both PEM.
func (is *testIssuer) issue(t *testing.T, names []string, notBefore, notAfter time.Time, ca bool) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: ca}
	if ca {
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, is.cert, &key.PublicKey, is.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

func testCertKeys(t *testing.T) *textcrypt.BlobKeys {
	t.Helper()
	k, err := textcrypt.NewBlobKeys("k1", map[string]string{"k1": "0123456789abcdef0123456789abcdef-platform-test"})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// The upload's checks: a certificate for *.<domain> from an issuer is taken; expired, not valid yet, a key of another
// certificate, another name and an authority's certificate as the first are each refused with a sentence that names
// why, and nothing is sealed for them. A sealed certificate opens only for its installation and use.
func TestOperatorCertificateChecks(t *testing.T) {
	const domain = "sbx.example.org"
	now := time.Now()
	is := newTestIssuer(t)
	wild := []string{"*." + domain}
	good, goodKey := is.issue(t, wild, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	_, otherKey := is.issue(t, wild, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	expired, expiredKey := is.issue(t, wild, now.AddDate(-1, 0, 0), now.Add(-24*time.Hour), false)
	early, earlyKey := is.issue(t, wild, now.Add(24*time.Hour), now.AddDate(1, 0, 0), false)
	other, otherNameKey := is.issue(t, []string{"*.other.example.org"}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	apex, apexKey := is.issue(t, []string{domain}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	authority, authorityKey := is.issue(t, wild, now.Add(-time.Hour), now.AddDate(1, 0, 0), true)
	keys := testCertKeys(t)

	for _, c := range []struct{ name, chain, key, want string }{
		{"expired", expired, expiredKey, "expired on"},
		{"not valid yet", early, earlyKey, "not valid before"},
		{"another certificate's key", good, otherKey, "does not belong to the certificate"},
		{"another name", other, otherNameKey, "does not name the hosts under " + domain},
		{"the apex alone", apex, apexKey, "does not name the hosts under " + domain},
		{"an authority's certificate first", authority, authorityKey, "certificate authority's"},
	} {
		_, bundle, refused := CheckOperatorCertificate(c.chain, c.key, domain, now)
		if !strings.Contains(refused, c.want) || bundle != "" {
			t.Errorf("%s: refused %q (bundle %d bytes), want %q", c.name, refused, len(bundle), c.want)
		}
		var why *CertificateRefused
		if sealed, err := SealCertificate(keys, "pi-1", CertSandbox, domain, c.chain, c.key, now); sealed != nil || !asRefused(err, &why) || why.Reason != refused {
			t.Errorf("%s: sealed %v, %v", c.name, sealed != nil, err)
		}
		if strings.Contains(refused, "PRIVATE KEY") || strings.Contains(refused, c.key[40:80]) {
			t.Errorf("%s: the refusal holds the key", c.name)
		}
	}

	c, err := SealCertificate(keys, "pi-1", CertSandbox, domain, good, goodKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if c.DNSNames[0] != "*."+domain || c.KeyType != "ECDSA P-256" || c.Fingerprint == "" || c.Sealed == "" {
		t.Fatalf("the stored certificate: %+v", c.LBCertificate)
	}
	raw, _ := json.Marshal(c)
	if strings.Contains(string(raw), strings.Split(goodKey, "\n")[1]) {
		t.Fatal("the stored record holds the key in clear")
	}
	chain, key, err := c.Open(keys, "pi-1", CertSandbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair([]byte(chain), []byte(key)); err != nil || chain != good {
		t.Fatalf("the opened pair: %v, chain as uploaded %v", err, chain == good)
	}
	if _, _, err := c.Open(keys, "pi-2", CertSandbox); err == nil {
		t.Error("the blob opened for another installation")
	}
	if _, _, err := c.Open(keys, "pi-1", "services"); err == nil {
		t.Error("the blob opened for another use")
	}
	if _, _, err := c.Open(nil, "pi-1", CertSandbox); err == nil {
		t.Error("the blob opened without a key")
	}
	if _, err := SealCertificate(nil, "pi-1", CertSandbox, domain, good, goodKey, now); err != textcrypt.ErrBlobKey {
		t.Errorf("sealed without a key: %v", err)
	}
}

func asRefused(err error, out **CertificateRefused) bool {
	r, ok := err.(*CertificateRefused)
	*out = r
	return ok
}

// tls.mode secret is taken at the save once a certificate for the domain is stored, and refused, with the reason,
// while none is, for another domain and once it expired.
func TestSandboxTLSProblems(t *testing.T) {
	const domain = "sbx.example.org"
	now := time.Now()
	is := newTestIssuer(t)
	good, goodKey := is.issue(t, []string{"*." + domain}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	c, err := SealCertificate(testCertKeys(t), "pi-1", CertSandbox, domain, good, goodKey, now)
	if err != nil {
		t.Fatal(err)
	}
	b := sandboxBOM(t)
	in := validInstallation(t)
	in.Status.BOM = &BOMRef{Release: b.Release, SHA256: b.SHA256}
	in.Spec.Sandbox = sharedSandbox()
	certs := map[string]*OperatorCertificate{CertSandbox: c}
	if got := in.SandboxTLSProblems(nil, now); got != nil {
		t.Fatalf("selfsigned: %v", got)
	}
	in.Spec.Sandbox.TLS = &SandboxTLS{Mode: TLSSecret}
	for _, x := range []struct {
		name   string
		certs  map[string]*OperatorCertificate
		domain string
		at     time.Time
		want   string
	}{
		{"none stored", nil, domain, now, "no certificate of yours is stored"},
		{"stored", certs, domain, now, ""},
		{"another domain", certs, "other.example.org", now, "does not name the hosts under other.example.org"},
		{"ended", certs, domain, now.AddDate(2, 0, 0), "expired on"},
	} {
		in.Spec.Sandbox.Domain = x.domain
		got := strings.Join(in.SandboxTLSProblems(x.certs, x.at), "; ")
		if (x.want == "") != (got == "") || !strings.Contains(got, x.want) {
			t.Errorf("%s: %q, want %q", x.name, got, x.want)
		}
	}
	in.Spec.Sandbox.Domain = domain
	if got := in.SandboxProblems(); len(got) != 0 {
		t.Fatalf("tls.mode secret is refused by SandboxProblems: %v", got)
	}
}

// With tls.mode secret an apply writes the operator's stored certificate and its key into sandbox-proxy's Secret,
// takes the self-signed one out of the record and the status (the Ready card offers no file to trust), and changes
// nothing the proxy's pods are made from: a replacement changes the Secret alone. A stored certificate that expired
// stops the run and the Secret keeps the certificate it serves. Nothing of a key reaches the run, the status or a log.
func TestApplyServesTheOperatorsCertificate(t *testing.T) {
	const domain = "sbx.example.org"
	now := time.Now()
	is := newTestIssuer(t)
	keys := testCertKeys(t)
	p := sandboxPlatform(t, RunApply, sharedSandbox())
	p.r.CertificateKeys = keys
	p.upTo(stageSeedPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("the first build: %s: %+v\n%s", end, p.stage(stageWorkloadPlatform), p.logs)
	}
	secret := func(key string) string {
		raw, _ := base64.StdEncoding.DecodeString(str(p.wl.obj(seedNS+"sandbox-system/secrets/sandbox-proxy-tls"), "data", key))
		return string(raw)
	}
	// What the proxy's pods are made from: every Application's spec on the seed (the sandbox chart's values among them),
	// and every object of the platform cluster but the Secret.
	made := func() string {
		p.seed.mu.Lock()
		p.wl.mu.Lock()
		defer p.seed.mu.Unlock()
		defer p.wl.mu.Unlock()
		out := map[string]any{}
		for path, o := range p.seed.objs {
			if strings.Contains(path, "/applications/") {
				out[path] = o["spec"]
			}
		}
		for path, o := range p.wl.objs {
			if !strings.HasSuffix(path, "/secrets/sandbox-proxy-tls") {
				out[path] = o
			}
		}
		raw, _ := json.Marshal(out)
		return string(raw)
	}
	selfSigned := secret("tls.crt")
	if _, in, _ := p.state.snapshot(); selfSigned == "" || in.Status.Sandbox.Certificate != selfSigned {
		t.Fatal("the first build served no self-signed certificate")
	}
	store := func(chain, key string) *OperatorCertificate {
		t.Helper()
		c, err := SealCertificate(keys, "pi-0a1b2c3d", CertSandbox, domain, chain, key, now)
		if err != nil {
			t.Fatal(err)
		}
		p.mutate(func(_ *Run, in *Installation, sec *Secrets) {
			in.Spec.Sandbox.TLS = &SandboxTLS{Mode: TLSSecret}
			sec.Certificates = map[string]*OperatorCertificate{CertSandbox: c}
		})
		return c
	}
	apply := func() string {
		t.Helper()
		p.again(stageWorkloadPlatform)
		return p.until(30)
	}

	before := made()
	if !strings.Contains(before, `"domain":"`+domain+`"`) {
		t.Fatalf("no Application on the seed holds the sandbox chart's values: %s", before)
	}
	first, firstKey := is.issue(t, []string{"*." + domain, domain}, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
	store(first, firstKey)
	if end := apply(); end != "complete" {
		t.Fatalf("the apply with the operator's certificate: %s: %+v\n%s", end, p.stage(stageWorkloadPlatform), p.logs)
	}
	if secret("tls.crt") != first || secret("tls.key") != firstKey {
		t.Fatal("the Secret does not hold the operator's certificate and key")
	}
	if pair, err := tls.X509KeyPair([]byte(secret("tls.crt")), []byte(secret("tls.key"))); err != nil || len(pair.Certificate) != 1 {
		t.Fatalf("the Secret's pair: %v", err)
	}
	_, in, sec := p.state.snapshot()
	if sec.SandboxTLSCert != "" || sec.SandboxTLSKey != "" || in.Status.Sandbox.Certificate != "" {
		t.Fatal("the self-signed certificate stays in the record or the status")
	}
	if got := made(); got != before {
		t.Fatalf("the switch changed more than the Secret:\n%s\n%s", before, got)
	}

	// A replacement: the Secret changes, and nothing else.
	second, secondKey := is.issue(t, []string{"*." + domain}, now.Add(-time.Hour), now.AddDate(2, 0, 0), false)
	store(second, secondKey)
	if end := apply(); end != "complete" {
		t.Fatalf("the replacement: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	if secret("tls.crt") != second || secret("tls.key") != secondKey {
		t.Fatal("the replacement did not reach the Secret")
	}
	if got := made(); got != before {
		t.Fatalf("the replacement changed more than the Secret:\n%s\n%s", before, got)
	}

	// A stored certificate that ended since its upload: the run stops and the proxy keeps the one it serves.
	c := store(second, secondKey)
	ended := *c
	ended.NotAfter = now.Add(-time.Minute)
	p.mutate(func(_ *Run, _ *Installation, sec *Secrets) { sec.Certificates[CertSandbox] = &ended })
	if end := apply(); end == "complete" || !strings.Contains(p.stage(stageWorkloadPlatform).Message, "expired on") {
		t.Fatalf("an ended certificate: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	if secret("tls.crt") != second {
		t.Fatal("the refused certificate replaced the served one")
	}
	p.leaks(t, firstKey[40:100], secondKey[40:100])
}
