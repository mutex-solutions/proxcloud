package platformlife

// certificate.go — an operator's own certificate for a part of the platform that ends TLS, stored per use: CertSandbox
// is sandbox-proxy's wildcard (spec.sandbox.tls.mode secret). PUT …/certificates/{use} stores one
// (internal/platform/admin/platform_cert.go); a run writes it into the Secret its part mounts.
//
// The check is pve.CheckLBCertificate (size, PEM, the chain's order and signatures, the key's kind and that it belongs
// to the first certificate) and three refusals that function leaves to a warning or does not make: the certificate is
// expired or not valid yet, the first certificate is an authority's (0.12.0-rc.2 served an authority's certificate on
// sandbox-proxy, and strict clients refused it), and it does not name a host under the domain. A refused upload
// changes nothing: the stored certificate, and the one a run wrote into the cluster, stay.
//
// The chain and the key are sealed together with the portal's encryption key (textcrypt.BlobKeys), bound to the
// installation, the use and the certificate's fingerprint: a blob copied to another record or use does not open. What
// the certificate says (pve.LBCertificate) is public and is in the installation's answer; the key is in no answer, no
// log line and no audit entry, and outside the record only in the Secret a run writes.

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// CertSandbox is the use of sandbox-proxy's certificate: *.<spec.sandbox.domain>.
const CertSandbox = "sandbox"

// CertFunctionsPublic is the operator wildcard of the public function proxy.
const CertFunctionsPublic = "functions-public"

// CertStore is the use of the services gateway's certificate: the exact host spec.objectStore.host (s3.<site>).
const CertStore = "s3-gateway"

// CertVault covers spec.vault.host on the public edge, never the private API.
const CertVault = FeatureVault

// ErrNoCertificateKey: the portal has no blob key (textcrypt.NewBlobKeys) to seal a certificate with.
var ErrNoCertificateKey = errors.New("the data encryption key (PROXCLOUD_ENCRYPTION_DEFAULT_KEY) is missing or shorter than 32 characters, so no certificate is stored")

// OperatorCertificate is a stored certificate of the operator's. Sealed is never part of an answer.
type OperatorCertificate struct {
	pve.LBCertificate
	KeyID      string    `json:"keyId"`  // the portal key the blob is sealed with (public)
	Sealed     string    `json:"sealed"` // base64 of the sealed chain and key
	UploadedAt time.Time `json:"uploadedAt"`
	UploadedBy string    `json:"uploadedBy,omitempty"`
}

// CertificateRefused is an upload the checks refused; Reason is for the operator and holds nothing of the key.
type CertificateRefused struct{ Reason string }

func (e *CertificateRefused) Error() string { return e.Reason }

// CertificateOf is the stored certificate of use; nil when sec is nil or holds none.
func (sec *Secrets) CertificateOf(use string) *OperatorCertificate {
	if sec == nil {
		return nil
	}
	return sec.Certificates[use]
}

// CertificateDomain is the domain the certificate of use must cover, and whether the installation names one.
func (in *Installation) CertificateDomain(use string) (domain string, ok bool) {
	if use == CertSandbox && in.Spec.sandboxMode() != "" && in.Spec.Sandbox.Domain != "" {
		return in.Spec.Sandbox.Domain, true
	}
	if edge := in.Spec.PublicEdge(); use == CertFunctionsPublic && edge != nil && edge.Domain != "" {
		return edge.Domain, true
	}
	if use == CertStore && in.Spec.ObjectStore.enabled() && in.Spec.ObjectStore.Host != "" {
		return in.Spec.ObjectStore.Host, true
	}
	// Also of a block that is not enabled yet: without a Cloudflare token the certificate comes before the save that turns
	// the registry on. A save does not check the host of such a block, so it is checked here.
	if r := in.Spec.Registry; use == CertRegistry && r != nil && registryHostOK(r.Host) {
		return r.Host, true
	}
	if v := in.Spec.Vault; use == CertVault && v != nil && len(v.Host) <= 253 && vaultHost.MatchString(v.Host) {
		return v.Host, true
	}
	return "", false
}

