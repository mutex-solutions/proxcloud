package platformlife

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"net/url"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The signer stays on the seed, outside the workload namespace. Only the
// newly issued leaf, public identity and portal trust go to the edge.
func nativeBundle(in *Installation, public, trust map[string][]byte, now time.Time) (map[string]any, string, error) {
	_, bundle, refused := checkOperatorCertificateFor(string(public["tls.crt"]), string(public["tls.key"]), in.Spec.Vault.Host, true, now)
	portal, ok := certificatesPEM(string(trust["portal-ca.crt"]))
	ca := vaultKeyPair{Cert: trust["edge-client-ca.crt"], Key: trust["edge-client-ca.key"]}
	signer, err := tls.X509KeyPair(ca.Cert, ca.Key)
	if refused != "" || !ok || err != nil || len(signer.Certificate) != 1 || !signer.Leaf.IsCA ||
		signer.Leaf.KeyUsage != 0 && signer.Leaf.KeyUsage&x509.KeyUsageCertSign == 0 { // absent, as openssl leaves it, is no limit
		return nil, "", ErrVaultPreserved
	}
	for rest := []byte(portal); len(rest) > 0; {
		block, next := pem.Decode(rest)
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) || bytes.Equal(cert.RawSubjectPublicKeyInfo, signer.Leaf.RawSubjectPublicKeyInfo) {
			return nil, "", ErrVaultPreserved
		}
		rest = next
	}
	uri := &url.URL{Scheme: "spiffe", Host: "proxcloud", Path: "/vault-edge/" + in.ID}
	client, err := vaultCertificate("native edge "+in.ID, "", &ca, now, uri)
	if err != nil {
		return nil, "", ErrVaultPreserved
	}
	defer clear(client.Key)
	pair, err := tls.X509KeyPair(client.Cert, client.Key)
	if err != nil {
		return nil, "", ErrVaultPreserved
	}
	roots := x509.NewCertPool()
	roots.AddCert(signer.Leaf)
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, "", ErrVaultPreserved
	}
	sum := sha256.Sum256(pair.Leaf.Raw)
	encode := base64.StdEncoding.EncodeToString
	return map[string]any{"public.pem": encode([]byte(bundle)), "edge-client.pem": encode(append(client.Cert, client.Key...)), "portal-ca.crt": encode([]byte(portal))}, hex.EncodeToString(sum[:]), nil
}

func createNativeSecret(ctx context.Context, in *Installation, seed, wl *kamajik8s.Client, name string) (VaultNativeRecord, error) {
	n := in.Spec.Vault.Native
	public, err := wl.GetSecretData(ctx, FeatureVault, n.PublicCertificateSecret)
	if err != nil {
		return VaultNativeRecord{}, ErrVaultPreserved
	}
	defer clear(public["tls.key"])
	trust, err := seed.GetSecretData(ctx, ClusterName, n.EdgeClientTrustSecret)
	if err != nil {
		return VaultNativeRecord{}, ErrVaultPreserved
	}
	defer clear(trust["edge-client-ca.key"])
	data, pin, err := nativeBundle(in, public, trust, time.Now())
	if err != nil || !nativeNamespace(ctx, in, wl) {
		return VaultNativeRecord{}, ErrVaultPreserved
	}
	secret := object("v1", "Secret", FeatureVault, name)
	secret["immutable"], secret["type"], secret["data"] = true, "Opaque", data
	secret["metadata"].(map[string]any)["labels"] = map[string]any{"proxcloud.io/vault-operation": in.Status.Vault.Onboarding.Operation} // vault/abandon knows its own by it
	uid, err := wl.CreateCoreUID(ctx, "secrets", secret)
	if err != nil || !vaultUUIDs(uid, in.Status.Vault.Workload.NamespaceUID, in.Status.Vault.Workload.SealSecretUID) {
		return VaultNativeRecord{}, ErrVaultPreserved
	}
	record := VaultNativeRecord{PublicAddress: n.PublicAddress, PortalAddress: n.PortalAddress, PortalHost: n.PortalHost, TLSSecret: name, TLSSecretUID: uid, ClientLeafSHA256: pin}
	got, ok := nativeSecret(ctx, wl, &record)
	if !ok || !reflect.DeepEqual(got["data"], data) || !nativeNamespace(ctx, in, wl) {
		return VaultNativeRecord{}, ErrVaultPreserved
	}
	return record, nil
}

