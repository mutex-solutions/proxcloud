package platformlife

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

type vaultTLSFixture struct {
	*diskFixture
	secret, policy, binding map[string]any
	writes                  int
}

func (f *vaultTLSFixture) GetClusterScoped(_ context.Context, _, _, kind, _ string) (map[string]any, error) {
	if kind == "validatingadmissionpolicies" {
		return f.policy, nil
	}
	return f.binding, nil
}
func (f *vaultTLSFixture) DryRunMergePatchCore(_ context.Context, kind, ns, name string, patch map[string]any) error {
	if kind != "secrets" || ns != FeatureVault || name != str(f.secret, "metadata", "name") || str(patch, "metadata", "labels", "installation") != "invalid" || f.mode == "no enforcement" {
		return nil
	}
	if f.mode == "unrelated denial" {
		return &kamajik8s.APIError{Status: 403, Message: "not allowed"}
	}
	return &kamajik8s.APIError{Status: 422, Message: fmt.Sprintf("ValidatingAdmissionPolicy '%s' with binding '%s' denied request: Vault certificate ownership mismatch", str(f.policy, "metadata", "name"), str(f.binding, "metadata", "name"))}
}
func (f *vaultTLSFixture) GetCR(_ context.Context, _, _, kind, _, _ string) (map[string]any, error) {
	if kind == f.mode {
		return map[string]any{}, nil
	}
	return nil, nil
}
func (f *vaultTLSFixture) GetCore(_ context.Context, _, _, name string) (map[string]any, error) {
	if name == f.mode {
		return map[string]any{}, nil
	}
	if name != str(f.secret, "metadata", "name") {
		return nil, nil
	}
	return cloneValues(f.secret), nil
}
func (f *vaultTLSFixture) CreateManagedObject(_ context.Context, obj map[string]any) (map[string]any, error) {
	switch obj["kind"] {
	case "ValidatingAdmissionPolicy":
		f.policy = cloneValues(obj)
	case "ValidatingAdmissionPolicyBinding":
		f.binding = cloneValues(obj)
	case "Secret":
		f.posts++
		if f.secret != nil || str(obj, "data", "tls.key") != "" || str(obj, "data", "tls.crt") != "" || str(obj, "data", "api-token") != "" {
			return nil, ErrVaultTLS
		}
		meta := obj["metadata"].(map[string]any)
		meta["resourceVersion"], meta["uid"] = "1", diskPVC
		f.secret = cloneValues(obj)
	default:
		return nil, ErrVaultTLS
	}
	return obj, nil
}
func (f *vaultTLSFixture) ReplaceCore(_ context.Context, kind string, obj map[string]any) error {
	if kind != "secrets" || str(obj, "metadata", "uid") != diskPVC || str(obj, "metadata", "resourceVersion") != str(f.secret, "metadata", "resourceVersion") {
		return ErrVaultTLS
	}
	f.writes++
	f.secret = cloneValues(obj)
	f.secret["metadata"].(map[string]any)["resourceVersion"] = fmt.Sprint(f.writes + 1)
	return nil
}

