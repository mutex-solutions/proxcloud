package kamajik8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"
)

func decodeServiceInventory(raw []byte, out any) error {
	// Reuse the bounded inventory decoder that rejects duplicate JSON keys,
	// which would otherwise silently overwrite identity, type or continuation.
	bad := errors.New("invalid Service inventory JSON")
	if !utf8.Valid(raw) {
		return bad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := inventoryValue(d, 0)
	page, ok := v.(map[string]any)
	if err != nil || !ok {
		return bad
	}
	if _, err := d.Token(); err != io.EOF {
		return bad
	}
	*out.(*map[string]any) = page
	return nil
}

// GetServiceForCleanup checks the exact identity of the Service. Only a 404
// means absent; malformed or ambiguous successful responses return an error.
// This is separate from GetService, which serves endpoint projection.
func (c *Client) GetServiceForCleanup(ctx context.Context, ns, name string) (map[string]any, error) {
	path := fmt.Sprintf(pathServices, url.PathEscape(ns)) + "/" + url.PathEscape(name)
	svc, _, err := c.sendDecoded(ctx, http.MethodGet, path, nil, nil, "", nil, maxAnswer, decodeServiceInventory)
	if NotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	meta, _ := svc["metadata"].(map[string]any)
	if svc["apiVersion"] != "v1" || svc["kind"] != "Service" || meta["namespace"] != ns || meta["name"] != name {
		return nil, fmt.Errorf("kubernetes api: invalid Service identity for %s/%s", ns, name)
	}
	return svc, nil
}

// ListServices reads all Services in a namespace at one resource version, or
// returns an error without partial results. Unlike the generic display lists,
// callers use this inventory to decide whether deletion cleanup can proceed.
func (c *Client) ListServices(ctx context.Context, ns string) ([]map[string]any, error) {
	path := fmt.Sprintf(pathServices, url.PathEscape(ns))
	return c.completeInventory(ctx, ns, path, "v1", "Service")
}

func (c *Client) completeInventory(ctx context.Context, ns, path, version, kind string) ([]map[string]any, error) {
	query := url.Values{}
	left, limit := max(c.maxList, maxAnswer), listPage
	seenCursors, seenNames := map[string]bool{}, map[string]bool{}
	var revision string
	var services []map[string]any
	expected := -1
	incomplete := fmt.Errorf("kubernetes api: incomplete %s inventory in namespace %s", kind, ns)
	for {
		query.Set("limit", strconv.Itoa(limit))
		page, size, err := c.sendDecoded(ctx, http.MethodGet, path, query, nil, "", nil, min(left, maxAnswer), decodeServiceInventory)
		if errors.Is(err, errTooLarge) && limit > 1 {
			// Retry the same continuation with fewer items. A server may ignore
			// the limit; a complete page within the byte budget still counts.
			limit = max(limit/5, 1)
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		meta, _ := page["metadata"].(map[string]any)
		rv := strValue(meta["resourceVersion"])
		items, itemsOK := page["items"].([]any)
		if page["kind"] != kind+"List" || page["apiVersion"] != version || rv == "" || (revision != "" && revision != rv) || !itemsOK {
			return nil, incomplete
		}
		revision = rv
		for _, raw := range items {
			svc, _ := raw.(map[string]any)
			fields, _ := svc["metadata"].(map[string]any)
			name := strValue(fields["name"])
			if name == "" || fields["namespace"] != ns || seenNames[name] {
				return nil, incomplete
			}
			if got, exists := svc["kind"]; exists && got != kind {
				return nil, incomplete
			}
			if got, exists := svc["apiVersion"]; exists && got != version {
				return nil, incomplete
			}
			if raw, exists := fields["labels"]; exists {
				labels, ok := raw.(map[string]any)
				if !ok {
					return nil, incomplete
				}
				for _, rawLabel := range labels {
					if _, ok := rawLabel.(string); !ok {
						return nil, incomplete
					}
				}
			}
			spec, _ := svc["spec"].(map[string]any)
			if kind == "Service" && strValue(spec["type"]) == "" {
				return nil, incomplete
			}
			if kind != "Service" && (!volumeIdentifier(fields["uid"]) || !volumeIdentifier(fields["resourceVersion"])) {
				return nil, incomplete
			}
			seenNames[name] = true
			services = append(services, svc)
		}
		next, nextOK := meta["continue"].(string)
		if _, exists := meta["continue"]; exists && !nextOK {
			return nil, incomplete
		}
		if raw, exists := meta["remainingItemCount"]; exists {
			num, ok := raw.(json.Number)
			count, err := num.Int64()
			if !ok || err != nil || count < 0 || count > int64(left) || (count == 0) != (next == "") {
				return nil, incomplete
			}
			total := len(services) + int(count)
			if expected >= 0 && total != expected {
				return nil, incomplete
			}
			expected = total
		}
		if next == "" {
			if expected >= 0 && len(services) != expected {
				return nil, incomplete
			}
			return services, nil
		}
		left -= size
		if len(next) > 4096 || seenCursors[next] || left <= 0 || (expected >= 0 && len(services) >= expected) {
			return nil, incomplete
		}
		seenCursors[next] = true
		query.Set("continue", next)
	}
}
