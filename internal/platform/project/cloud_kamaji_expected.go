package project

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A baseline is the customer's desired settings by group name, not a copy of
// the changing machine status. Nil means the caller did not ask for a check.
type nodeGroupBaseline map[string]string

func expectedNodeGroups(data map[string]any) (nodeGroupBaseline, error) {
	raw, present := data["expected"]
	if !present {
		return nil, nil
	}
	obj, _ := raw.(map[string]any)
	groups, _ := obj["nodeGroups"].([]any)
	bad := httpx.BadRequest("expected must contain nodeGroups as read from data.cluster.node_groups")
	if len(obj) != 1 || len(groups) == 0 {
		return nil, bad
	}
	rows := make([]map[string]any, len(groups))
	for i, item := range groups {
		rows[i], _ = item.(map[string]any)
	}
	baseline, ok := nodeGroupSettings(rows)
	if !ok {
		return nil, bad
	}
	return baseline, nil
}

// Both the GET response and the live Application pass through NodeGroupsFromValues.
// Compare settings that SET_NODE_GROUPS replaces. The read shape uses snake_case;
// treating these as create inputs would silently drop the flavor and root disk.
func nodeGroupSettings(rows []map[string]any) (nodeGroupBaseline, bool) {
	settings := make(nodeGroupBaseline, len(rows))
	for _, row := range rows {
		for k, v := range row {
			switch k {
			case "image_id", "gpu_count", "gpu_model", "placement", "most", "replicas", "ready_replicas", "phase", "progress":
				// Resolved by the platform or observed on running machines.
			case "name", "flavor_id", "count", "root_volume_gib", "image_variant", "labels", "taints", "autoscale", "min", "max":
				if v == nil {
					return nil, false
				}
			default:
				return nil, false // never silently ignore a misspelled setting
			}
		}
		name, flavor := strAny(row["name"]), strAny(row["flavor_id"])
		if !kamaji.ValidNodeGroupName(name) || flavor == "" || settings[name] != "" {
			return nil, false
		}
		// JSON gives the same spelling to integral counts from Go and from
		// the wire, and orders object keys, including the customer's labels.
		g := map[string]any{"flavor_id": flavor, "root_volume_gib": row["root_volume_gib"]}
		auto, isBool := row["autoscale"].(bool)
		if row["autoscale"] != nil && !isBool {
			return nil, false
		}
		if auto {
			g["min"], g["max"] = row["min"], row["max"]
		} else {
			if row["min"] != nil || row["max"] != nil {
				return nil, false
			}
			g["count"] = row["count"]
		}
		for _, field := range []string{"root_volume_gib", "count", "min", "max"} {
			if v, required := g[field]; required {
				n := intAny(v)
				if n < 1 || (v != n && v != float64(n)) {
					return nil, false
				}
			}
		}
		if auto && (intAny(g["min"]) > intAny(g["max"]) || row["count"] != nil && row["count"] != row["min"]) {
			return nil, false
		}
		if raw, found := row["image_variant"]; found {
			variant, ok := raw.(string)
			if !ok {
				return nil, false
			}
			if variant != "" {
				g["image_variant"] = variant
			}
		}
		if raw, found := row["labels"]; found {
			labels, ok := raw.(map[string]any)
			if !ok {
				return nil, false
			}
			for _, v := range labels {
				if _, ok := v.(string); !ok {
					return nil, false
				}
			}
			if len(labels) > 0 {
				g["labels"] = labels
			}
		}
		if raw, found := row["taints"]; found {
			items, ok := raw.([]any)
			if !ok {
				return nil, false
			}
			taints := make([]string, len(items))
			for i, item := range items {
				kv, effect, ok := strings.Cut(strAny(item), ":")
				key, value, _ := strings.Cut(kv, "=")
				if !ok || key == "" || !kamaji.ValidTaintEffects[effect] {
					return nil, false
				}
				taints[i] = key + "=" + value + ":" + effect
			}
			if len(taints) > 0 {
				slices.Sort(taints)
				g["taints"] = taints
			}
		}
		encoded, err := json.Marshal(g)
		if err != nil {
			return nil, false
		}
		settings[name] = string(encoded)
	}
	return settings, true
}

func (expected nodeGroupBaseline) unchanged(values map[string]any) error {
	if expected == nil {
		return nil
	}
	raw, _ := values["nodeGroups"].([]any)
	live := kamaji.NodeGroupsFromValues(values)
	actual, ok := nodeGroupSettings(live)
	if !ok || len(raw) != len(live) || !maps.Equal(expected, actual) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"The node groups changed since they were read. Read the cluster again before updating.")
	}
	return nil
}