func TestVaultCertificateUpload(t *testing.T) {
	f := &vaultTLSFixture{diskFixture: newDiskFixture(t)}
	in, s := f.in, Store{Keys: testCertKeys(t)}
	v, now := in.Spec.Vault, time.Now().UTC().Truncate(time.Second)
	v.Enabled = false
	host, ok := in.CertificateDomain(CertVault)
	if !ok || host != v.Host {
		t.Fatal("the first upload needs the draft's host")
	}
	v.Host = "*.example.org"
	if _, ok := in.CertificateDomain(CertVault); ok {
		t.Fatal("wildcard in draft")
	}
	v.Host, v.Enabled, v.TLS = host, true, &StoreTLS{Mode: StoreTLSUpload}
	issuer := newTestIssuer(t)
	publicRoots = x509.NewCertPool()
	publicRoots.AddCert(issuer.cert)
	t.Cleanup(func() { publicRoots = nil })
	seal := func(ca *testIssuer, name string) (*OperatorCertificate, error) {
		chain, key := ca.issue(t, []string{name}, now.Add(-time.Hour), now.Add(storeCertRenewWarn), false)
		return SealCertificate(s.Keys, in.ID, CertVault, host, chain, key, now)
	}
	if _, err := seal(newTestIssuer(t), host); err == nil || !strings.Contains(err.Error(), "not publicly trusted") {
		t.Fatal("accepted private CA")
	}
	if _, err := seal(issuer, "*."+host); err == nil {
		t.Fatal("accepted certificate for subdomains only")
	}
	c, err := seal(issuer, host)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Open(s.Keys, in.ID, CertRegistry); err == nil {
		t.Fatal("opened Vault certificate for a different use")
	}
	sec := &Secrets{ID: in.ID, Certificates: map[string]*OperatorCertificate{CertVault: c}}
	if len(in.VaultTLSProblems(nil, now)) == 0 || len(in.VaultTLSProblems(sec, now)) != 0 {
		t.Fatal("upload readiness did not depend on the Vault certificate")
	}
	pf := Preflight{Certificates: sec.Certificates}
	if pf.vaultTLSCheck(t.Context(), in, now).Status != CheckWarn || pf.vaultTLSCheck(t.Context(), in, now.Add(-time.Second)).Status != CheckOK {
		t.Fatal("expected a warning starting 30 days before expiry")
	}
	if m := pf.vaultTLSCheck(t.Context(), in, now).Message; !strings.Contains(m, "only after enroll-native with a new tlsSecret name") {
		t.Fatalf("the warning must say how the edge gets the renewed certificate: %s", m)
	}
	stage := func(next *Secrets, write bool) error { return s.stageVaultTLS(t.Context(), f, in, next, write) }
	f.mode = "replace namespace"
	if stage(sec, true) == nil || f.posts != 1 || f.writes != 0 || str(f.secret, "data", "tls.key") != "" {
		t.Fatal("posted a credential or populated an empty reservation in a replacement namespace")
	}
	f = &vaultTLSFixture{diskFixture: newDiskFixture(t)}
	if stage(sec, false) == nil || f.writes != 0 || stage(sec, true) != nil || stage(sec, false) != nil || f.writes != 1 || f.secret["type"] != "kubernetes.io/tls" || str(f.secret, "metadata", "name") != "bao-"+in.ID+"-public-tls" {
		t.Fatal("upload did not create a single public certificate source")
	}
	replacement, err := seal(issuer, host)
	if err != nil {
		t.Fatal(err)
	}
	next := &Secrets{ID: in.ID, Certificates: map[string]*OperatorCertificate{CertVault: replacement}}
	if stage(next, false) == nil || stage(next, true) != nil || f.writes != 2 {
		t.Fatal("rotation requires an explicit PUT")
	}
	meta := f.secret["metadata"].(map[string]any)
	meta["uid"] = diskClass
	if stage(sec, true) == nil || stage(next, false) == nil || f.writes != 2 {
		t.Fatal("adopted a copied Secret under a different UID")
	}
	meta["uid"] = diskPVC
	f.secret["data"] = map[string]any{"other": "foreign"}
	if stage(sec, true) == nil || f.writes != 2 {
		t.Fatal("replaced a foreign Secret")
	}
}