// certificateRefusal is why a certificate that says info cannot serve the hosts under domain at now ("" when it can).
// exact: domain is one host to verify as it stands, not the parent of a wildcard (the gateway's s3.<site>).
func certificateRefusal(info pve.LBCertificate, domain string, exact bool, now time.Time) string {
	if why := info.Unfit(now); why != "" {
		return why
	}
	leaf := &x509.Certificate{DNSNames: info.DNSNames}
	switch {
	case exact && leaf.VerifyHostname(domain) != nil:
		return "The certificate does not name " + domain + ": it must hold " + domain + " as a subject alternative name"
	case !exact && leaf.VerifyHostname("x."+domain) != nil:
		return "The certificate does not name the hosts under " + domain + ": it must hold *." + domain + " as a subject alternative name"
	}
	return ""
}

// CheckOperatorCertificate checks an upload of chainPEM (the server's certificate, then its intermediates) and keyPEM
// for the hosts under domain. It answers what the certificate says and the bundle to seal (chain, then key), or why
// it is refused.
func CheckOperatorCertificate(chainPEM, keyPEM, domain string, now time.Time) (info pve.LBCertificate, bundle, refused string) {
	return checkOperatorCertificateFor(chainPEM, keyPEM, domain, false, now)
}

// checkOperatorCertificateFor is CheckOperatorCertificate with exact: the certificate must name domain itself rather
// than cover the hosts under it (CertStore: s3.<site>).
func checkOperatorCertificateFor(chainPEM, keyPEM, domain string, exact bool, now time.Time) (info pve.LBCertificate, bundle, refused string) {
	info, bundle, _, refused = pve.CheckLBCertificate(chainPEM, keyPEM, now)
	if refused != "" {
		return info, "", refused
	}
	if refused = certificateRefusal(info, domain, exact, now); refused != "" {
		return info, "", refused
	}
	return info, bundle, ""
}

func certificateAAD(installationID, use, fingerprint string) []byte {
	return []byte("platform-certificate\x00" + installationID + "\x00" + use + "\x00" + fingerprint)
}

// SealCertificate checks an upload and seals it for installationID and use. A refusal is a *CertificateRefused;
// textcrypt.ErrBlobKey when keys cannot seal.
func SealCertificate(keys *textcrypt.BlobKeys, installationID, use, domain, chainPEM, keyPEM string, now time.Time) (*OperatorCertificate, error) {
	info, bundle, refused := checkOperatorCertificateFor(chainPEM, keyPEM, domain, use == CertStore || use == CertRegistry || use == CertVault, now)
	if refused == "" && use == CertFunctionsPublic {
		refused = publicWildcardProblem(info.DNSNames, domain)
	}
	if refused == "" && (use == CertRegistry || use == CertVault || use == CertFunctionsPublic) {
		refused = notPublic(bundle, now)
	}
	if refused != "" {
		return nil, &CertificateRefused{Reason: refused}
	}
	keyID, blob, err := keys.Seal([]byte(bundle), certificateAAD(installationID, use, info.Fingerprint))
	if err != nil {
		return nil, err
	}
	return &OperatorCertificate{LBCertificate: info, KeyID: keyID, Sealed: base64.StdEncoding.EncodeToString(blob), UploadedAt: now.UTC()}, nil
}

// Open answers the certificate's chain and its key as PEM, the two files of a kubernetes.io/tls Secret. It fails
// closed: without the key, or for a blob that is not this installation's and use's.
func (c *OperatorCertificate) Open(keys *textcrypt.BlobKeys, installationID, use string) (chainPEM, keyPEM string, err error) {
	blob, err := base64.StdEncoding.DecodeString(c.Sealed)
	if err != nil {
		return "", "", textcrypt.ErrBlob
	}
	plain, err := keys.Open(c.KeyID, blob, certificateAAD(installationID, use, c.Fingerprint))
	if err != nil {
		return "", "", err
	}
	var chain, key strings.Builder
	for rest := plain; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type == "CERTIFICATE" {
			_ = pem.Encode(&chain, b)
		} else {
			_ = pem.Encode(&key, b)
		}
	}
	if chain.Len() == 0 || key.Len() == 0 {
		return "", "", errors.New("the stored certificate holds no chain or no key")
	}
	return chain.String(), key.String(), nil
}

