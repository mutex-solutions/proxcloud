package server

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

// TestOpenAPIRegistryAndS3Shapes covers the registry and S3 area added for #1045: every one of its operations
// has its own success shape, status, parameters and request body instead of the generic Success/Error envelope.
func TestOpenAPIRegistryAndS3Shapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatalf("document: %v", err)
	}
	paths := doc["paths"].(map[string]any)

	wantStatus := map[string]string{
		"GET /api/v1/project/{id}/registry":                     "200",
		"GET /api/v1/project/{id}/registry/repositories":        "200",
		"DELETE /api/v1/project/{id}/registry/tags":             "200",
		"GET /api/v1/project/{id}/registry/mirrors":             "200",
		"PUT /api/v1/project/{id}/registry/mirrors/{host}":      "200",
		"DELETE /api/v1/project/{id}/registry/mirrors/{host}":   "200",
		"POST /api/v1/project/{id}/registry/cluster-access":     "200",
		"GET /api/v1/project/{id}/registry/tokens":              "200",
		"POST /api/v1/project/{id}/registry/tokens":             "200",
		"DELETE /api/v1/project/{id}/registry/tokens/{tokenId}": "200",
		"GET /api/v1/project/{id}/s3-credentials":               "200",
		"POST /api/v1/project/{id}/s3-credentials/rotate":       "200",
		"GET /api/v1/project/{id}/s3-keys":                      "200",
		"POST /api/v1/project/{id}/s3-keys":                     "200",
		"POST /api/v1/project/{id}/s3-keys/{keyId}/rotate":      "200",
		"DELETE /api/v1/project/{id}/s3-keys/{keyId}":           "202",
	}
	registryOps := map[string]bool{
		"GET /api/v1/project/{id}/registry":                     true,
		"GET /api/v1/project/{id}/registry/repositories":        true,
		"DELETE /api/v1/project/{id}/registry/tags":             true,
		"GET /api/v1/project/{id}/registry/mirrors":             true,
		"PUT /api/v1/project/{id}/registry/mirrors/{host}":      true,
		"DELETE /api/v1/project/{id}/registry/mirrors/{host}":   true,
		"POST /api/v1/project/{id}/registry/cluster-access":     true,
		"GET /api/v1/project/{id}/registry/tokens":              true,
		"POST /api/v1/project/{id}/registry/tokens":             true,
		"DELETE /api/v1/project/{id}/registry/tokens/{tokenId}": true,
	}
	bodyOps := map[string]bool{
		"PUT /api/v1/project/{id}/registry/mirrors/{host}":  true,
		"POST /api/v1/project/{id}/registry/cluster-access": true,
		"POST /api/v1/project/{id}/registry/tokens":         true,
		"POST /api/v1/project/{id}/s3-keys":                 true,
	}

	for key, status := range wantStatus {
		method, path, _ := strings.Cut(key, " ")
		item, ok := paths[path].(map[string]any)
		if !ok {
			t.Fatalf("%s: path missing", key)
		}
		op, ok := item[strings.ToLower(method)].(map[string]any)
		if !ok {
			t.Fatalf("%s: operation missing", key)
		}
		if got := op["operationId"]; got == "" {
			t.Errorf("%s: no operationId", key)
		}
		responses, ok := op["responses"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no responses", key)
		}
		var success2xx []string
		for code := range responses {
			if strings.HasPrefix(code, "2") {
				success2xx = append(success2xx, code)
			}
		}
		if !slices.Equal(success2xx, []string{status}) {
			t.Errorf("%s: 2xx responses %v, want only %s", key, success2xx, status)
		}
		success, ok := responses[status].(map[string]any)
		if !ok {
			t.Fatalf("%s: success response is not an object", key)
		}
		if _, generic := success["$ref"]; generic {
			t.Errorf("%s: success response is still a generic $ref", key)
		}
		if success["description"] == "" || success["description"] == nil {
			t.Errorf("%s: success response has no description", key)
		}
		if status == "202" {
			if _, hasContent := success["content"]; hasContent {
				t.Errorf("%s: 202 response must have no body", key)
			}
		} else {
			content, _ := success["content"].(map[string]any)
			media, _ := content["application/json"].(map[string]any)
			schema, _ := media["schema"].(map[string]any)
			if schema == nil || schema["type"] != "object" {
				t.Errorf("%s: success response has no concrete JSON object schema", key)
			}
		}
		if _, ok := responses["401"]; !ok {
			t.Errorf("%s: missing 401 response", key)
		}
		if _, ok := responses["default"]; !ok {
			t.Errorf("%s: missing default Error response", key)
		}

		params := map[string]map[string]any{}
		var paramRefs []string
		if list, ok := op["parameters"].([]any); ok {
			for _, raw := range list {
				pm := raw.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					paramRefs = append(paramRefs, ref)
					continue
				}
				params[pm["in"].(string)+":"+pm["name"].(string)] = pm
			}
		}
		if params["header:x-service-id"] == nil {
			t.Errorf("%s: missing x-service-id header", key)
		}
		if params["query:serviceId"] == nil {
			t.Errorf("%s: missing serviceId query", key)
		}
		if registryOps[key] && params["query:location"] == nil {
			t.Errorf("%s: missing location query", key)
		}
		if !registryOps[key] && params["query:location"] != nil {
			t.Errorf("%s: unexpected location query", key)
		}
		body, hasBody := op["requestBody"].(map[string]any)
		if !bodyOps[key] {
			checkOpenAPINoRequestBody(t, method, path, op["requestBody"])
		} else if !hasBody {
			t.Errorf("%s: requestBody is not documented", key)
		} else {
			if body["required"] != true {
				t.Errorf("%s: requestBody not required", key)
			}
			content := body["content"].(map[string]any)
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			if schema["type"] != "object" && schema["allOf"] == nil {
				t.Errorf("%s: requestBody has no object schema", key)
			}
		}
		switch key {
		case "DELETE /api/v1/project/{id}/registry/tags":
			if params["query:repository"]["required"] != true || params["query:tag"]["required"] != true {
				t.Errorf("%s: repository and tag must be required", key)
			}
		case "DELETE /api/v1/project/{id}/registry/mirrors/{host}":
			if params["query:confirm"]["required"] != true {
				t.Errorf("%s: confirm must be required", key)
			}
		case "GET /api/v1/project/{id}/s3-keys":
			if params["query:secrets"] == nil {
				t.Errorf("%s: missing secrets query", key)
			}
			wantRefs := []string{"#/components/parameters/OffsetListLimit", "#/components/parameters/OffsetListOffset"}
			if !slices.Equal(paramRefs, wantRefs) {
				t.Errorf("%s: paging refs %v, want %v", key, paramRefs, wantRefs)
			}
		}
		for _, raw := range []any{op["requestBody"], responses[status]} {
			if raw == nil {
				continue
			}
			if hasExamples(t, raw) {
				t.Errorf("%s: secret-sensitive schema carries examples", key)
			}
		}
	}

	// Concrete component schemas and their wire field names.
	wantSchemas := map[string]struct {
		properties []string
		required   []string
	}{
		"RegistryInfo": {
			properties: []string{"functions", "host", "measuredAt", "mirrors", "prefix", "quotaGiB", "retainedTemplateBytes", "state", "templateBytes", "usageStale", "usedBytes"},
			required:   []string{"functions", "host", "prefix", "quotaGiB", "state", "usedBytes"},
		},
		"RegistryMirrorSettings": {
			properties: []string{"anonymous", "anyPublic", "enabled", "hosts", "max"},
			required:   []string{"anonymous", "anyPublic", "enabled", "hosts", "max"},
		},
		"RegistryMirror": {
			properties: []string{"checkedAt", "host", "last429", "limit", "remaining", "retryAt", "state", "updatedAt", "username"},
			required:   []string{"host", "state", "updatedAt"},
		},
		"RegistryToken": {
			properties: []string{"createdAt", "expiresAt", "hint", "id", "kind", "lastUsedAt", "name", "namespace", "projectId", "push", "refId", "registryId", "serviceId", "sub"},
			required:   []string{"createdAt", "hint", "id", "kind", "name", "projectId", "push"},
		},
		"S3Credentials": {
			properties: []string{"accessKey", "region", "rgwUid", "s3Endpoint", "secretKey", "websiteEndpoint"},
			required:   []string{"accessKey", "region", "rgwUid", "s3Endpoint", "secretKey", "websiteEndpoint"},
		},
		"S3Key": {
			properties: []string{"accessKey", "createdAt", "id", "name", "rgwUid", "secretKey", "warning"},
			required:   []string{"accessKey", "id", "name", "rgwUid"},
		},
	}
	components := doc["components"].(map[string]any)
	schemas := components["schemas"].(map[string]any)
	for name, want := range wantSchemas {
		raw, ok := schemas[name].(map[string]any)
		if !ok {
			t.Errorf("schema %s missing", name)
			continue
		}
		props := raw["properties"].(map[string]any)
		gotProps := slices.Sorted(maps.Keys(props))
		if !slices.Equal(gotProps, want.properties) {
			t.Errorf("schema %s properties %v, want %v", name, gotProps, want.properties)
		}
		var gotReq []string
		if req, ok := raw["required"].([]any); ok {
			for _, r := range req {
				gotReq = append(gotReq, r.(string))
			}
			slices.Sort(gotReq)
		}
		if !slices.Equal(gotReq, want.required) {
			t.Errorf("schema %s required %v, want %v", name, gotReq, want.required)
		}
		if name == "RegistryMirror" {
			for _, leak := range []string{"login", "version", "projectId", "serviceId", "drainUntil"} {
				if _, ok := props[leak]; ok {
					t.Errorf("RegistryMirror exposes internal field %q", leak)
				}
			}
		}
		if hasExamples(t, raw) {
			t.Errorf("schema %s carries examples", name)
		}
	}

	// Mirror password is writeOnly and no example leaks a secret; token/s3 secret schemas carry no example.
	mirrorPut := paths["/api/v1/project/{id}/registry/mirrors/{host}"].(map[string]any)["put"].(map[string]any)
	mirrorBody := mirrorPut["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	props := mirrorBody["properties"].(map[string]any)
	pw := props["password"].(map[string]any)
	if pw["writeOnly"] != true {
		t.Errorf("mirror password must be writeOnly")
	}
	if _, ok := pw["examples"]; ok {
		t.Errorf("mirror password has examples")
	}

	// Every $ref under our schemas and operations resolves.
	for _, raw := range []any{doc} {
		assertRefsResolve(t, raw, doc)
	}
}

func hasExamples(t *testing.T, v any) bool {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["examples"]; ok {
			return true
		}
		if _, ok := x["example"]; ok {
			return true
		}
		for _, child := range x {
			if hasExamples(t, child) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if hasExamples(t, child) {
				return true
			}
		}
	}
	return false
}

func assertRefsResolve(t *testing.T, v any, doc map[string]any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		if ref, ok := x["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
			var cur any = doc
			for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				m, ok := cur.(map[string]any)
				if !ok {
					t.Errorf("unresolved $ref %s", ref)
					return
				}
				cur = m[part]
			}
			if cur == nil {
				t.Errorf("unresolved $ref %s", ref)
			}
		}
		for _, child := range x {
			assertRefsResolve(t, child, doc)
		}
	case []any:
		for _, child := range x {
			assertRefsResolve(t, child, doc)
		}
	}
}