// Compare the installed Application to the same post-bootstrap renderer as
// Apply and return the bundle it mounts, "" before the first enrollment. Only
// its current or checkpointed bundle name and the browser console may differ on
// a retry, and it may not have the sign-in origin yet: a new bundle or the next
// Apply adds that.
func nativeApplication(in *Installation, b *BOM, app map[string]any, signIn string) (string, error) {
	c := b.Feature(FeatureVault)
	cluster := in.Spec.platformCluster()
	ri := RenderInput{ID: in.ID, NetworkPrefix: in.Spec.Network.Prefix, SeedAPISources: in.Spec.Seed.APISources, ObjectStore: in.Spec.ObjectStore, Vault: in.completeVault(), Cluster: RenderCluster{Endpoint: cluster.Endpoint, MetalLBRange: cluster.MetalLBRange}}
	for _, g := range cluster.NodeGroups {
		ri.Cluster.NodeGroups = append(ri.Cluster.NodeGroups, renderGroup(g))
	}
	if c == nil || ri.Vault == nil {
		return "", ErrVaultPreserved
	}
	name := ""
	ri.Vault.Native, ri.Vault.UI = nil, dig(app, "spec", "source", "helm", "valuesObject", "ui", "enabled") == true
	if dig(app, "spec", "source", "helm", "valuesObject", "native") != nil {
		n := *in.Spec.Vault.Native
		if name = str(app, "spec", "source", "helm", "valuesObject", "native", "tlsSecret"); name == "" || name != n.TLSSecret && name != in.Status.Vault.Native.TLSSecret {
			return "", ErrVaultPreserved
		}
		n.TLSSecret, ri.Vault.Native = name, &n
		if ri.Vault.SignInOrigin = str(app, "spec", "source", "helm", "valuesObject", "native", "signInOrigin"); ri.Vault.SignInOrigin != "" && ri.Vault.SignInOrigin != signIn {
			return "", ErrVaultPreserved
		}
	}
	part, err := componentPart(b, *c, ri)
	if err != nil {
		return "", ErrVaultPreserved
	}
	want, err := renderApplication(b, ri, *c, part, map[string]bool{})
	if err != nil || app["kind"] != "Application" || str(app, "metadata", "name") != applicationName(*c) || str(app, "metadata", "namespace") != argoNamespace ||
		dig(app, "metadata", "deletionTimestamp") != nil || str(app, "spec", "project") != argoProject || dig(app, "spec", "sources") != nil || dig(app, "spec", "ignoreDifferences") != nil ||
		!sameJSON(dig(app, "spec", "source"), dig(want, "spec", "source")) || !sameJSON(dig(app, "spec", "destination"), dig(want, "spec", "destination")) {
		return "", ErrVaultPreserved
	}
	for key, value := range labels(b, ri, FeatureVault) {
		if dig(app, "metadata", "labels", key) != value {
			return "", ErrVaultPreserved
		}
	}
	return name, nil
}