// The operator names the staged Secret in publicCertificateSecret. The edge
// serves a renewed certificate from the next bundle, not from the old one.
func TestVaultCertificateReachesEdge(t *testing.T) {
	in, sec, seed, wl := nativeSite(t)
	f, s := &vaultTLSFixture{diskFixture: newDiskFixture(t)}, Store{Keys: testCertKeys(t)}
	in.Status.Vault.Onboarding = VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, Phase: vaultRunning}
	in.Spec.Vault.TLS = &StoreTLS{Mode: StoreTLSUpload}
	source, bundle := "bao-"+in.ID+"-public-tls", in.Spec.Vault.Native.TLSSecret
	in.Spec.Vault.Native.PublicCertificateSecret = source
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	issuer, now := newTestIssuer(t), time.Now()
	publicRoots = x509.NewCertPool()
	publicRoots.AddCert(issuer.cert)
	t.Cleanup(func() { publicRoots = nil })
	b, _ := Current()
	seedClient, wlClient := RollClients(t.Context(), in, sec)
	served := map[string]string{}
	for _, name := range []string{bundle, "next-edge-bundle"} {
		chain, key := issuer.issue(t, []string{in.Spec.Vault.Host}, now.Add(-time.Hour), now.Add(90*24*time.Hour), false)
		c, err := SealCertificate(s.Keys, in.ID, CertVault, in.Spec.Vault.Host, chain, key, now)
		if err != nil {
			t.Fatal(err)
		}
		sec.Certificates = map[string]*OperatorCertificate{CertVault: c}
		if err := s.stageVaultTLS(t.Context(), f, in, sec, true); err != nil {
			t.Fatal(err)
		}
		wl.put("/api/v1/namespaces/vault/secrets/"+source, f.secret)
		if _, err := enrollNativeEdge(t.Context(), in, b.BOM, seedClient, wlClient, name, "", nil, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		served[name] = chain
		syncNativeApp(seed.obj(appsPath + applicationName(*b.Feature(FeatureVault))))
	}
	for name, chain := range served {
		if data, err := wlClient.GetSecretData(t.Context(), FeatureVault, name); err != nil || !strings.Contains(string(data["public.pem"]), strings.TrimSpace(chain)) {
			t.Fatal("bundle without the staged certificate", name, err)
		}
	}
}

