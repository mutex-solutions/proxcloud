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

// Only the Secret UID comes from a create response. The other objects are
// Argo-managed and witnessed after sync. A Secret receipt alone is never ready.
type VaultNativeRecord struct {
	PublicAddress    string `json:"publicAddress"`
	PortalAddress    string `json:"portalAddress"`
	PortalHost       string `json:"portalHost"`
	ClientLeafSHA256 string `json:"clientLeafSha256"`
	ServiceUID       string `json:"serviceUid"`
	DeploymentUID    string `json:"deploymentUid"`
	ConfigUID        string `json:"configUid"`
	PolicyUID        string `json:"policyUid"`
	TLSSecret        string `json:"tlsSecret"`
	TLSSecretUID     string `json:"tlsSecretUid"`
	// UI is the operator's choice to serve the browser console of OpenBao. It
	// comes with a bundle, as every change of the edge does.
	UI bool `json:"ui,omitempty"`
	// Digest of the lifecycle-approved Kubernetes Deployment template after
	// API defaulting and admission; compare live, never learn it on a read.
	PodTemplateSHA256 string `json:"podTemplateSha256"`
}

var nativeConfigTemplate = template.Must(template.New("native").Option("missingkey=error").Parse(deploy.VaultNativeConfig))

func nativeConfig(in *Installation) (string, bool) {
	if in == nil || in.completeVault() == nil {
		return "", false
	}
	n := in.Status.Vault.Native
	v := in.Spec.Vault
	if v.Native == nil || n.TLSSecret != v.Native.TLSSecret || n.PublicAddress != v.Native.PublicAddress || n.PortalAddress != v.Native.PortalAddress || n.PortalHost != v.Native.PortalHost ||
		!sha256Hex.MatchString(n.ClientLeafSHA256) || !sha256Hex.MatchString(n.PodTemplateSHA256) {
		return "", false
	}
	if _, ok := v.Native.endpoints(in.ID, v.Host, v.Address); !ok {
		return "", false
	}
	if in.Status.Vault.Workload.ClientCertSum == n.ClientLeafSHA256 {
		return "", false
	}
	w := in.Status.Vault.Workload
	if !vaultUUIDs(w.NamespaceUID, w.SealSecretUID, w.ClaimUID, w.VolumeUID, n.ServiceUID, n.DeploymentUID, n.ConfigUID, n.PolicyUID, n.TLSSecretUID) {
		return "", false
	}
	return renderNativeConfig(in, n.UI)
}