// A retry after the create checkpoint uses that UID, never the identity of a
// Secret found by name. A replacement always needs a fresh immutable object.
func enrollNativeEdge(ctx context.Context, in *Installation, b *BOM, seed, wl *kamajik8s.Client, name, signIn string, ui *bool, checkpoint func() error) (bool, error) {
	v := in.Spec.Vault
	if v.Native == nil || b.Feature(FeatureVault) == nil || !nativeNamespace(ctx, in, wl) {
		return false, ErrVaultPreserved
	}
	target := *v.Native
	target.TLSSecret = name
	if _, ok := target.endpoints(in.ID, v.Host, v.Address); !ok {
		return false, ErrVaultPreserved
	}
	c := *b.Feature(FeatureVault)
	app, err := seed.GetApplication(ctx, argoNamespace, applicationName(c))
	if err != nil {
		return false, ErrVaultPreserved
	}
	current, err := nativeApplication(in, b, app, signIn)
	if err != nil {
		return false, err
	}
	n := in.Status.Vault.Native
	console := n.UI
	if ui != nil {
		console = *ui
	}
	// The browser console has no other way to sign in than OIDC.
	if ui != nil && console && signIn == "" || n.TLSSecret == name && console != n.UI {
		return false, ErrVaultPreserved
	}
	if n.TLSSecret != name {
		n, err = createNativeSecret(ctx, in, seed, wl, name)
		if err != nil {
			return false, err
		}
		n.UI = console
		// A run in between keeps the mounted bundle, or starts the first one.
		v.Native.TLSSecret, in.Status.Vault.Native = cmp.Or(current, name), n
		if err := checkpoint(); err != nil {
			return false, err
		}
	}
	if current != name {
		rv := str(app, "metadata", "resourceVersion")
		if _, ok := nativeSecret(ctx, wl, &n); !ok || rv == "" || n.PodTemplateSHA256 != "" {
			return false, ErrVaultPreserved
		}
		// A narrow, version-conditional merge; never apply over an unknown app.
		values := map[string]any{"native": target.values(signIn), "ui": nil}
		if n.UI {
			values["ui"] = map[string]any{"enabled": true}
		}
		patch := map[string]any{"metadata": map[string]any{"resourceVersion": rv}, "spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": values}}}}
		if _, err := seed.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", argoNamespace, applicationName(c), patch); err != nil {
			return false, ErrVaultPreserved
		}
	}
	app, err = seed.GetApplication(ctx, argoNamespace, applicationName(c))
	if err != nil {
		return false, ErrVaultPreserved
	}
	if live, err := nativeApplication(in, b, app, signIn); err != nil || live != name {
		return false, ErrVaultPreserved
	}
	if _, _, synced := appState(app); !synced {
		return false, nil
	}
	// Argo reports Helm revisions by version. VaultReleaseMatches binds that
	// exact installed version AND digest to the embedded BOM (ADR 0009 A6).
	if revision := str(app, "status", "sync", "revision"); revision != c.Chart.Version && revision != c.Chart.Digest {
		return false, ErrVaultPreserved
	}
	cfg, ok := renderNativeConfig(in, n.UI)
	if !ok || inspectNativeEdge(ctx, in, wl, cfg, &n) != nil {
		return false, ErrVaultPreserved
	}
	if prior := in.Status.Vault.Native; prior.PodTemplateSHA256 != "" && n != prior {
		return false, ErrVaultPreserved
	}
	v.Native.TLSSecret, in.Status.Vault.Native = name, n
	if _, ok := nativeConfig(in); !ok {
		return false, ErrVaultPreserved
	}
	return true, nil
}

// EnrollVaultNative returns false without error while Argo is rolling out.
// Release both locks between attempts rather than blocking all site readers.
// Without ui the browser console stays as it is; a change of it takes a new
// bundle and then a restart of the voters.
func (s *Store) EnrollVaultNative(ctx context.Context, id string, rev int64, name string, ui *bool, audit func(context.Context, bool) error) (bool, error) {
	if s == nil || s.enc == nil || !s.enc.HasKey() || rev < 1 || audit == nil {
		return false, ErrVaultUnavailable
	}
	var ready bool
	err := s.withVaultJob(ctx, id, vaultMutation, func(lc context.Context, in *Installation, _ *vaultJobRecord) error {
		if in.ID != id || in.Rev != rev || in.ProvisionedBy != ByPortal || !in.VaultReleaseMatches() || in.Spec.Vault.Native == nil {
			return ErrVaultPreserved
		}
		b, _ := Lookup(in.Status.BOM.SHA256)
		sec, err := s.Secrets(lc, id)
		if err != nil || sec == nil || sec.ID != id {
			return ErrVaultPreserved
		}
		seed, wl := RollClients(lc, in, sec)
		if seed == nil || wl == nil || !wl.PinsCA() {
			return ErrVaultPreserved
		}
		save := func(tc context.Context) error {
			ok, err := s.installations().SetFieldsOne(tc, pgdoc.M{"_id": id, "rev": in.Rev, "status.vault.sealId": in.Status.Vault.SealID}, pgdoc.M{
				"spec.vault.native.tlsSecret": in.Spec.Vault.Native.TLSSecret, "status.vault.native": in.Status.Vault.Native,
				"rev": in.Rev + 1, "updatedAt": time.Now().UTC(),
			}, nil)
			if err != nil || !ok {
				return ErrVaultPreserved
			}
			in.Rev++
			return nil
		}
		ready, err = enrollNativeEdge(lc, in, b.BOM, seed, wl, name, s.VaultSignIn, ui, func() error { return save(lc) })
		if err != nil {
			return err
		}
		return s.DB.WithTx(lc, func(tc context.Context) error {
			if ready {
				if err := save(tc); err != nil {
					return err
				}
			}
			return audit(tc, ready)
		})
	})
	return ready && err == nil, err
}
