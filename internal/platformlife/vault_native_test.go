package platformlife

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

type nativeObjects map[string]map[string]any

func (o nativeObjects) GetNamespace(_ context.Context, name string) (map[string]any, error) {
	return o["Namespace/"+name], nil
}
func (o nativeObjects) GetCore(_ context.Context, kind, ns, name string) (map[string]any, error) {
	return o[kind+"/"+ns+"/"+name], nil
}
func (o nativeObjects) GetCR(_ context.Context, g, v, kind, ns, name string) (map[string]any, error) {
	return o[g+"/"+v+"/"+kind+"/"+ns+"/"+name], nil
}
func nativeFixture(t *testing.T) (*Installation, nativeObjects) {
	t.Helper()
	in, _, _, _ := vaultWorkloadFixture(t)
	uid := func(i int) string { return fmt.Sprintf("90000000-0000-4000-a000-%012x", i) }
	spec := vaultNativeSpecFixture()
	in.Spec.Vault.Native = spec
	n := VaultNativeRecord{PublicAddress: spec.PublicAddress, PortalAddress: spec.PortalAddress, PortalHost: spec.PortalHost, TLSSecret: spec.TLSSecret, ClientLeafSHA256: strings.Repeat("4", 64), ServiceUID: uid(1), DeploymentUID: uid(2), ConfigUID: uid(3), PolicyUID: uid(4), TLSSecretUID: uid(5), PodTemplateSHA256: strings.Repeat("9", 64)}
	in.Status.Vault.Native = n
	in.Status.Components = []ComponentStatus{{Name: FeatureVault, Version: vaultBOM(t).Feature(FeatureVault).Chart.Version}}
	cfg, ok := nativeConfig(in)
	if !ok {
		t.Fatal("valid edge record rejected")
	}
	name := "bao-" + in.ID + "-native"
	configName := nativeConfigName(name, cfg)
	labels := map[string]any{"app": "proxcloud-vault-native", "installation": in.ID}
	obj := func(kind, name, namespace, uid string) map[string]any {
		return map[string]any{"kind": kind, "metadata": map[string]any{"name": name, "namespace": namespace, "uid": uid}}
	}
	ns := obj("Namespace", "vault", "", in.Status.Vault.Workload.NamespaceUID)
	cm := obj("ConfigMap", configName, "vault", n.ConfigUID)
	cm["immutable"] = true
	cm["data"] = map[string]any{"haproxy.cfg": cfg}
	secret := obj("Secret", spec.TLSSecret, "vault", n.TLSSecretUID)
	secret["immutable"] = true
	s := obj("Service", name, "vault", n.ServiceUID)
	s["spec"] = map[string]any{"type": "LoadBalancer", "allocateLoadBalancerNodePorts": false, "externalTrafficPolicy": "Local", "selector": labels, "ports": []any{map[string]any{"port": float64(443), "targetPort": "public", "protocol": "TCP"}}}
	s["status"] = map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": n.PublicAddress}}}}
	d := obj("Deployment", name, "vault", n.DeploymentUID)
	tpl := map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{"containers": []any{map[string]any{"name": "native", "ports": []any{map[string]any{"name": "public", "containerPort": float64(8443), "protocol": "TCP"}}, "volumeMounts": []any{map[string]any{"name": "config", "mountPath": "/config", "readOnly": true}, map[string]any{"name": "tls", "mountPath": "/tls", "readOnly": true}}, "image": "docker.io/library/haproxy@sha256:8c2b495613c8d6181021046ed1d4601f1b0639706d83fbe3d90d77cac09ddd6a", "command": []any{"haproxy", "-W", "-db", "-f", "/config/haproxy.cfg"}}}, "automountServiceAccountToken": false, "volumes": []any{map[string]any{"name": "config", "configMap": map[string]any{"name": configName}}, map[string]any{"name": "tls", "secret": map[string]any{"secretName": spec.TLSSecret}}}}}
	raw, _ := json.Marshal(tpl)
	sum := sha256.Sum256(raw)
	in.Status.Vault.Native.PodTemplateSHA256 = hex.EncodeToString(sum[:])
	d["metadata"].(map[string]any)["generation"] = float64(2)
	d["spec"] = map[string]any{"replicas": float64(1), "selector": map[string]any{"matchLabels": labels}, "template": tpl}
	d["status"] = map[string]any{"observedGeneration": float64(2), "replicas": float64(1), "updatedReplicas": float64(1), "readyReplicas": float64(1)}
	p := obj("CiliumNetworkPolicy", name, "vault", n.PolicyUID)
	p["spec"] = map[string]any{"endpointSelector": map[string]any{"matchLabels": labels}, "ingress": []any{map[string]any{"fromEntities": []any{"all"}, "toPorts": nativePorts("8443")}}, "egress": []any{map[string]any{"toCIDR": []any{n.PortalAddress + "/32"}, "toPorts": nativePorts("9446")}}}
	return in, nativeObjects{"Namespace/vault": ns, "configmaps/vault/" + configName: cm, "services/vault/" + name: s, "apps/v1/deployments/vault/" + name: d, "cilium.io/v2/ciliumnetworkpolicies/vault/" + name: p, "secrets/vault/" + spec.TLSSecret: secret}
}