// SandboxTLSProblems is why the settings cannot serve sandboxes with the operator's certificate (tls.mode secret)
// that certs hold (Secrets.Certificates), or nil. The save, the Check's spec row and the run ask it.
func (in *Installation) SandboxTLSProblems(certs map[string]*OperatorCertificate, now time.Time) []string {
	sb := in.Spec.Sandbox
	if in.Spec.sandboxMode() == "" || sb.TLS == nil || sb.TLS.Mode != TLSSecret {
		return nil
	}
	c := certs[CertSandbox]
	if c == nil {
		return []string{"spec.sandbox.tls.mode secret: no certificate of yours is stored for the sandboxes. Upload one for *." + sb.Domain +
			" (PUT …/certificates/" + CertSandbox + "), then save tls.mode secret"}
	}
	if why := certificateRefusal(c.LBCertificate, sb.Domain, false, now); why != "" {
		return []string{fmt.Sprintf("spec.sandbox.tls.mode secret: the stored certificate (%s) cannot serve the sandboxes. %s", c.Fingerprint[:min(12, len(c.Fingerprint))], why)}
	}
	return nil
}

// Store TLS certificate sources (spec.objectStore.tls.mode).
const (
	StoreTLSInternal      = "internal"
	StoreTLSUpload        = "upload"
	StoreTLSIssuer        = "issuer"
	StoreTLSACMEDnsCF     = "acme-dns-cloudflare"
	StoreTLSSecretDefault = "s3-gateway-tls"
)

// IssuerRef names a cert-manager issuer on the platform cluster. An Issuer is in the Certificate's namespace.
type IssuerRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// StoreTLS is the certificate source of the S3 gateway, registry or Vault edge. Only the gateway offers internal.
type StoreTLS struct {
	Mode      string    `json:"mode,omitempty"`
	ACMEEmail string    `json:"acmeEmail,omitempty"`
	IssuerRef IssuerRef `json:"issuerRef,omitzero"`
}

func (t *StoreTLS) issuerRef() IssuerRef {
	if t == nil || t.Mode != StoreTLSIssuer {
		return IssuerRef{}
	}
	return t.IssuerRef
}

func (ref IssuerRef) values() map[string]any {
	return map[string]any{"kind": ref.Kind, "name": ref.Name}
}

func (ref IssuerRef) source(mode string) string {
	if mode == StoreTLSIssuer {
		return ref.Kind + "/" + ref.Name
	}
	return mode
}

// A Ready condition from before the switch is not proof that the new issuer has signed anything.
func (ref IssuerRef) ready(cert map[string]any, secret string) bool {
	ready := cond(cert, "Ready")
	seen := intAt(ready, "observedGeneration")
	return str(cert, "spec", "issuerRef", "kind") == ref.Kind && str(cert, "spec", "issuerRef", "name") == ref.Name &&
		str(cert, "spec", "secretName") == secret && str(ready, "status") == "True" &&
		seen > 0 && seen == intAt(cert, "metadata", "generation")
}

// cert-manager sets status.revision only after it writes the signed certificate to the serving Secret.
// A matching upload can be Ready before the first issuance, with no revision at all.
func (ref IssuerRef) issued(cert map[string]any, secret string) bool {
	return ref.ready(cert, secret) && intAt(cert, "status", "revision") > 0
}

