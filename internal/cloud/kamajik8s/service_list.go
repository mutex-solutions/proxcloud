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

func decodeServiceList(raw []byte, out any) error {
	// Reuse the bounded inventory decoder that rejects duplicate JSON keys,
	// which would otherwise silently overwrite items or the continuation.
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

// ListServices reads all Services in a namespace at one resource version, or
// returns an error without partial results. Unlike the generic display lists,
// callers use this inventory to decide whether deletion cleanup can proceed.
func (c *Client) ListServices(ctx context.Context, ns string) ([]map[string]any, error) {
	path := fmt.Sprintf(pathServices, url.PathEscape(ns))
	query := url.Values{"limit": {strconv.Itoa(listPage)}}
	left := max(c.maxList, maxAnswer)
	seenCursors, seenNames := map[string]bool{}, map[string]bool{}
	var revision string
	var services []map[string]any
	expected := -1
	incomplete := fmt.Errorf("kubernetes api: incomplete Service inventory in namespace %s", ns)
	for {
		page, size, err := c.sendDecoded(ctx, http.MethodGet, path, query, nil, "", nil, min(left, maxAnswer), decodeServiceList)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		meta, _ := page["metadata"].(map[string]any)
		rv := strValue(meta["resourceVersion"])
		items, itemsOK := page["items"].([]any)
		if page["kind"] != "ServiceList" || page["apiVersion"] != "v1" || rv == "" || (revision != "" && revision != rv) || !itemsOK || len(items) > listPage {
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
			if kind, exists := svc["kind"]; exists && kind != "Service" {
				return nil, incomplete
			}
			if version, exists := svc["apiVersion"]; exists && version != "v1" {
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
			if strValue(spec["type"]) == "" {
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
