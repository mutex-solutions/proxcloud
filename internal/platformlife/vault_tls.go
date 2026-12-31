package platformlife

import (
	"context"
	"crypto/hmac"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The public certificate source is separate from the private API and from the
// immutable edge bundle. Enrollment (createNativeSecret) copies it into a new
// bundle's public.pem when publicCertificateSecret names it.
var ErrVaultTLS = errors.New("could not prepare the Vault certificate source: check the saved host, TLS mode, namespace and existing Secret before retrying")

func vaultTLSProblem(t *StoreTLS) string {
	if t == nil {
		return "" // no managed public certificate
	}
	if t.IssuerRef != (IssuerRef{}) {
		return "spec.vault.tls does not use issuerRef"
	}
	email := t.acmeEmail()
	switch t.Mode {
	case StoreTLSUpload:
		if email != "" {
			return "spec.vault.tls.acmeEmail is not used for upload"
		}
	case StoreTLSACMEDnsCF:
		if len(email) > 254 || !validACMEEmail.MatchString(email) {
			return "spec.vault.tls.acmeEmail must be the ACME contact address"
		}
	default:
		return "spec.vault.tls.mode must be upload or acme-dns-cloudflare"
	}
	return ""
}

func (in *Installation) VaultTLSProblems(sec *Secrets, now time.Time) []string {
	v := in.Spec.Vault
	if !v.enabled() || v.TLS == nil {
		return nil
	}
	if why := vaultTLSProblem(v.TLS); why != "" {
		return []string{why}
	}
	if v.TLS.Mode == StoreTLSUpload {
		c := sec.CertificateOf(CertVault)
		if c == nil {
			return []string{"spec.vault.tls.mode upload needs a publicly trusted certificate for " + v.Host + " (PUT …/certificates/vault)"}
		}
		if why := certificateRefusal(c.LBCertificate, v.Host, true, now); why != "" {
			return []string{"spec.vault.tls: " + why}
		}
	} else if sec == nil || sec.VaultACME.Ciphertext == "" {
		return []string{"spec.vault.tls needs its own Cloudflare DNS token (PUT …/store-acme-token with use vault)"}
	}
	return nil
}

// A draft has no seal generation yet. Bind the DNS token to the installation
// and purpose, never to the registry's or gateway's token or the Vault seal.
func (sec *Secrets) sealVaultACME(keys *textcrypt.BlobKeys, token string) error {
	id, blob, err := keys.Seal([]byte(token), []byte("vault-acme\x00"+sec.ID))
	if err != nil {
		return ErrNoEncryptionKey
	}
	sec.VaultACME = vaultCredentialBlob{KeyID: id, Ciphertext: base64.StdEncoding.EncodeToString(blob)}
	return nil
}

func (sec *Secrets) vaultTLSData(keys *textcrypt.BlobKeys, mode string) (map[string]any, error) {
	enc := base64.StdEncoding
	if mode == StoreTLSUpload {
		c := sec.CertificateOf(CertVault)
		if c == nil {
			return nil, ErrVaultTLS
		}
		chain, key, err := c.Open(keys, sec.ID, CertVault)
		if err != nil {
			return nil, ErrVaultTLS
		}
		return map[string]any{"tls.crt": enc.EncodeToString([]byte(chain)), "tls.key": enc.EncodeToString([]byte(key))}, nil
	}
	b := sec.VaultACME
	blob, err := enc.DecodeString(b.Ciphertext)
	if err != nil {
		return nil, ErrVaultTLS
	}
	token, err := keys.Open(b.KeyID, blob, []byte("vault-acme\x00"+sec.ID))
	defer clear(token)
	if err != nil || len(token) < MinCloudflareToken {
		return nil, ErrVaultTLS
	}
	return map[string]any{storeACMETokenKey: enc.EncodeToString(token)}, nil
}

type vaultTLSCluster interface {
	vaultClaimCluster
	GetCR(context.Context, string, string, string, string, string) (map[string]any, error)
	CreateManagedObject(context.Context, map[string]any) (map[string]any, error)
	ReplaceCore(context.Context, string, map[string]any) error
	DryRunMergePatchCore(context.Context, string, string, string, map[string]any) error
}

func vaultTLSLabels(id string, o VaultOnboarding) map[string]any {
	return map[string]any{"installation": id, "proxcloud.io/vault-operation": o.Operation, "app.kubernetes.io/managed-by": ManagedBy}
}

// Authenticate the actual write, not the last SQL commit. If a commit is lost,
// a later PUT can still rotate this exact Secret, never a copy or edited data.
const vaultTLSMAC = "proxcloud.io/vault-tls-mac"

func vaultTLSFingerprint(keys *textcrypt.BlobKeys, keyID string, o VaultOnboarding, name, uid string, data any) (string, error) {
	raw, err := json.Marshal([]any{"vault-tls-v1", o.NamespaceUID, o.Operation, name, uid, data})
	if err != nil {
		return "", ErrVaultTLS
	}
	defer clear(raw)
	mac, err := keys.Fingerprint(keyID, raw)
	if err != nil {
		return "", ErrVaultTLS
	}
	return keyID + ":" + base64.StdEncoding.EncodeToString(mac), nil
}

// Only a credential PUT writes. Claim preparation verifies the staged source
// against the committed material without creating or modifying anything.
func (s *Store) stageVaultTLS(ctx context.Context, wl vaultTLSCluster, in *Installation, sec *Secrets, write bool) error {
	v := in.Spec.Vault
	if !v.enabled() || v.TLS == nil {
		return nil
	}
	if in.Status.Vault == nil || !vaultInstallationID.MatchString(in.ID) || sec == nil || sec.ID != in.ID || len(in.VaultTLSProblems(sec, time.Now())) != 0 {
		return ErrVaultTLS
	}
	o := in.Status.Vault.Onboarding
	if !vaultUUIDs(o.NamespaceUID, o.Operation) || !vaultClaimNamespace(ctx, wl, in.ID, o) {
		return ErrVaultTLS
	}
	name, typ := "bao-"+in.ID+"-public-tls", "kubernetes.io/tls"
	if v.TLS.Mode == StoreTLSACMEDnsCF {
		name, typ = "bao-"+in.ID+"-acme-cloudflare", "Opaque"
		if err := vaultACMEGuard(ctx, wl, in.ID, o, write); err != nil {
			return ErrVaultTLS
		}
	}
	data, err := sec.vaultTLSData(s.Keys, v.TLS.Mode)
	if err != nil {
		return ErrVaultTLS
	}
	current, err := wl.GetCore(ctx, "secrets", FeatureVault, name)
	if err != nil {
		return ErrVaultTLS
	}
	// A POST cannot pin the namespace UID. Reserve the name without the
	// credential, then check the namespace again and PUT by UID and revision.
	fresh := current == nil
	if fresh {
		if !write {
			return ErrVaultTLS
		}
		obj := object("v1", "Secret", FeatureVault, name)
		obj["metadata"].(map[string]any)["labels"] = vaultTLSLabels(in.ID, o)
		obj["type"] = typ
		if typ == "kubernetes.io/tls" {
			obj["data"] = map[string]any{"tls.crt": "", "tls.key": ""} // required keys
		}
		current, err = wl.CreateManagedObject(ctx, obj)
		if err != nil || !reflect.DeepEqual(current["data"], obj["data"]) {
			return ErrVaultTLS
		}
	}
	meta, _ := current["metadata"].(map[string]any)
	uid := str(meta, "uid")
	if current["apiVersion"] != "v1" || current["kind"] != "Secret" || current["type"] != typ || meta["name"] != name || meta["namespace"] != FeatureVault ||
		!vaultUUIDs(uid, o.NamespaceUID, o.Operation) || !storeVersion(str(meta, "resourceVersion")) || storeFieldPresent(meta, "ownerReferences", "deletionTimestamp") ||
		str(meta, "labels", "installation") != in.ID || str(meta, "labels", "proxcloud.io/vault-operation") != o.Operation || str(meta, "labels", "app.kubernetes.io/managed-by") != ManagedBy {
		return ErrVaultTLS
	}
	if !fresh {
		got := str(meta, "annotations", vaultTLSMAC)
		keyID, _, _ := strings.Cut(got, ":")
		want, err := vaultTLSFingerprint(s.Keys, keyID, o, name, uid, current["data"])
		if err != nil || !hmac.Equal([]byte(want), []byte(got)) {
			return ErrVaultTLS
		}
		if reflect.DeepEqual(current["data"], data) {
			return nil
		}
	}
	if !write {
		return ErrVaultTLS
	}
	mac, err := vaultTLSFingerprint(s.Keys, s.Keys.ActiveID(), o, name, uid, data)
	if err != nil || !vaultClaimNamespace(ctx, wl, in.ID, o) {
		return ErrVaultTLS
	}
	annotations, _ := meta["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		meta["annotations"] = annotations
	}
	annotations[vaultTLSMAC], current["data"] = mac, data
	if wl.ReplaceCore(ctx, "secrets", current) != nil {
		return ErrVaultTLS
	}
	return nil
}

func (s *Store) refreshVaultTLS(ctx context.Context, sec *Secrets, mode string) error {
	in, err := s.Get(ctx, sec.ID)
	if err != nil {
		return err
	}
	if in.Status.Vault == nil || !in.Spec.Vault.enabled() || in.Spec.Vault.TLS == nil || in.Spec.Vault.TLS.Mode != mode {
		return nil // draft, or a credential not in use
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, wl := RollClients(ctx, in, sec)
	if wl == nil {
		return ErrVaultTLS
	}
	return s.stageVaultTLS(ctx, wl, in, sec, true)
}

func (p Preflight) vaultTLSCheck(ctx context.Context, in *Installation, now time.Time) *Check {
	v := in.Spec.Vault
	if !v.enabled() {
		return nil
	}
	var ends time.Time
	switch {
	case in.Status.Vault != nil && in.Status.Vault.Native.PublicAddress != "":
		// Check the actual listener: the source may already have renewed while
		// the immutable bundle still serves the previous certificate.
		if _, ok := nativeConfig(in); ok {
			d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{ServerName: v.Host, MinVersion: tls.VersionTLS12}}
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(in.Status.Vault.Native.PublicAddress, "443"))
			if err == nil {
				ends = conn.(*tls.Conn).ConnectionState().PeerCertificates[0].NotAfter
				conn.Close()
			}
		}
	case v.TLS == nil:
		return nil
	case v.TLS.Mode == StoreTLSUpload:
		if c := p.Certificates[CertVault]; c != nil {
			ends = c.NotAfter
		}
	case v.TLS.Mode == StoreTLSACMEDnsCF && p.Workload != nil:
		name := "bao-" + in.ID + "-public"
		cert, err := p.Workload.GetCR(ctx, "cert-manager.io", "v1", "certificates", FeatureVault, name)
		ref := IssuerRef{Kind: "Issuer", Name: "bao-" + in.ID + "-acme"}
		if err == nil && ref.issued(cert, name+"-tls") {
			ends, _ = certificateNotAfter(cert)
		}
	}
	row := &Check{ID: "vault-tls", Status: CheckWarn}
	if ends.IsZero() {
		row.Message = "Cannot verify the public Vault certificate for " + v.Host + ". Check the certificate source and, if an edge is enrolled, its listener."
		return row
	}
	row.Message = fmt.Sprintf("The public Vault certificate for %s expires on %s.", v.Host, ends.UTC().Format(time.DateOnly))
	if ends.Sub(now) <= storeCertRenewWarn {
		row.Message += " Check DNS-01 renewal or upload a replacement. An enrolled edge serves it only after enroll-native with a new tlsSecret name."
	} else {
		row.Status = CheckOK
	}
	return row
}
