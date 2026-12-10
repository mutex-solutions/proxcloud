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
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// CertSandbox is the use of sandbox-proxy's certificate: *.<spec.sandbox.domain>.
const CertSandbox = "sandbox"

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
	return "", false
}

// certificateRefusal is why a certificate that says info cannot serve the hosts under domain at now ("" when it can).
// isCA: the first certificate of the chain is an authority's.
func certificateRefusal(info pve.LBCertificate, isCA bool, domain string, now time.Time) string {
	switch {
	case now.After(info.NotAfter):
		return "The certificate expired on " + info.NotAfter.UTC().Format(time.DateOnly) + ": upload one that is valid now"
	case now.Before(info.NotBefore):
		return "The certificate is not valid before " + info.NotBefore.UTC().Format(time.DateOnly) + ": upload one that is valid now"
	case isCA:
		return "The first certificate is a certificate authority's: put the server's certificate first. Strict TLS clients refuse an authority's certificate from a server"
	case (&x509.Certificate{DNSNames: info.DNSNames}).VerifyHostname("x."+domain) != nil:
		return "The certificate does not name the hosts under " + domain + ": it must hold *." + domain + " as a subject alternative name"
	}
	return ""
}

// CheckOperatorCertificate checks an upload of chainPEM (the server's certificate, then its intermediates) and keyPEM
// for the hosts under domain. It answers what the certificate says and the bundle to seal (chain, then key), or why
// it is refused.
func CheckOperatorCertificate(chainPEM, keyPEM, domain string, now time.Time) (info pve.LBCertificate, bundle, refused string) {
	info, bundle, _, refused = pve.CheckLBCertificate(chainPEM, keyPEM, now)
	if refused != "" {
		return info, "", refused
	}
	// CheckLBCertificate read the chain: its first block is the server's certificate.
	block, _ := pem.Decode([]byte(bundle))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return info, "", "Certificate 1 of the chain cannot be read"
	}
	if refused = certificateRefusal(info, leaf.IsCA, domain, now); refused != "" {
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
	info, bundle, refused := CheckOperatorCertificate(chainPEM, keyPEM, domain, now)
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
	if why := certificateRefusal(c.LBCertificate, false, sb.Domain, now); why != "" {
		return []string{fmt.Sprintf("spec.sandbox.tls.mode secret: the stored certificate (%s) cannot serve the sandboxes. %s", c.Fingerprint[:min(12, len(c.Fingerprint))], why)}
	}
	return nil
}