func (ref IssuerRef) waitCertificate(ctx context.Context, wl *kamajik8s.Client, ns, name, secret string) error {
	cert, err := wl.GetCR(ctx, "cert-manager.io", "v1", "certificates", ns, name)
	if err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	if ref.issued(cert, secret) {
		return nil
	}
	if !ref.ready(cert, secret) {
		return waiting(CodeComponentUnhealthy, "Waiting for Certificate %s/%s from %s/%s to be Ready. %s", ns, name, ref.Kind, ref.Name, clip(str(cond(cert, "Ready"), "message")))
	}
	// As in cmctl renew, leave the live keypair in place. A previous issuer's failure can outlast
	// a change of issuer. Keep an active request or the current generation's failure backoff.
	generation := intAt(cert, "metadata", "generation")
	issuing := cond(cert, "Issuing")
	seen := intAt(issuing, "observedGeneration")
	if issuing == nil || str(issuing, "status") == "False" && seen > 0 && seen < generation {
		conditions, _ := dig(cert, "status", "conditions").([]any)
		if issuing == nil {
			issuing = map[string]any{"type": "Issuing"}
			conditions = append(conditions, issuing)
		}
		issuing["status"], issuing["reason"] = "True", "ManuallyTriggered"
		issuing["message"] = "Replacing an uploaded certificate"
		issuing["observedGeneration"] = generation
		issuing["lastTransitionTime"] = time.Now().UTC().Format(time.RFC3339)
		_, err = wl.MergePatchCR(ctx, "cert-manager.io", "v1", "certificates", ns, name+"/status", map[string]any{
			"metadata": map[string]any{"resourceVersion": str(cert, "metadata", "resourceVersion")},
			"status":   map[string]any{"conditions": conditions},
		})
		if err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
	}
	return waiting(CodeComponentUnhealthy, "Waiting for the first issuance of Certificate %s/%s by %s/%s. %s", ns, name, ref.Kind, ref.Name, clip(str(cond(cert, "Issuing"), "message")))
}

// A namespaced Issuer the chart creates in another mode can be pruned on a switch.
func (t *StoreTLS) issuerProblem(field string, reserved ...string) string {
	if t == nil {
		return ""
	}
	ref := t.IssuerRef
	if t.Mode != StoreTLSIssuer {
		if ref != (IssuerRef{}) {
			return field + ".issuerRef: only mode issuer uses an issuer reference"
		}
		return ""
	}
	if t.acmeEmail() != "" {
		return field + ".acmeEmail: only mode " + StoreTLSACMEDnsCF + " uses an email address. Remove it for mode issuer"
	}
	if ref.Kind != "Issuer" && ref.Kind != "ClusterIssuer" {
		return field + ".issuerRef.kind: choose Issuer or ClusterIssuer"
	}
	if len(ref.Name) > 253 || !storeTLSName.MatchString(ref.Name) {
		return field + ".issuerRef.name: give the name of an existing issuer (a DNS subdomain of up to 253 characters)"
	}
	if ref.Kind == "Issuer" && slices.Contains(reserved, ref.Name) {
		return field + ".issuerRef.name: the chart reserves Issuer " + ref.Name + ". Use another name"
	}
	return ""
}

// A save and the Check must use the chart the platform runs, not the version in the source tree.
func (in *Installation) issuerChartProblems(field, component, first string) []string {
	b, err := bomOf(in)
	if err == nil {
		for _, c := range b.Components {
			if c.Cluster == ClusterWorkload && c.Name == component && versionAtLeast(c.Chart.Version, first) {
				return nil
			}
		}
	}
	return []string{field + ".mode issuer needs the " + component + " chart " + first + " or newer. Upgrade the platform to a release that has it first"}
}

// ACMEEmail is the contact email of the ACME account (acme-dns-cloudflare only).
func (t *StoreTLS) acmeEmail() string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.ACMEEmail)
}

// storeTLSMode is the effective certificate source: an absent tls block or one without a mode is internal.
func (s *ObjectStoreSpec) storeTLSMode() string {
	if s == nil || s.TLS == nil || s.TLS.Mode == "" {
		return StoreTLSInternal
	}
	return s.TLS.Mode
}

// storeTLSSecretName is the gateway's TLS Secret: tlsSecretRef when set, else the platform's fixed name.
func (s *ObjectStoreSpec) storeTLSSecretName() string {
	if s != nil && s.TLSSecretRef != "" {
		return s.TLSSecretRef
	}
	return StoreTLSSecretDefault
}