func TestVaultDNSCertificate(t *testing.T) {
	f := &vaultTLSFixture{diskFixture: newDiskFixture(t)}
	in, s := f.in, Store{Keys: testCertKeys(t)}
	sec := &Secrets{ID: in.ID, StoreACME: &StoreACME{CloudflareToken: "not for vault"}}
	if pf := (Preflight{}).vaultTLSCheck(t.Context(), in, time.Now()); pf != nil {
		t.Fatal("private Vault acquired a public TLS check")
	}
	for _, bad := range []StoreTLS{{Mode: StoreTLSInternal}, {Mode: StoreTLSACMEDnsCF}, {Mode: StoreTLSUpload, ACMEEmail: "ops@example.org"}} {
		if vaultTLSProblem(&bad) == "" {
			t.Fatal("accepted invalid public TLS mode or contact")
		}
	}
	in.Spec.Vault.TLS = &StoreTLS{Mode: StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}
	if len(in.VaultTLSProblems(sec, time.Now())) == 0 {
		t.Fatal("borrowed another service's credential")
	}
	token := strings.Repeat("x", MinCloudflareToken)
	if sec.sealVaultACME(nil, token) == nil || sec.sealVaultACME(s.Keys, token) != nil {
		t.Fatal("DNS credential key handling")
	}
	if raw, _ := json.Marshal(sec); strings.Contains(string(raw), token) {
		t.Fatal("unsealed token")
	}
	other := *sec
	other.ID = "pi-aaaaaaaa"
	if _, err := other.vaultTLSData(s.Keys, StoreTLSACMEDnsCF); err == nil {
		t.Fatal("token opened for another installation")
	}
	in.Status.Vault.Onboarding.NamespaceUID = diskClass
	if s.stageVaultTLS(t.Context(), f, in, sec, true) == nil || f.writes != 0 {
		t.Fatal("wrote solver credential to a foreign namespace")
	}
	in.Status.Vault.Onboarding.NamespaceUID = diskNS
	f.mode = "issuers"
	if s.stageVaultTLS(t.Context(), f, in, sec, true) == nil || f.policy != nil || f.posts != 0 {
		t.Fatal("installed a rule over a foreign issuer")
	}
	f.mode = "replace namespace"
	if s.stageVaultTLS(t.Context(), f, in, sec, true) == nil || f.posts != 1 || f.writes != 0 || f.secret["data"] != nil {
		t.Fatal("sent a DNS token to a replacement namespace")
	}
	f = &vaultTLSFixture{diskFixture: newDiskFixture(t)}
	if s.stageVaultTLS(t.Context(), f, in, sec, true) != nil || s.stageVaultTLS(t.Context(), f, in, sec, false) != nil || str(f.secret, "data", "api-token") != base64.StdEncoding.EncodeToString([]byte(token)) {
		t.Fatal("missing solver token")
	}
	for _, mode := range []string{"no enforcement", "unrelated denial", "certificates", "issuers", "bao-" + in.ID + "-acme-account-key", "bao-" + in.ID + "-public-tls"} {
		f.mode = mode
		if s.stageVaultTLS(t.Context(), f, in, sec, false) == nil || f.writes != 1 {
			t.Fatalf("claim allowed despite %s", mode)
		}
	}
	f.mode = ""
	if str(f.policy, "spec", "matchConstraints", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != FeatureVault ||
		str(f.policy, "spec", "failurePolicy") != "Fail" || !reflect.DeepEqual(dig(f.binding, "spec", "validationActions"), []any{"Deny"}) ||
		str(f.binding, "spec", "policyName") != str(f.policy, "metadata", "name") {
		t.Fatal("ACME guard not bound to the Vault namespace")
	}
	raw, _ := json.Marshal(f.policy["spec"])
	for _, target := range []string{diskNS, diskOp, "oldObject.metadata.labels", "system:serviceaccount:cert-manager:cert-manager", "system:serviceaccount:kube-system:" + argoManager, "bao-" + in.ID + "-public-tls", "bao-" + in.ID + "-acme-account-key"} {
		if !strings.Contains(string(raw), target) {
			t.Fatalf("missing admission constraint for %s", target)
		}
	}
	f.policy["spec"] = map[string]any{}
	if s.stageVaultTLS(t.Context(), f, in, sec, true) == nil || f.writes != 1 {
		t.Fatal("accepted a changed admission policy")
	}
	b, input := vaultBOM(t), vaultInput(t)
	input.ID, input.Vault.Host, input.Vault.TLS = in.ID, in.Spec.Vault.Host, in.Spec.Vault.TLS
	for _, bootstrap := range []bool{true, false} {
		input.Vault.Bootstrap = bootstrap
		values, err := vaultChartValues(b, *b.Feature(FeatureVault), input)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(values); strings.Contains(string(raw), token) {
			t.Fatal("credential in chart values")
		}
		kinds := map[string]map[string]any{}
		for _, obj := range helmChart(t, helmBin(t), FeatureVault, vaultChart, FeatureVault, values) {
			kinds[str(obj, "kind")] = obj
		}
		if kinds["Secret"] != nil || bootstrap != (kinds["Certificate"] == nil && kinds["Issuer"] == nil) {
			t.Fatal("unexpected bootstrap or credential render")
		}
		if !bootstrap {
			cert, issuer := kinds["Certificate"], kinds["Issuer"]
			solvers, _ := dig(issuer, "spec", "acme", "solvers").([]any)
			if str(cert, "metadata", "labels", "installation") != in.ID || str(issuer, "metadata", "labels", "installation") != in.ID || str(cert, "spec", "secretTemplate", "labels", "installation") != in.ID ||
				len(solvers) != 1 || dig(solvers[0], "dns01", "cloudflare", "apiTokenSecretRef", "name") != str(f.secret, "metadata", "name") ||
				str(cert, "spec", "secretName") != "bao-"+in.ID+"-public-tls" || str(cert, "spec", "renewBefore") != "720h" ||
				!reflect.DeepEqual(dig(cert, "spec", "dnsNames"), []any{input.Vault.Host}) {
				t.Fatal("certificate does not match staged DNS-01 source or Vault host")
			}
		}
	}
}
