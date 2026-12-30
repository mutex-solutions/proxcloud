package kamajik8s

import (
	"context"
	"strings"
	"time"
)

// DatabaseObjectsLeft uses the strict, bounded Kubernetes inventory reader.
// All chart and operator volume claims and pods carry the database ID as a
// full name component. A terminating or retained object still counts. Never
// authorize a mutation from a name match; this read can only delay cleanup.
func (c *Client) DatabaseObjectsLeft(ctx context.Context, ns, id string) (bool, error) {
	if !volumeNamespace.MatchString(ns) || !volumeNamespace.MatchString(id) {
		return false, errIncompleteVolumes
	}
	if _, err := c.createURL("/"); err != nil {
		return false, errIncompleteVolumes
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	r := volumeReader{client: c, bytesLeft: volumeInventoryBytes, pagesLeft: volumeInventoryPages, seen: map[string]bool{}}
	for _, q := range []struct{ path, kind, ns string }{
		{corePath("pods", ns), "Pod", ns},
		{corePath("persistentvolumeclaims", ns), "PersistentVolumeClaim", ns},
		{clusterPath("", "v1", "persistentvolumes"), "PersistentVolume", ""},
	} {
		items, err := r.list(ctx, q.path, q.kind, q.ns)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			name, _ := metaNameNS(item)
			if q.kind == "PersistentVolume" {
				spec, _ := item["spec"].(map[string]any)
				ref, _ := spec["claimRef"].(map[string]any)
				if ref["namespace"] != ns {
					continue
				}
				name = strValue(ref["name"])
			}
			if strings.Contains("-"+name+"-", "-"+id+"-") {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}