func TestVaultNativeWitness(t *testing.T) {
	for _, tc := range []string{"match", "missing witness", "secret rotated", "new bundle not enrolled", "foreign namespace", "public svc rerouted", "stale rollout", "backend changed", "egress changed", "deployment changed", "no config", "alias IP"} {
		t.Run(tc, func(t *testing.T) {
			in, obs := nativeFixture(t)
			name := "bao-" + in.ID + "-native"
			cfg, _ := nativeConfig(in)
			configName := nativeConfigName(name, cfg)
			switch tc {
			case "missing witness":
				in.Status.Vault.Native = VaultNativeRecord{}
			case "secret rotated":
				in.Status.Vault.Native.TLSSecretUID = "90000000-0000-4000-a000-000000000007"
			case "new bundle not enrolled":
				in.Spec.Vault.Native.TLSSecret = "vault-edge-tls-2"
			case "foreign namespace":
				delete(obs, "Namespace/vault")
			case "public svc rerouted":
				obs["services/vault/"+name]["spec"].(map[string]any)["selector"] = map[string]any{"app": "proxcloud-vault"}
			case "stale rollout":
				obs["apps/v1/deployments/vault/"+name]["status"].(map[string]any)["observedGeneration"] = float64(1)
			case "backend changed":
				obs["configmaps/vault/"+configName]["data"].(map[string]any)["haproxy.cfg"] = "backend active"
			case "egress changed":
				obs["cilium.io/v2/ciliumnetworkpolicies/vault/"+name]["spec"].(map[string]any)["egress"] = []any{}
			case "deployment changed":
				dig(obs["apps/v1/deployments/vault/"+name], "spec", "template", "spec").(map[string]any)["hostNetwork"] = true
			case "no config":
				delete(obs, "configmaps/vault/"+configName)
			case "alias IP":
				in.Status.Vault.Native.PortalAddress = in.Spec.Vault.Address
			}
			if err := verifyNativeEdge(t.Context(), in, obs); (err == nil) != (tc == "match") {
				t.Fatalf("unexpected evidence result: %v", err)
			}
		})
	}
}

