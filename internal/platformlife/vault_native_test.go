package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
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
	n := VaultNativeRecord{PublicAddress: spec.PublicAddress, PortalAddress: spec.PortalAddress, PortalHost: spec.PortalHost, ClientLeafSHA256: strings.Repeat("4", 64), ServiceUID: uid(1), DeploymentUID: uid(2), ConfigUID: uid(3), PolicyUID: uid(4), TLSSecretUID: uid(5), PodTemplateSHA256: strings.Repeat("9", 64)}
	in.Status.Vault.Native = n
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
	s["spec"] = map[string]any{"type": "LoadBalancer", "allocateLoadBalancerNodePorts": false, "externalTrafficPolicy": "Local", "selector": labels, "ports": []any{map[string]any{"port": float64(443), "targetPort": "public"}}}
	s["status"] = map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": n.PublicAddress}}}}
	d := obj("Deployment", name, "vault", n.DeploymentUID)
	tpl := map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "native", "image": "docker.io/library/haproxy@sha256:8c2b495613c8d6181021046ed1d4601f1b0639706d83fbe3d90d77cac09ddd6a", "command": []any{"haproxy", "-W", "-db", "-f", "/config/haproxy.cfg"}}}, "automountServiceAccountToken": false, "volumes": []any{map[string]any{"configMap": map[string]any{"name": configName}}, map[string]any{"secret": map[string]any{"secretName": spec.TLSSecret}}}}}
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