// validACMEEmail reports whether s looks like a deliverable ACME contact address (one @, a dotted domain).
var validACMEEmail = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$`)

// objectStoreTLSProblem is why spec.objectStore.tls cannot be used ("" when it can): the mode enum, acme-http refused
// (the gateway address is in the site's private pool and the chart has no :80 listener, so DNS-01 is the only ACME
// path), internal takes no email, acme-dns-cloudflare takes an email.
func objectStoreTLSProblem(s *ObjectStoreSpec) string {
	if s == nil || !s.Enabled {
		return ""
	}
	t := s.TLS
	mode := s.storeTLSMode()
	if why := t.issuerProblem("spec.objectStore.tls", "s3-acme", "s3-selfsigned", "s3-ca-issuer"); why != "" {
		return why
	}
	switch mode {
	case StoreTLSIssuer:
		return ""
	case StoreTLSInternal, StoreTLSUpload:
		if t.acmeEmail() != "" {
			return "spec.objectStore.tls.acmeEmail: only mode " + StoreTLSACMEDnsCF + " uses an email address. Remove it for mode " + mode
		}
		return ""
	case StoreTLSACMEDnsCF:
		if email := t.acmeEmail(); email == "" || len(email) > 254 || !validACMEEmail.MatchString(email) {
			return "spec.objectStore.tls.acmeEmail: mode " + StoreTLSACMEDnsCF + " needs a contact email address for the ACME account, such as ops@example.org"
		}
		return ""
	case "acme-http":
		return "spec.objectStore.tls.mode acme-http: the gateway address is inside the site's private load balancer pool and the gateway chart has no port 80 listener, so an HTTP-01 challenge cannot answer. Use " + StoreTLSACMEDnsCF + ", an existing issuer with DNS-01 or an uploaded certificate"
	default:
		return "spec.objectStore.tls.mode " + mode + ": must be " + StoreTLSInternal + ", " + StoreTLSUpload + ", " + StoreTLSACMEDnsCF + " or " + StoreTLSIssuer
	}
}

// ObjectStoreTLSProblems is why the settings cannot serve the gateway certificate in spec.objectStore.tls.mode given
// the operator's stored certificates (Secrets.Certificates) and sealed Cloudflare token (Secrets.StoreACME), or nil.
// The save, the Check's spec row and the run ask it.
func (in *Installation) ObjectStoreTLSProblems(sec *Secrets, now time.Time) []string {
	s := in.Spec.ObjectStore
	if s == nil || !s.Enabled {
		return nil
	}
	if why := objectStoreTLSProblem(s); why != "" {
		return []string{why}
	}
	// The gateway reloads independently of provider registration. Use the last applied
	// mode, not a draft that may have changed several times without an apply.
	mode := s.storeTLSMode()
	if st := in.Status.ObjectStore; st != nil && (st.TLSMode == StoreTLSInternal && mode == StoreTLSIssuer ||
		st.TLSMode == StoreTLSIssuer && mode == StoreTLSInternal) {
		return []string{"spec.objectStore.tls.mode: cannot switch a running gateway between internal and issuer. The gateway can change certificates before the portal trusts the new CA"}
	}
	var certs map[string]*OperatorCertificate
	var acme *StoreACME
	if sec != nil {
		certs, acme = sec.Certificates, sec.StoreACME
	}
	switch mode {
	case StoreTLSIssuer:
		return in.issuerChartProblems("spec.objectStore.tls", servicesGateway, "0.5.0")
	case StoreTLSUpload:
		c := certs[CertStore]
		if c == nil {
			return []string{"spec.objectStore.tls.mode upload: no certificate of yours is stored for the gateway. Upload one for " + s.Host +
				" (PUT …/certificates/" + CertStore + "), then save tls.mode upload"}
		}
		if why := certificateRefusal(c.LBCertificate, s.Host, true, now); why != "" {
			return []string{fmt.Sprintf("spec.objectStore.tls.mode upload: the stored certificate (%s) cannot serve the gateway. %s", c.Fingerprint[:min(12, len(c.Fingerprint))], why)}
		}
	case StoreTLSACMEDnsCF:
		if acme == nil || acme.CloudflareToken == "" {
			return []string{"spec.objectStore.tls.mode " + StoreTLSACMEDnsCF + ": no Cloudflare API token is stored for the ACME DNS-01 solver. Set one (PUT …/store-acme-token), then save this mode"}
		}
	}
	return nil
}