// Use the real seed and workload clients. Only the Kubernetes API and the
// release BOM are fixtures; the Secret and both leaf keys are made afresh.
func nativeSite(t *testing.T) (*Installation, *Secrets, *fakeSeed, *fakeSeed) {
	t.Helper()
	in, obs := nativeFixture(t)
	in.Status.Vault.Native = VaultNativeRecord{}
	in.Rev, in.Status.Phase, in.Status.Providers = 1, PhaseReady, &ProviderIDs{Vault: "vault-provider"}
	b := overrideCurrent(t, Embedded{SHA256: strings.Repeat("7", 64), BOM: vaultBOM(t)})
	c := *b.Feature(FeatureVault)
	now := time.Now()
	in.Status.BOM = &BOMRef{Release: b.Release, SHA256: b.SHA256}
	in.Status.Components = []ComponentStatus{{Name: c.Name, Cluster: c.Cluster, Version: c.Chart.Version, Digest: c.Chart.Digest, Managed: true, AppliedAt: &now}}
	seed, wl := newFakeSeed(t, staticCA(t), func() string { return "" }), newFakeSeed(t, staticCA(t), func() string { return "" })
	wl.sa = wlAdmin
	in.Status.Seed = &SeedStatus{APIServer: seed.url, CACert: seed.caPEM()}
	sec := &Secrets{ID: in.ID, SeedKubeconfig: &SeedKubeconfig{Token: runSA}}
	kc, err := kamajik8s.BuildKubeconfig("wl", wl.url, []byte(wl.caPEM()), wlAdmin)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.StdEncoding.EncodeToString
	seed.put("/api/v1/namespaces/"+ClusterName+"/secrets/"+kubeconfigSecret, map[string]any{"data": map[string]any{"value": encode([]byte(kc))}})
	ri := vaultInput(t)
	ri.ID, ri.Vault, ri.Cluster.Endpoint = in.ID, in.recordedVault(), in.Spec.platformCluster().Endpoint
	part, err := componentPart(b.BOM, c, ri)
	if err != nil {
		t.Fatal(err)
	}
	app, err := renderApplication(b.BOM, ri, c, part, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	app["metadata"].(map[string]any)["resourceVersion"] = "1"
	app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced", "revision": c.Chart.Version, "comparedTo": map[string]any{"source": cloneValue(dig(app, "spec", "source"))}}}
	seed.put(appsPath+applicationName(c), app)
	seed.unsynced[applicationName(c)] = true
	for path, obj := range obs {
		p := strings.Split(path, "/")
		switch len(p) {
		case 2:
			wl.put("/api/v1/namespaces/"+p[1], obj)
		case 3:
			if p[0] != "secrets" {
				wl.put("/api/v1/namespaces/vault/"+p[0]+"/"+p[2], obj)
			}
		case 5:
			wl.put("/apis/"+p[0]+"/"+p[1]+"/namespaces/vault/"+p[2]+"/"+p[4], obj)
		}
	}
	issue := func(host string, ca *vaultKeyPair) vaultKeyPair {
		pair, err := vaultCertificate("fixture", host, ca, now)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	clientCA, portalCA := issue("", nil), issue("", nil)
	public := issue(in.Spec.Vault.Host, &portalCA)
	n := in.Spec.Vault.Native
	wl.put("/api/v1/namespaces/vault/secrets/"+n.PublicCertificateSecret, map[string]any{"data": map[string]any{"tls.crt": encode(public.Cert), "tls.key": encode(public.Key)}})
	seed.put("/api/v1/namespaces/"+ClusterName+"/secrets/"+n.EdgeClientTrustSecret, map[string]any{"data": map[string]any{"edge-client-ca.crt": encode(clientCA.Cert), "edge-client-ca.key": encode(clientCA.Key), "portal-ca.crt": encode(portalCA.Cert)}})
	return in, sec, seed, wl
}

// Argo CD has compared and synced the source the Application has now.
func syncNativeApp(app map[string]any) {
	dig(app, "status", "sync", "comparedTo").(map[string]any)["source"] = cloneValue(dig(app, "spec", "source"))
}

func TestVaultNativeEnrollment(t *testing.T) {
	const signIn = "https://id.example.invalid"
	for _, tc := range []string{"ok", "foreign namespace", "lost receipt", "private identity", "wrong public key", "shared signer", "wrong source", "wrong revision", "wrong config", "unapproved template", "unknown policy", "wrong service", "other sign-in"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			in, sec, seed, wl := nativeSite(t)
			b, _ := Current()
			app := seed.obj(appsPath + applicationName(*b.Feature(FeatureVault)))
			name := "bao-" + in.ID + "-native"
			n := in.Spec.Vault.Native
			dep := wl.obj("/apis/apps/v1/namespaces/vault/deployments/" + name)
			switch tc {
			case "foreign namespace":
				wl.put("/api/v1/namespaces/vault", nil)
			case "private identity":
				n.PublicCertificateSecret = "bao-" + in.ID + "-edge-tls"
			case "shared signer":
				data := seed.obj("/api/v1/namespaces/" + ClusterName + "/secrets/" + n.EdgeClientTrustSecret)["data"].(map[string]any)
				data["portal-ca.crt"] = data["edge-client-ca.crt"]
			case "wrong public key":
				delete(wl.obj("/api/v1/namespaces/vault/secrets/" + n.PublicCertificateSecret)["data"].(map[string]any), "tls.key")
			case "wrong source":
				dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)["bootstrap"] = true
			case "wrong revision":
				dig(app, "status", "sync").(map[string]any)["revision"] = "other"
			case "wrong config":
				cfg, _ := renderNativeConfig(in, false)
				wl.obj("/api/v1/namespaces/vault/configmaps/" + nativeConfigName(name, cfg))["data"] = nil
			case "unapproved template":
				dig(dep, "spec", "template", "spec").(map[string]any)["hostNetwork"] = true
			case "unknown policy":
				wl.obj("/apis/cilium.io/v2/namespaces/vault/ciliumnetworkpolicies/" + name)["spec"] = nil
			case "wrong service":
				wl.obj("/api/v1/namespaces/vault/services/" + name)["status"] = nil
			}
			s, w := RollClients(ctx, in, sec)
			checkpoint := func() error {
				if tc == "lost receipt" {
					return ErrVaultPreserved
				}
				return nil
			}
			// A run before enrollment must not render an edge that cannot start.
			if dig(app, "spec", "source", "helm", "valuesObject", "native") != nil {
				t.Fatal("edge rendered without its TLS Secret")
			}
			ready, err := enrollNativeEdge(ctx, in, b.BOM, s, w, n.TLSSecret, signIn, nil, checkpoint)
			if ready {
				t.Fatal("ready before Argo CD synced the edge")
			}
			if err == nil {
				app = seed.obj(appsPath + applicationName(*b.Feature(FeatureVault)))
				if v := in.recordedVault(); v == nil || !sameJSON(dig(app, "spec", "source", "helm", "valuesObject", "native"), v.Native.values(signIn)) {
					t.Fatal("the next run would render another edge")
				}
				syncNativeApp(app)
				if tc == "other sign-in" {
					dig(app, "spec", "source", "helm", "valuesObject", "native").(map[string]any)["signInOrigin"] = "https://other.invalid"
				}
				ready, err = enrollNativeEdge(ctx, in, b.BOM, s, w, n.TLSSecret, signIn, nil, checkpoint)
			}
			if tc != "ok" {
				if ready || err == nil || verifyNativeEdge(ctx, in, w) == nil {
					t.Fatal("invalid enrollment authorized")
				}
				if tc == "lost receipt" {
					in.Status.Vault.Native = VaultNativeRecord{}
					if _, err := enrollNativeEdge(ctx, in, b.BOM, s, w, n.TLSSecret, signIn, nil, func() error { return nil }); err == nil {
						t.Fatal("adopted Secret after ambiguous create")
					}
				}
				return
			}
			if err != nil || !ready || verifyNativeEdge(ctx, in, w) != nil {
				t.Fatal("enrollment failed", err)
			}
			data, err := w.GetSecretData(ctx, FeatureVault, n.TLSSecret)
			if err != nil || len(data) != 3 || len(data["public.pem"]) == 0 || len(data["portal-ca.crt"]) == 0 {
				t.Fatal("bad bundle")
			}
			pair, err := tls.X509KeyPair(data["edge-client.pem"], data["edge-client.pem"])
			if err != nil {
				t.Fatal("missing client key")
			}
			trust, _ := s.GetSecretData(ctx, ClusterName, n.EdgeClientTrustSecret)
			roots := x509.NewCertPool()
			roots.AppendCertsFromPEM(trust["edge-client-ca.crt"])
			leaf := pair.Leaf
			sum := sha256.Sum256(leaf.Raw)
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil || len(leaf.URIs) != 1 || leaf.URIs[0].String() != "spiffe://proxcloud/vault-edge/"+in.ID || len(leaf.ExtKeyUsage) != 1 || len(leaf.DNSNames) != 0 || hex.EncodeToString(sum[:]) != in.Status.Vault.Native.ClientLeafSHA256 {
				t.Fatal("wrong edge identity")
			}
			dig(dep, "spec", "template", "metadata").(map[string]any)["annotations"] = map[string]any{"changed": "true"}
			if verifyNativeEdge(ctx, in, w) == nil {
				t.Fatal("admission accepted drift")
			}
			if _, err := enrollNativeEdge(ctx, in, b.BOM, s, w, n.TLSSecret, signIn, nil, checkpoint); err == nil {
				t.Fatal("same Secret re-enrolled drift")
			}
		})
	}
}

