package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"text/template"

	"github.com/mutex-solutions/proxcloud/deploy"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// Created-object UIDs and the dedicated edge client leaf fingerprint are
// recorded by trusted lifecycle code, never supplied by a native caller. This
// release does not adopt an existing edge or fabricate missing acknowledgments.
type VaultNativeRecord struct {
	PublicAddress    string `json:"publicAddress"`
	PortalAddress    string `json:"portalAddress"`
	PortalHost       string `json:"portalHost"`
	ClientLeafSHA256 string `json:"clientLeafSha256"`
	ServiceUID       string `json:"serviceUid"`
	DeploymentUID    string `json:"deploymentUid"`
	ConfigUID        string `json:"configUid"`
	PolicyUID        string `json:"policyUid"`
	TLSSecretUID     string `json:"tlsSecretUid"`
	// Digest of the lifecycle-approved Kubernetes Deployment template after
	// API defaulting and admission; compare live, never learn it on a read.
	PodTemplateSHA256 string `json:"podTemplateSha256"`
}

var nativeConfigTemplate = template.Must(template.New("native").Option("missingkey=error").Parse(deploy.VaultNativeConfig))

func nativeConfig(in *Installation) (string, bool) {
	if in == nil || in.recordedVault() == nil {
		return "", false
	}
	n := in.Status.Vault.Native
	v := in.Spec.Vault
	if v.Native == nil || n.PublicAddress != v.Native.PublicAddress || n.PortalAddress != v.Native.PortalAddress || n.PortalHost != v.Native.PortalHost ||
		!sha256Hex.MatchString(n.ClientLeafSHA256) || !sha256Hex.MatchString(n.PodTemplateSHA256) {
		return "", false
	}
	if _, ok := v.Native.endpoints(in.ID, v.Host, v.Address); !ok {
		return "", false
	}
	if in.Status.Vault.Workload.ClientCertSum == n.ClientLeafSHA256 {
		return "", false
	}
	seen := map[string]bool{in.Status.Vault.Workload.SealSecretUID: true, in.Status.Vault.Workload.NamespaceUID: true}
	for _, id := range []string{n.ServiceUID, n.DeploymentUID, n.ConfigUID, n.PolicyUID, n.TLSSecretUID} {
		if !vaultClusterID.MatchString(id) || seen[id] {
			return "", false
		}
		seen[id] = true
	}
	var b strings.Builder
	if nativeConfigTemplate.Execute(&b, map[string]any{"Values": map[string]any{"privateHost": v.Host, "native": map[string]any{"portalHost": n.PortalHost, "portalAddress": n.PortalAddress}}}) != nil {
		return "", false
	}
	return strings.TrimSpace(b.String()) + "\n", true
}

// Keep the content-addressed ConfigMap name in sync with the chart template.
func nativeConfigName(edgeName, cfg string) string {
	sum := sha256.Sum256([]byte(cfg))
	return edgeName + "-" + hex.EncodeToString(sum[:16])
}

func (s *Store) VaultEdgeIdentity(ctx context.Context, id, pin string) error {
	if s == nil || s.DB == nil || !vaultInstallationID.MatchString(id) || !sha256Hex.MatchString(pin) {
		return vault.ErrDenied
	}
	in, err := s.vaultInstallation(ctx, id, true)
	if err != nil || in == nil || in.Status.Vault == nil || !in.vaultRuntimeMatches() || in.Status.Providers == nil || in.Status.Providers.Vault == "" || in.Status.Vault.Native.ClientLeafSHA256 != pin {
		return vault.ErrDenied
	}
	if _, ok := nativeConfig(in); !ok {
		return vault.ErrDenied
	}
	return nil
}

type nativeInventory interface {
	GetNamespace(context.Context, string) (map[string]any, error)
	GetCore(context.Context, string, string, string) (map[string]any, error)
	GetCR(context.Context, string, string, string, string, string) (map[string]any, error)
}