func renderNativeConfig(in *Installation, ui bool) (string, bool) {
	// The installed chart, not the portal build, determines the immutable ConfigMap's bytes and name.
	var chart Chart
	for _, c := range in.Status.Components {
		if c.Name == FeatureVault {
			chart.Version = c.Version
			break
		}
	}
	v := in.Spec.Vault
	n := v.Native
	var b strings.Builder
	if nativeConfigTemplate.Execute(&b, map[string]any{"Chart": chart, "Values": map[string]any{"privateHost": v.Host, "ui": map[string]any{"enabled": ui}, "native": map[string]any{"portalHost": n.PortalHost, "portalAddress": n.PortalAddress}}}) != nil {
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
	_, err := s.vaultEdge(ctx, id, pin)
	return err
}

func (s *Store) vaultEdge(ctx context.Context, id, pin string) (*Installation, error) {
	if s == nil || s.DB == nil || !vaultInstallationID.MatchString(id) || !sha256Hex.MatchString(pin) {
		return nil, vault.ErrDenied
	}
	in, err := s.vaultInstallation(ctx, id, true)
	if err != nil || in == nil || in.Status.Vault == nil || !in.vaultRuntimeMatches() || in.Status.Providers == nil || in.Status.Providers.Vault == "" || in.Status.Vault.Native.ClientLeafSHA256 != pin {
		return nil, vault.ErrDenied
	}
	if _, ok := nativeConfig(in); !ok {
		return nil, vault.ErrDenied
	}
	return in, nil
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
	if p := vaultProofOf(ctx, in); p != nil && p.native {
		return nil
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
	observed := in.Status.Vault.Native
	if inspectNativeEdge(ctx, in, wl, cfg, &observed) != nil || observed != in.Status.Vault.Native {
		return vault.ErrUnavailable
	}
	return nil
}

func nativeNamespace(ctx context.Context, in *Installation, wl nativeInventory) bool {
	ns, err := wl.GetNamespace(ctx, FeatureVault)
	return err == nil && ns["kind"] == "Namespace" && str(ns, "metadata", "name") == FeatureVault && str(ns, "metadata", "namespace") == "" &&
		str(ns, "metadata", "uid") == in.Status.Vault.Workload.NamespaceUID && dig(ns, "metadata", "deletionTimestamp") == nil
}

func nativeSecret(ctx context.Context, wl nativeInventory, n *VaultNativeRecord) (map[string]any, bool) {
	secret, err := wl.GetCore(ctx, "secrets", FeatureVault, n.TLSSecret)
	return secret, err == nil && secret["kind"] == "Secret" && str(secret, "metadata", "namespace") == FeatureVault && str(secret, "metadata", "name") == n.TLSSecret &&
		vaultUUIDs(n.TLSSecretUID) && str(secret, "metadata", "uid") == n.TLSSecretUID && secret["immutable"] == true && dig(secret, "metadata", "deletionTimestamp") == nil
}

// Fill only the stateless Argo objects. Neither caller may infer the Secret
// identity from a GET. Admission compares this observation without saving it.
func inspectNativeEdge(ctx context.Context, in *Installation, wl nativeInventory, cfg string, n *VaultNativeRecord) error {
	name := "bao-" + in.ID + "-native"
	configName, secretName := nativeConfigName(name, cfg), n.TLSSecret
	labels := map[string]any{"app": "proxcloud-vault-native", "installation": in.ID}
	match := func(o map[string]any, kind, name string) bool {
		return o["kind"] == kind && str(o, "metadata", "namespace") == FeatureVault && str(o, "metadata", "name") == name && vaultClusterID.MatchString(str(o, "metadata", "uid")) && dig(o, "metadata", "deletionTimestamp") == nil
	}
	if !nativeNamespace(ctx, in, wl) {
		return vault.ErrUnavailable
	}
	cm, err := wl.GetCore(ctx, "configmaps", FeatureVault, configName)
	n.ConfigUID = str(cm, "metadata", "uid")
	if err != nil || !match(cm, "ConfigMap", configName) || cm["immutable"] != true || !reflect.DeepEqual(cm["data"], map[string]any{"haproxy.cfg": cfg}) || cm["binaryData"] != nil {
		return vault.ErrUnavailable
	}
	service, err := wl.GetCore(ctx, "services", FeatureVault, name)
	n.ServiceUID = str(service, "metadata", "uid")
	ports, _ := dig(service, "spec", "ports").([]any)
	ips, _ := dig(service, "status", "loadBalancer", "ingress").([]any)
	if err != nil || !match(service, "Service", name) || str(service, "spec", "type") != "LoadBalancer" || dig(service, "spec", "allocateLoadBalancerNodePorts") != false || str(service, "spec", "externalTrafficPolicy") != "Local" || !reflect.DeepEqual(dig(service, "spec", "selector"), labels) || len(ports) != 1 || dig(ports[0], "port") != float64(443) || dig(ports[0], "targetPort") != "public" || dig(ports[0], "protocol") != "TCP" || dig(ports[0], "nodePort") != nil || len(ips) != 1 || dig(ips[0], "ip") != n.PublicAddress {
		return vault.ErrUnavailable
	}
	dep, err := wl.GetCR(ctx, "apps", "v1", "deployments", FeatureVault, name)
	n.DeploymentUID = str(dep, "metadata", "uid")
	if err != nil || !match(dep, "Deployment", name) || !reflect.DeepEqual(dig(dep, "spec", "selector", "matchLabels"), labels) || dig(dep, "spec", "replicas") != float64(1) || dig(dep, "status", "updatedReplicas") != float64(1) || dig(dep, "status", "readyReplicas") != float64(1) || dig(dep, "status", "replicas") != float64(1) || dig(dep, "metadata", "generation") == nil || dig(dep, "metadata", "generation") != dig(dep, "status", "observedGeneration") {
		return vault.ErrUnavailable
	}
	tpl := dig(dep, "spec", "template")
	raw, err := json.Marshal(tpl)
	h := sha256.Sum256(raw)
	containers, _ := dig(tpl, "spec", "containers").([]any)
	n.PodTemplateSHA256 = hex.EncodeToString(h[:])
	if err != nil || len(containers) != 1 || dig(containers[0], "name") != "native" || dig(containers[0], "image") != "docker.io/library/haproxy@sha256:8c2b495613c8d6181021046ed1d4601f1b0639706d83fbe3d90d77cac09ddd6a" || !reflect.DeepEqual(dig(containers[0], "command"), []any{"haproxy", "-W", "-db", "-f", "/config/haproxy.cfg"}) || dig(tpl, "spec", "automountServiceAccountToken") != false {
		return vault.ErrUnavailable
	}
	c := containers[0]
	public, _ := dig(c, "ports").([]any)
	if len(public) != 1 || dig(public[0], "name") != "public" || dig(public[0], "containerPort") != float64(8443) || dig(public[0], "protocol") != "TCP" ||
		!reflect.DeepEqual(dig(tpl, "metadata", "labels"), labels) || dig(tpl, "spec", "hostNetwork") == true || dig(tpl, "spec", "initContainers") != nil ||
		dig(c, "args") != nil || dig(c, "env") != nil || dig(c, "envFrom") != nil || dig(c, "lifecycle") != nil || dig(c, "securityContext", "privileged") == true ||
		!sameJSON(dig(c, "volumeMounts"), []any{map[string]any{"name": "config", "mountPath": "/config", "readOnly": true}, map[string]any{"name": "tls", "mountPath": "/tls", "readOnly": true}}) {
		return vault.ErrUnavailable
	}
	vols, _ := dig(tpl, "spec", "volumes").([]any)
	if len(vols) != 2 || !slices.ContainsFunc(vols, func(v any) bool {
		return dig(v, "name") == "config" && dig(v, "configMap", "name") == configName && dig(v, "configMap", "items") == nil
	}) || !slices.ContainsFunc(vols, func(v any) bool { return dig(v, "name") == "tls" && dig(v, "secret", "secretName") == secretName }) {
		return vault.ErrUnavailable
	}
	pol, err := wl.GetCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", FeatureVault, name)
	n.PolicyUID = str(pol, "metadata", "uid")
	want := map[string]any{"endpointSelector": map[string]any{"matchLabels": labels}, "ingress": []any{map[string]any{"fromEntities": []any{"all"}, "toPorts": nativePorts("8443")}}, "egress": []any{map[string]any{"toCIDR": []any{n.PortalAddress + "/32"}, "toPorts": nativePorts("9446")}}}
	if err != nil || !match(pol, "CiliumNetworkPolicy", name) || !reflect.DeepEqual(pol["spec"], want) || pol["specs"] != nil {
		return vault.ErrUnavailable
	}
	if _, ok := nativeSecret(ctx, wl, n); !ok {
		return vault.ErrUnavailable
	}
	return nil
}
func nativePorts(port string) []any {
	return []any{map[string]any{"ports": []any{map[string]any{"port": port, "protocol": "TCP"}}}}
}
