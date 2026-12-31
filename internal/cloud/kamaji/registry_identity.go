package kamaji

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
)

// RegistryIdentityNodeLabel is the label, with the value "1", of a node whose kubelet the chart's bootstrap set up for
// this registry host (templates/node-groups.yaml writes it).
func RegistryIdentityNodeLabel(host string) string {
	sum := sha256.Sum256([]byte(host))
	return fmt.Sprintf("proxcloud.io/registry-identity-%x", sum[:8])
}

// RegistryIdentityConfig reports whether the live, owned chart configures this registry on its workers.
// The inventory's Kubernetes version can lag a chart update, so use the same values as the chart.
func (s *Service) RegistryIdentityConfig(ctx context.Context, projectID, clusterID, host string) (version string, configured bool, err error) {
	app, err := s.liveApp(ctx, clusterID)
	if err != nil {
		return "", false, err
	}
	if !managedBy(app) || digStr(app, "metadata", "labels", LabelService) != s.serviceID || digStr(app, "metadata", "labels", LabelProject) != projectID {
		return "", false, fmt.Errorf("kamaji: cluster %s: %w", clusterID, ErrNoCluster)
	}
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	return digStr(values, "kubernetesVersion"),
		chartAtLeast(digStr(app, "spec", "source", "targetRevision"), RegistryIdentityChartVersion) &&
			registryIdentityHasHost(dig(values, "registryIdentity", "hosts"), host), nil
}

func registryIdentityHasHost(hosts any, host string) bool {
	switch h := hosts.(type) {
	case []any: // Application read from Kubernetes
		return slices.ContainsFunc(h, func(v any) bool { s, ok := v.(string); return ok && s == host })
	case []string:
		return slices.Contains(h, host)
	default:
		return false
	}
}