// VaultNativeReady is an additional gate inside WithVaultAccess. It says
// nothing about user or application authorization, custody, or backup health.
func (s *Store) VaultNativeReady(ctx context.Context, in *Installation) error {
	if s == nil || s.DB == nil || s.enc == nil || in == nil || !in.vaultRuntimeMatches() || in.Status.Providers == nil || in.Status.Providers.Vault == "" {
		return vault.ErrUnavailable
	}
	if _, ok := nativeConfig(in); !ok {
		return vault.ErrUnavailable
	}
	sec, err := s.Secrets(ctx, in.ID)
	if err != nil || sec == nil || sec.ID != in.ID {
		return vault.ErrUnavailable
	}
	_, wl := RollClients(ctx, in, sec)
	if wl == nil {
		return vault.ErrUnavailable
	}
	return verifyNativeEdge(ctx, in, wl)
}
func verifyNativeEdge(ctx context.Context, in *Installation, wl nativeInventory) error {
	cfg, ok := nativeConfig(in)
	if !ok || wl == nil {
		return vault.ErrUnavailable
	}
	n := in.Status.Vault.Native
	name := "bao-" + in.ID + "-native"
	configName, secretName := nativeConfigName(name, cfg), in.Spec.Vault.Native.TLSSecret
	labels := map[string]any{"app": "proxcloud-vault-native", "installation": in.ID}
	match := func(o map[string]any, kind, name, ns, uid string) bool {
		return o["kind"] == kind && str(o, "metadata", "namespace") == ns && str(o, "metadata", "name") == name && str(o, "metadata", "uid") == uid && dig(o, "metadata", "deletionTimestamp") == nil
	}
	ns, err := wl.GetNamespace(ctx, FeatureVault)
	if err != nil || !match(ns, "Namespace", FeatureVault, "", in.Status.Vault.Workload.NamespaceUID) {
		return vault.ErrUnavailable
	}
	cm, err := wl.GetCore(ctx, "configmaps", FeatureVault, configName)
	if err != nil || !match(cm, "ConfigMap", configName, FeatureVault, n.ConfigUID) || cm["immutable"] != true || str(cm, "data", "haproxy.cfg") != cfg {
		return vault.ErrUnavailable
	}
	service, err := wl.GetCore(ctx, "services", FeatureVault, name)
	ports, _ := dig(service, "spec", "ports").([]any)
	ips, _ := dig(service, "status", "loadBalancer", "ingress").([]any)
	if err != nil || !match(service, "Service", name, FeatureVault, n.ServiceUID) || str(service, "spec", "type") != "LoadBalancer" || dig(service, "spec", "allocateLoadBalancerNodePorts") != false || str(service, "spec", "externalTrafficPolicy") != "Local" || !reflect.DeepEqual(dig(service, "spec", "selector"), labels) || len(ports) != 1 || dig(ports[0], "port") != float64(443) || dig(ports[0], "targetPort") != "public" || dig(ports[0], "nodePort") != nil || len(ips) != 1 || dig(ips[0], "ip") != n.PublicAddress {
		return vault.ErrUnavailable
	}
	dep, err := wl.GetCR(ctx, "apps", "v1", "deployments", FeatureVault, name)
	if err != nil || !match(dep, "Deployment", name, FeatureVault, n.DeploymentUID) || !reflect.DeepEqual(dig(dep, "spec", "selector", "matchLabels"), labels) || dig(dep, "spec", "replicas") != float64(1) || dig(dep, "status", "updatedReplicas") != float64(1) || dig(dep, "status", "readyReplicas") != float64(1) || dig(dep, "status", "replicas") != float64(1) || dig(dep, "metadata", "generation") == nil || dig(dep, "metadata", "generation") != dig(dep, "status", "observedGeneration") {
		return vault.ErrUnavailable
	}
	tpl := dig(dep, "spec", "template")
	raw, err := json.Marshal(tpl)
	h := sha256.Sum256(raw)
	containers, _ := dig(tpl, "spec", "containers").([]any)
	if err != nil || hex.EncodeToString(h[:]) != n.PodTemplateSHA256 || len(containers) != 1 || dig(containers[0], "name") != "native" || dig(containers[0], "image") != "docker.io/library/haproxy@sha256:8c2b495613c8d6181021046ed1d4601f1b0639706d83fbe3d90d77cac09ddd6a" || !reflect.DeepEqual(dig(containers[0], "command"), []any{"haproxy", "-W", "-db", "-f", "/config/haproxy.cfg"}) || dig(tpl, "spec", "automountServiceAccountToken") != false {
		return vault.ErrUnavailable
	}
	vols, _ := dig(tpl, "spec", "volumes").([]any)
	if len(vols) != 2 || !slices.ContainsFunc(vols, func(v any) bool { return dig(v, "configMap", "name") == configName }) || !slices.ContainsFunc(vols, func(v any) bool { return dig(v, "secret", "secretName") == secretName }) {
		return vault.ErrUnavailable
	}
	pol, err := wl.GetCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", FeatureVault, name)
	want := map[string]any{"endpointSelector": map[string]any{"matchLabels": labels}, "ingress": []any{map[string]any{"fromEntities": []any{"all"}, "toPorts": nativePorts("8443")}}, "egress": []any{map[string]any{"toCIDR": []any{n.PortalAddress + "/32"}, "toPorts": nativePorts("9446")}}}
	if err != nil || !match(pol, "CiliumNetworkPolicy", name, FeatureVault, n.PolicyUID) || !reflect.DeepEqual(pol["spec"], want) || pol["specs"] != nil {
		return vault.ErrUnavailable
	}
	secret, err := wl.GetCore(ctx, "secrets", FeatureVault, secretName)
	if err != nil || !match(secret, "Secret", secretName, FeatureVault, n.TLSSecretUID) || secret["immutable"] != true {
		return vault.ErrUnavailable
	}
	return nil
}
func nativePorts(port string) []any {
	return []any{map[string]any{"ports": []any{map[string]any{"port": port, "protocol": "TCP"}}}}
}
