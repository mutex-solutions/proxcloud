package platformlife

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// Argo applies the issuer and certificate long after the credential PUT, and
// cert-manager writes the keys again on renewal. Reserve these names at API
// admission, not just in a point-in-time inventory before the first sync.
func vaultACMEGuard(ctx context.Context, wl vaultTLSCluster, id string, o VaultOnboarding, write bool) error {
	type M = map[string]any
	base := "bao-" + id
	name := base + "-acme-" + o.NamespaceUID
	solver, account, serving := base+"-acme-cloudflare", base+"-acme-account-key", base+"-public-tls"
	// Do not restrict an existing issuer or key while installing the guard.
	if write && o.Phase == vaultNamespaceReady && !vaultACMEVacant(ctx, wl, base) {
		return ErrVaultTLS
	}
	rule := func(group, resource string) M {
		return M{"apiGroups": []any{group}, "apiVersions": []any{"v1"}, "resources": []any{resource}, "operations": []any{"CREATE", "UPDATE"}, "scope": "Namespaced"}
	}
	// Match by object name even on a collection POST. An unrelated Certificate
	// must not be able to direct the same controller at a reserved Secret.
	match := fmt.Sprintf(`request.resource.resource == "secrets" ? object.metadata.name in [%q, %q, %q] :
		request.resource.resource == "issuers" ? object.metadata.name == %q :
		object.metadata.name == %q || object.spec.secretName in [%q, %q, %q]`, solver, account, serving, base+"-acme", base+"-public", solver, account, serving)
	const deny = "Vault certificate ownership mismatch"
	// Admission exposes the namespace as JSON (uid), but older CEL schemas
	// declare UID instead. Resolve just this field on the runtime map.
	check := fmt.Sprintf(`dyn(namespaceObject.metadata).uid == %q && namespaceObject.status.phase == "Active" &&
		(object.metadata.name == %q && request.resource.resource == "secrets" ?
			object.metadata.labels["proxcloud.io/vault-operation"] == %q :
			request.resource.resource == "secrets" ? request.userInfo.username == "system:serviceaccount:cert-manager:cert-manager" :
			request.userInfo.username == "system:serviceaccount:kube-system:%s" &&
			(request.resource.resource != "certificates" || (object.metadata.name == %q && object.spec.secretName == %q))) &&
		(request.resource.resource == "secrets" && object.metadata.name == %q ? oldObject == null :
			object.metadata.labels["installation"] == %q && (oldObject == null || oldObject.metadata.labels["installation"] == %q))`,
		o.NamespaceUID, solver, o.Operation, argoManager, base+"-public", serving, account, id, id)
	policy := M{"failurePolicy": "Fail", "matchConstraints": M{
		"matchPolicy": "Equivalent", "namespaceSelector": M{"matchLabels": M{"kubernetes.io/metadata.name": FeatureVault}}, "objectSelector": M{},
		"resourceRules": []any{rule("", "secrets"), rule("cert-manager.io", "issuers"), rule("cert-manager.io", "certificates")},
	}, "matchConditions": []any{M{"name": "vault-acme", "expression": match}}, "validations": []any{M{"expression": check, "message": deny}}}
	// Keep the guard if the namespace goes away: Argo may still be syncing.
	labels := vaultTLSLabels(id, o)
	for _, resource := range []struct {
		kind, plural string
		spec         M
	}{
		{"ValidatingAdmissionPolicy", "validatingadmissionpolicies", policy},
		{"ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings", M{"policyName": name, "validationActions": []any{"Deny"}}},
	} {
		live, err := wl.GetClusterScoped(ctx, admissionGroup, "v1", resource.plural, name)
		if err == nil && live == nil && write && o.Phase == vaultNamespaceReady {
			obj := object(admissionGroup+"/v1", resource.kind, "", name)
			obj["metadata"].(M)["labels"] = labels
			obj["spec"] = resource.spec
			live, err = wl.CreateManagedObject(ctx, obj)
		}
		if err != nil || live["kind"] != resource.kind || str(live, "metadata", "name") != name || dig(live, "metadata", "deletionTimestamp") != nil ||
			!reflect.DeepEqual(dig(live, "metadata", "labels"), labels) || !reflect.DeepEqual(live["spec"], resource.spec) {
			return ErrVaultTLS
		}
	}
	if write {
		return nil // token rotation need not see empty names after issuance
	}
	// Before permitting the first Application, require the binding to be in
	// force and check for collisions that predate it. An arbitrary 403 is not proof.
	err := wl.DryRunMergePatchCore(ctx, "secrets", FeatureVault, solver, M{"metadata": M{"labels": M{"installation": "invalid"}}})
	var api *kamajik8s.APIError
	if !errors.As(err, &api) || (api.Status != 403 && api.Status != 422) || !strings.Contains(api.Message, "ValidatingAdmissionPolicy '"+name+"' with binding '"+name+"' denied request: "+deny) {
		return ErrVaultTLS
	}
	if !vaultACMEVacant(ctx, wl, base) {
		return ErrVaultTLS
	}
	return nil
}

func vaultACMEVacant(ctx context.Context, wl vaultTLSCluster, base string) bool {
	for kind, suffix := range map[string]string{"issuers": "-acme", "certificates": "-public"} {
		if obj, err := wl.GetCR(ctx, "cert-manager.io", "v1", kind, FeatureVault, base+suffix); err != nil || obj != nil {
			return false
		}
	}
	for _, key := range []string{base + "-acme-account-key", base + "-public-tls"} {
		if obj, err := wl.GetCore(ctx, "secrets", FeatureVault, key); err != nil || obj != nil {
			return false
		}
	}
	return true
}
