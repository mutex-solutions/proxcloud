package project

// gpuquota.go — the tier-1 GPU quota gate. Per-project limits live on the project doc as
// quota.gpu = {"<model>": n, "*": n} (admin-managed via PUT /admin/project/{id}/quota;
// model names use the shared alias vocabulary, e.g. "a100-80gb"). Enforcement happens HERE,
// at the ProxCloud create/resize gate — nothing is pushed to the provider.

import (
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// gpuLimitFor resolves the project limit for a GPU model: the exact model key, else the
// "*" wildcard, else unlimited (limited=false).
func gpuLimitFor(quota map[string]any, model string) (limit int, limited bool) {
	limits := gpuQuotaLimits(quota)
	if value, ok := limits[cloud.NormalizeGPUAlias(model)]; ok {
		return value, true
	}
	if value, ok := limits["*"]; ok {
		return value, true
	}
	return 0, false
}

func gpuQuotaLimits(quota map[string]any) map[string]int {
	out := map[string]int{}
	sources := map[string]string{}
	gpu, ok := quota["gpu"].(map[string]any)
	if !ok {
		return out
	}
	for model, raw := range gpu {
		trimmed := strings.TrimSpace(model)
		canonical := cloud.NormalizeGPUAlias(trimmed)
		if trimmed == "*" {
			canonical = "*"
		}
		if canonical == "" {
			continue
		}
		value, ok := toDecAny(raw)
		if !ok || value.IsNegative() || !value.Equal(value.Truncate(0)) {
			continue
		}
		previous, exists := sources[canonical]
		canonicalSource := trimmed == canonical
		previousCanonical := previous == canonical
		if exists && !canonicalSource && (previousCanonical || trimmed >= previous) {
			continue
		}
		out[canonical] = int(value.IntPart())
		sources[canonical] = trimmed
	}
	return out
}