// The signing CA is made by the operator. The plain openssl req -x509 states no
// key usage, which limits nothing; one that states another use may not sign.
func TestVaultNativeOperatorCA(t *testing.T) {
	in, sec, _, _ := nativeSite(t)
	s, w := RollClients(t.Context(), in, sec)
	n := in.Spec.Vault.Native
	public, err := w.GetSecretData(t.Context(), FeatureVault, n.PublicCertificateSecret)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := s.GetSecretData(t.Context(), ClusterName, n.EdgeClientTrustSecret)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(trust["edge-client-ca.crt"], trust["edge-client-ca.key"])
	if err != nil {
		t.Fatal(err)
	}
	for usage, ok := range map[x509.KeyUsage]bool{0: true, x509.KeyUsageCertSign: true, x509.KeyUsageCRLSign: false} {
		ca := *pair.Leaf
		ca.KeyUsage, ca.ExtraExtensions = usage, nil
		der, err := x509.CreateCertificate(rand.Reader, &ca, &ca, pair.Leaf.PublicKey, pair.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		trust["edge-client-ca.crt"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if _, pin, err := nativeBundle(in, public, trust, time.Now()); (err == nil && pin != "") != ok {
			t.Error("key usage", usage, err)
		}
	}
}

// The browser console comes and goes with a new bundle. In between, what was
// recorded decides, and a rotation that does not name it keeps it.
func TestVaultNativeConsoleSwitch(t *testing.T) {
	const signIn = "https://id.example.invalid"
	ctx := t.Context()
	in, sec, seed, wl := nativeSite(t)
	b, _ := Current()
	appPath := appsPath + applicationName(*b.Feature(FeatureVault))
	name := "bao-" + in.ID + "-native"
	s, w := RollClients(ctx, in, sec)
	on, off := true, false
	enroll := func(bundle, origin string, ui *bool) (bool, error) {
		return enrollNativeEdge(ctx, in, b.BOM, s, w, bundle, origin, ui, func() error { return nil })
	}
	if _, err := enroll(in.Spec.Vault.Native.TLSSecret, "", &on); err == nil || in.Status.Vault.Native.TLSSecretUID != "" {
		t.Fatal("switched on without a sign-in", err)
	}
	for i, tc := range []struct {
		ui   *bool
		want bool
	}{{&on, true}, {nil, true}, {&off, false}, {nil, false}} {
		bundle := in.Spec.Vault.Native.TLSSecret
		if i > 0 {
			bundle = "vault-edge-next-" + string(rune('0'+i))
		}
		if ready, err := enroll(bundle, signIn, tc.ui); ready || err != nil {
			t.Fatal(i, ready, err)
		}
		app := seed.obj(appPath)
		values := dig(app, "spec", "source", "helm", "valuesObject")
		if (dig(values, "ui", "enabled") == true) != tc.want || in.Status.Vault.Native.UI != tc.want {
			t.Fatal(i, "values", dig(values, "ui"), in.Status.Vault.Native.UI)
		}
		if v := in.recordedVault(); v == nil || v.UI != tc.want {
			t.Fatal(i, "the next run would switch it")
		}
		// Argo CD brings the other configuration and the new bundle.
		cfg, _ := renderNativeConfig(in, tc.want)
		cm := object("v1", "ConfigMap", FeatureVault, nativeConfigName(name, cfg))
		cm["immutable"], cm["data"] = true, map[string]any{"haproxy.cfg": cfg}
		cm["metadata"].(map[string]any)["uid"] = "90000000-0000-4000-a000-00000000000" + map[bool]string{true: "a", false: "b"}[tc.want]
		wl.put("/api/v1/namespaces/vault/configmaps/"+nativeConfigName(name, cfg), cm)
		vols := dig(wl.obj("/apis/apps/v1/namespaces/vault/deployments/"+name), "spec", "template", "spec", "volumes").([]any)
		dig(vols[0], "configMap").(map[string]any)["name"] = nativeConfigName(name, cfg)
		dig(vols[1], "secret").(map[string]any)["secretName"] = bundle
		syncNativeApp(app)
		wrong := !tc.want
		if _, err := enroll(bundle, signIn, &wrong); err == nil {
			t.Fatal(i, "the same bundle took another choice")
		}
		if ready, err := enroll(bundle, signIn, nil); !ready || err != nil || verifyNativeEdge(ctx, in, w) != nil {
			t.Fatal(i, "not confirmed", ready, err)
		}
		in.Status.Vault.Native.UI = !tc.want
		if verifyNativeEdge(ctx, in, w) == nil {
			t.Fatal(i, "the other configuration passes for this one")
		}
		in.Status.Vault.Native.UI = tc.want
	}
}
