package sandbox

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// FunctionBuildSite contains inputs verified by the platform adapter. A template
// build/import probe is not evidence for function builds. No built-in fetch pin.
type FunctionBuildSite struct {
	RegistryHost, RegistryAddress, PlatformPrefix, FetchImage string
	BuildpacksBuilder, BuildpacksRun                          string
	Mirrors                                                   []string
}

var fetchPin = regexp.MustCompile(`^ghcr\.io/mutex-solutions/proxcloud-function-fetch(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@sha256:[a-f0-9]{64}$`)
var buildHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
var ErrFunctionBuildFence = errors.New("function builds require current site and isolation evidence")

func (v FunctionBuildSite) valid() bool {
	a, err := netip.ParseAddr(v.RegistryAddress)
	if err != nil || !a.Is4() || !a.IsGlobalUnicast() || a.As4()[0] == 0 {
		return false
	}
	prefix, err := netip.ParsePrefix(v.PlatformPrefix)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() == 0 || prefix.Masked().String() != v.PlatformPrefix {
		return false
	}
	if !fetchPin.MatchString(v.FetchImage) || !buildHost.MatchString(v.RegistryHost) {
		return false
	}
	for _, m := range v.Mirrors {
		if !buildHost.MatchString(m) {
			return false
		}
	}
	return true
}

// Match the complete decoded policy shape. In particular, do not treat an
// empty ingress rule as a deny; require explicit deny of all peers. Unknown
// extra allow rules/selectors or a second spec cannot silently broaden access.
func functionBuildPolicy(v FunctionBuildSite) []any {
	type M = map[string]any
	port := func(n, proto string) []any { return []any{M{"ports": []any{M{"port": n, "protocol": proto}}}} }
	endpoint := func(ns, key, val, n, proto string) M {
		return M{"toEndpoints": []any{M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": ns, key: val}}}, "toPorts": port(n, proto)}
	}
	addr := v.RegistryAddress + "/32"
	return []any{M{"endpointSelector": M{}, "ingress": []any{M{}}, "ingressDeny": []any{M{"fromEntities": []any{"all"}}}, "egress": []any{endpoint("kube-system", "k8s:k8s-app", "kube-dns", "53", "ANY"), M{"toCIDR": []any{addr}, "toPorts": port("443", "TCP")}, endpoint("registry", "k8s:app", "proxcloud-registry", "8443", "TCP")}, "egressDeny": []any{M{"toEntities": []any{"host", "remote-node", "kube-apiserver"}}, M{"toCIDR": []any{"0.0.0.0/0"}, "toPorts": port("25", "ANY")}}}, M{"endpointSelector": M{"matchExpressions": []any{M{"key": "k8s:" + LabelImport, "operator": "NotIn", "values": []any{"true"}}}}, "egress": []any{M{"toCIDRSet": []any{M{"cidr": "0.0.0.0/0", "except": []any{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3", addr, v.PlatformPrefix}}}}}}}
}

func (s *Service) FunctionBuildFence(ctx context.Context, v FunctionBuildSite) error {
	api, ok := s.api.(interface {
		DryRunCreatePod(context.Context, string, map[string]any) error
	})
	if !ok || !s.cfg.Shared || !s.cfg.Functions.Enabled || s.cfg.RuntimeClass != "gvisor" || s.cfg.EgressMbps <= 0 || !v.valid() {
		return ErrFunctionBuildFence
	}
	p, err := s.api.GetCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", BuildNamespace, "build-egress")
	if err != nil || p["spec"] != nil || !reflect.DeepEqual(p["specs"], functionBuildPolicy(v)) {
		return ErrFunctionBuildFence
	}
	// Intentionally omit runtimeClassName. Neither successful dry run nor an
	// unrelated 403 (RBAC, quota, etc.) demonstrates this binding is enforced.
	probe := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"generateName": "function-fence-", "namespace": BuildNamespace}, "spec": map[string]any{"automountServiceAccountToken": false, "restartPolicy": "Never", "containers": []any{map[string]any{"name": "check", "image": v.FetchImage, "resources": map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "16Mi"}, "limits": map[string]any{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "16Mi"}}}}}}
	err = api.DryRunCreatePod(ctx, BuildNamespace, probe)
	var ae *kamajik8s.APIError
	if !errors.As(err, &ae) || (ae.Status != 403 && ae.Status != 422) || !strings.Contains(ae.Message, "ValidatingAdmissionPolicy 'proxcloud-build-pods' with binding 'proxcloud-build-pods' denied request: build pods must use runtimeClassName gvisor") {
		return ErrFunctionBuildFence
	}
	return nil
}
