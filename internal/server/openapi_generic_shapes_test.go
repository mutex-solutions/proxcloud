package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestOpenAPIGenericShapes: the documented non-project, non-billing generic schemas are the shapes the handlers,
// DTOs and stored-document projections serialize.
func TestOpenAPIGenericShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	brandingZero := platformconfig.Branding{}
	brandingFilled := platformconfig.Branding{
		Name: "ProxCloud", FaviconURL: "https://example.org/favicon.ico", Logo: "https://example.org/logo.svg",
		DarkLogo: "https://example.org/logo-dark.svg", EmailLogo: "https://example.org/mail.png",
		Code: "acme", Color: "#0066cc", Links: map[string]any{"docs": "/docs"},
		Theme: map[string]any{"mode": "dark"}, Scripts: map[string]any{"head": "x"},
	}
	pcfgZero := platformconfig.Dto{}
	pcfgFilled := platformconfig.Dto{
		ID: "default", Branding: &brandingFilled,
		Regions:           []platformconfig.RegionDisplayConfig{{ServiceID: "svc1", Region: "r1", Order: 2}},
		DateConfiguration: &platformconfig.DateFormat{DateFormat: "DD/MM/YYYY"},
		AuthStrategy:      "REMOTE_OIDC",
		ProjectMetrics:    true,
	}

	userZero := user.User{}
	userFilled := user.User{
		ID: "u1", Sub: "sub1", ModelVersion: 1, Consent: []string{"tos"},
		CustomInfo: map[string]any{"lang": "ro-ro"}, FirstName: "Ada", LastName: "Lovelace",
		Email: "ada@example.org", EmailConfirmedAt: &now, EmailClaimAt: &now, SSOAlias: "org-acme",
		Guest: &httpx.Guest{OrganizationID: "acme", TenantID: "tenant", ObjectID: "object", HomeTenantID: "home", Email: "ada@example.org"},
		Tags:  []string{"beta"}, Identities: []user.Identity{{Sub: "sub1", Issuer: "https://idp.example.org", Claims: map[string]any{"email": "ada@example.org"}}},
		Metadata: map[string]any{"k": "v"}, CreatedAt: &now, UpdatedAt: &now,
	}

	apiKeyZero := map[string]any{"id": "", "description": "", "createdAt": nil}
	apiKeyFilled := map[string]any{
		"id": "pk1", "description": "ci", "createdAt": now, "lastUsedAt": now,
		"scope": "read", "expiresAt": now,
	}
	apiKeyCreatedZero := map[string]any{
		"id": "", "token": "", "description": "", "createdAt": now, "scope": "", "expiresAt": nil,
	}
	apiKeyCreatedFilled := map[string]any{
		"id": "pk1", "token": "pk1.sk1", "description": "ci", "createdAt": now, "scope": "full", "expiresAt": now,
	}
	userTokenZero := map[string]any{"token": "", "expiresInSeconds": 0, "scopes": []string{}}
	userTokenFilled := map[string]any{"token": "tok", "expiresInSeconds": 60, "scopes": []string{"cloud"}}

	initMenuZero := map[string]any{"items": map[string]any{}}
	initMenuFilled := map[string]any{
		"items": map[string]any{
			"compute": map[string]any{"newMenuItem": false, "enabled": true},
			"docs":    map[string]any{"displayName": "Docs", "enabled": true, "externalRoute": true, "newMenuItem": true, "url": "/docs", "icon": "book", "renderMode": "IFRAME", "order": 1},
		},
		"hiddenServices":         []string{"functions"},
		"retainedRegistryTokens": true,
		"codingTasks":            true,
	}
	initMenuItemZero := map[string]any{"enabled": false, "newMenuItem": false}
	initMenuItemFilled := map[string]any{
		"enabled": true, "newMenuItem": true, "displayName": "Docs", "externalRoute": true,
		"url": "/docs", "icon": "book", "renderMode": "IFRAME", "order": 1,
	}
	initZero := map[string]any{"id": "", "menu": initMenuZero, "features": map[string]any{}, "kycRequests": []any{}, "access": platformconfig.Access{}, "currentUserPermissions": []string{}}
	initFilled := map[string]any{
		"id": "p1", "menu": initMenuFilled, "features": map[string]any{"svc1": []string{"userData"}},
		"kycRequests": []any{}, "version": "v1.2.3", "projectMetrics": true, "access": platformconfig.Access{Grants: true, WorkloadIdentity: true},
		"currentUserPermissions": []string{"project:cloud_resource:read"},
	}

	flavorZero := map[string]any{
		"id": "", "name": "", "description": "", "orderNumber": 0,
		"bareMetal": false, "kubernetesFlavorCategory": false,
	}
	flavorFilled := map[string]any{
		"id": "fc1", "name": "General", "description": "General purpose", "orderNumber": 1,
		"bareMetal": false, "kubernetesFlavorCategory": true,
		"flavors":          []any{map[string]any{"flavorName": "m1.small"}},
		"flavorAttributes": []any{map[string]any{"key": "vcpus"}},
	}
	groupZero := map[string]any{"id": "", "enabled": false, "orderNumber": 0}
	groupFilled := map[string]any{
		"id": "ig1", "name": "Ubuntu", "enabled": true, "orderNumber": 1, "categoryId": "cat1",
		"description": "Ubuntu images", "groupLogoUrl": "https://example.org/ubuntu.svg",
		"labels": []any{map[string]any{"label": "LTS", "description": "Long term support", "color": "green"}},
		"images": []any{map[string]any{"name": "Ubuntu 24.04", "version": "24.04", "orderNumber": 1}},
	}
	categoryZero := map[string]any{"id": "", "bareMetal": false}
	categoryFilled := map[string]any{"id": "cat1", "name": "Linux", "description": "Linux images", "bareMetal": false}
	groupingZero := map[string]any{"imageGroups": []any{}, "imageCategories": []any{}}
	groupingFilled := map[string]any{"imageGroups": []any{groupFilled}, "imageCategories": []any{categoryFilled}}
	imageLabelZero := map[string]any{"label": "", "description": "", "color": ""}
	imageLabelFilled := map[string]any{"label": "LTS", "description": "Long term support", "color": "green"}
	imageZero := map[string]any{"name": "", "version": "", "orderNumber": 0}
	imageFilled := map[string]any{"name": "Ubuntu 24.04", "version": "24.04", "orderNumber": 1}

	searchDataZero := map[string]any{"id": ""}
	searchDataFilled := map[string]any{
		"id": "r1", "name": "web", "serviceId": "svc1", "region": "r1", "ipv4": []string{"192.0.2.10"},
		"flavor": "m1.small", "type": "SERVER", "device_id": "dev1", "device_owner": "compute:pve",
		"mac_address": "fa:16:3e:aa:bb:cc", "description": "desc", "image_type": "linux", "status": "ACTIVE",
	}
	searchItemZero := map[string]any{"type": "", "data": map[string]any{"id": ""}}
	searchItemFilled := map[string]any{"type": "PROJECT", "data": searchDataFilled}

	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"User", userZero, userFilled},
		{"UserGuest", httpx.Guest{}, userFilled.Guest},
		{"OrganizationMember", org.MemberDto{}, org.MemberDto{
			Sub: "sub1", FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.org", Role: "MEMBER",
			Joined: &org.Joined{Invitation: "organization", Method: "org-acme", At: now}, Guest: &org.MemberGuest{HomeTenantID: "home"},
		}},
		{"UserIdentity", user.Identity{}, user.Identity{Sub: "sub1", Issuer: "https://idp.example.org", Claims: map[string]any{"email": "ada@example.org"}}},
		{"UserToken", userTokenZero, userTokenFilled},
		{"UserAPIKey", apiKeyZero, apiKeyFilled},
		{"UserAPIKeyCreated", apiKeyCreatedZero, apiKeyCreatedFilled},
		{"AuthProvider", sso.PublicProvider{}, sso.PublicProvider{Alias: "google", Name: "Google", Kind: "google"}},
		{"AuthDiscovery", sso.Discovery{}, sso.Discovery{Found: true, Alias: "org-acme", ProviderName: "Acme SSO"}},
		{"PlatformBranding", brandingZero, brandingFilled},
		{"PlatformDateFormat", platformconfig.DateFormat{}, platformconfig.DateFormat{DateFormat: "DD/MM/YYYY"}},
		{"PlatformRegion", platformconfig.RegionDisplayConfig{}, platformconfig.RegionDisplayConfig{ServiceID: "svc1", Region: "r1", Order: 2}},
		{"PlatformConfigurationDefault", pcfgZero, pcfgFilled},
		{"InitResponse", initZero, initFilled},
		{"InitMenu", initMenuZero, initMenuFilled},
		{"InitMenuItem", initMenuItemZero, initMenuItemFilled},
		{"FlavorCategory", flavorZero, flavorFilled},
		{"FlavorCategoryFlavor", map[string]any{"flavorName": ""}, map[string]any{"flavorName": "m1.small"}},
		{"ImageGrouping", groupingZero, groupingFilled},
		{"ImageGroup", groupZero, groupFilled},
		{"ImageGroupImage", imageZero, imageFilled},
		{"ImageGroupLabel", imageLabelZero, imageLabelFilled},
		{"ImageCategory", categoryZero, categoryFilled},
		{"SearchItem", searchItemZero, searchItemFilled},
		{"SearchItemData", searchDataZero, searchDataFilled},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}

	customInfo := openAPISchemaAt(t, doc, "UserCustomInfo")
	if customInfo["type"] != "object" || customInfo["additionalProperties"] != true {
		t.Errorf("UserCustomInfo = %v, want an arbitrary object map", customInfo)
	}
	flavorFlavor := openAPISchemaAt(t, doc, "FlavorCategoryFlavor")
	if flavorFlavor["additionalProperties"] != true {
		t.Errorf("FlavorCategoryFlavor must allow richer stored flavor fields: %v", flavorFlavor)
	}
	brandingProps, _ := openAPISchemaAt(t, doc, "PlatformBranding")["properties"].(map[string]any)
	if _, ok := brandingProps["showVersion"]; ok {
		t.Error("PlatformBranding must not document showVersion: the public DTO strips it")
	}
	for _, tc := range []struct{ schema, field string }{
		{"User", "credential"},
		{"User", "serviceAccount"},
		{"UserAPIKey", "token"},
		{"UserAPIKey", "secretKey"},
		{"UserAPIKey", "secretHash"},
	} {
		props, _ := openAPISchemaAt(t, doc, tc.schema)["properties"].(map[string]any)
		if _, ok := props[tc.field]; ok {
			t.Errorf("%s must not document internal field %q", tc.schema, tc.field)
		}
	}
}

// TestOpenAPIGenericOperations: the target generic-tag operations name their wire response, request, query and error
// shape while keeping the public/protected gate that the actual route uses.
func TestOpenAPIGenericOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)

	type opCase struct {
		method, path string
		tag          string
		status       string
		kind         string
		dataRef      string
		pagingRef    string
		query        []string
		extraStatus  []string
		bodyType     string
		bodyProps    []string
		bodyRequired []string
	}
	cases := []opCase{
		{method: "GET", path: "/api/v1/auth/providers", tag: "auth", status: "200", kind: "data-array", dataRef: "#/components/schemas/AuthProvider"},
		{method: "POST", path: "/api/v1/auth/sso/discover", tag: "auth", status: "200", kind: "data", dataRef: "#/components/schemas/AuthDiscovery", extraStatus: []string{"400", "429"}, bodyType: "application/json", bodyProps: []string{"email", "invitation", "provider"}},
		{method: "GET", path: "/api/v1/console/{token}/websockify", tag: "console", status: "101", kind: "ws", extraStatus: []string{"404", "502", "503"}},
		{method: "GET", path: "/api/v1/download/{token}", tag: "download", status: "200", kind: "binary", extraStatus: []string{"404", "501", "503"}},
		{method: "GET", path: "/api/v1/events/{projectId}", tag: "events", status: "200", kind: "sse", extraStatus: []string{"403", "503"}},
		{method: "GET", path: "/api/v1/features", tag: "features", status: "200", kind: "string-array"},
		{method: "GET", path: "/api/v1/features/{feature}", tag: "features", status: "200", kind: "boolean"},
		{method: "GET", path: "/api/v1/flavor-categories", tag: "flavor-categories", status: "200", kind: "list", dataRef: "#/components/schemas/FlavorCategory", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}, extraStatus: []string{"400"}},
		{method: "GET", path: "/api/v1/groups/images", tag: "groups", status: "200", kind: "data", dataRef: "#/components/schemas/ImageGrouping", query: []string{"bareMetal"}},
		{method: "GET", path: "/api/v1/init/{projectId}", tag: "init", status: "200", kind: "data", dataRef: "#/components/schemas/InitResponse", extraStatus: []string{"403", "404"}},
		{method: "POST", path: "/api/v1/kyc/{projectId}", tag: "kyc", status: "501", kind: "error-only", extraStatus: []string{"401"}},
		{method: "GET", path: "/api/v1/nocloud/{token}/{file}", tag: "nocloud", status: "200", kind: "nocloud", extraStatus: []string{"404", "500"}},
		{method: "GET", path: "/api/v1/platform-configuration/default", tag: "platform-configuration", status: "200", kind: "redirect-union", extraStatus: []string{"500"}},
		{method: "GET", path: "/api/v1/search/{projectId}", tag: "search", status: "200", kind: "list", dataRef: "#/components/schemas/SearchItem", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}, extraStatus: []string{"400", "403", "404"}},
		{method: "POST", path: "/api/v1/user", tag: "user", status: "200", kind: "data", dataRef: "#/components/schemas/User", extraStatus: []string{"403"}, bodyType: "application/x-www-form-urlencoded", bodyProps: []string{"init", "id_token"}},
		{method: "GET", path: "/api/v1/user/api-keys", tag: "user", status: "200", kind: "data-array", dataRef: "#/components/schemas/UserAPIKey"},
		{method: "POST", path: "/api/v1/user/api-keys", tag: "user", status: "200", kind: "data", dataRef: "#/components/schemas/UserAPIKeyCreated", extraStatus: []string{"400", "403"}, bodyType: "application/json", bodyProps: []string{"description", "scope", "expiresInDays"}},
		{method: "DELETE", path: "/api/v1/user/api-keys/{id}", tag: "user", status: "200", kind: "empty-envelope"},
		{method: "POST", path: "/api/v1/user/custom-info/{key}", tag: "user", status: "200", kind: "data", dataRef: "#/components/schemas/UserCustomInfo", query: []string{"value"}},
		{method: "DELETE", path: "/api/v1/user/custom-info/{key}", tag: "user", status: "200", kind: "data", dataRef: "#/components/schemas/UserCustomInfo"},
		{method: "POST", path: "/api/v1/user/token", tag: "user", status: "200", kind: "data", dataRef: "#/components/schemas/UserToken", bodyType: "application/json", bodyProps: []string{"scopes", "durationInSeconds"}},
	}
	if len(cases) != 21 {
		t.Fatalf("target operation table = %d, want 21", len(cases))
	}

	documentedTargets := map[string]bool{}
	targetTags := map[string]bool{"user": true, "init": true, "auth": true, "console": true, "download": true, "events": true, "features": true, "flavor-categories": true, "groups": true, "kyc": true, "nocloud": true, "platform-configuration": true, "search": true}
	for p, raw := range paths {
		for method, rawOp := range raw.(map[string]any) {
			op, ok := rawOp.(map[string]any)
			if !ok {
				continue
			}
			tags, _ := op["tags"].([]any)
			if len(tags) > 0 && targetTags[fmt.Sprint(tags[0])] {
				documentedTargets[strings.ToUpper(method)+" "+p] = true
			}
		}
	}

	for _, tc := range cases {
		key := tc.method + " " + tc.path
		delete(documentedTargets, key)
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Errorf("%s: path is not documented", key)
			continue
		}
		op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
		if !ok {
			t.Errorf("%s: operation is not documented", key)
			continue
		}
		if tags, _ := op["tags"].([]any); len(tags) != 1 || fmt.Sprint(tags[0]) != tc.tag {
			t.Errorf("%s: tags = %v, want [%s]", key, tags, tc.tag)
		}
		public := auth.IsPublic(tc.path)
		_, hasSecurity := op["security"]
		if public != hasSecurity {
			t.Errorf("%s: security present = %v, route public = %v", key, hasSecurity, public)
		}
		if public {
			if sec, ok := op["security"].([]any); !ok || len(sec) != 0 {
				t.Errorf("%s: public security = %v, want []", key, op["security"])
			}
		}
		responses, _ := op["responses"].(map[string]any)
		if _, ok := responses["default"]; !ok {
			t.Errorf("%s: default error response is not documented", key)
		}
		if def, ok := responses["default"].(map[string]any); !ok || def["$ref"] != "#/components/responses/Error" {
			t.Errorf("%s: default = %v, want Error", key, responses["default"])
		}
		if public {
			if _, ok := responses["401"]; ok {
				t.Errorf("%s: public route must not document 401", key)
			}
		} else {
			if raw, ok := responses["401"].(map[string]any); !ok || raw["$ref"] != "#/components/responses/Unauthorized" {
				t.Errorf("%s: 401 = %v, want Unauthorized", key, responses["401"])
			}
		}
		for _, status := range tc.extraStatus {
			if _, ok := responses[status]; !ok {
				t.Errorf("%s: response %s is not documented", key, status)
			}
		}
		resp, ok := responses[tc.status].(map[string]any)
		if !ok {
			t.Errorf("%s: response %s is not documented", key, tc.status)
			continue
		}
		if tc.kind == "error-only" {
			if _, ok := responses["200"]; ok {
				t.Errorf("%s: must not document a 200 response", key)
			}
			if resp["$ref"] != "#/components/responses/Error" {
				t.Errorf("%s: 501 = %v, want Error", key, resp)
			}
		} else if ref, generic := resp["$ref"]; generic && ref != "#/components/responses/Error" {
			t.Errorf("%s: %s still references a generic response: %v", key, tc.status, ref)
		}
		if tc.kind == "ws" {
			if _, ok := resp["content"]; ok {
				t.Errorf("%s: 101 must not document a body", key)
			}
			if !strings.Contains(fmt.Sprint(resp["description"]), "WebSocket") {
				t.Errorf("%s: 101 description = %v", key, resp["description"])
			}
		} else if tc.kind != "error-only" {
			headers, _ := resp["headers"].(map[string]any)
			if tc.kind == "binary" {
				content, _ := resp["content"].(map[string]any)
				media, ok := content["application/octet-stream"].(map[string]any)
				if !ok {
					t.Errorf("%s: binary response content type missing", key)
				} else if schema, _ := media["schema"].(map[string]any); schema["type"] != "string" || schema["format"] != "binary" {
					t.Errorf("%s: binary schema = %v", key, schema)
				}
				if _, ok := headers["Content-Disposition"]; !ok {
					t.Errorf("%s: Content-Disposition header is not documented", key)
				}
			} else if tc.kind == "sse" {
				content, _ := resp["content"].(map[string]any)
				media, ok := content["text/event-stream"].(map[string]any)
				if !ok {
					t.Errorf("%s: text/event-stream response is missing", key)
				} else if schema, _ := media["schema"].(map[string]any); schema["type"] != "string" {
					t.Errorf("%s: event stream schema = %v", key, schema)
				}
			} else if tc.kind == "nocloud" {
				content, _ := resp["content"].(map[string]any)
				media, ok := content["text/plain"].(map[string]any)
				if !ok {
					t.Errorf("%s: text/plain response is missing", key)
				} else if schema, _ := media["schema"].(map[string]any); schema["type"] != "string" {
					t.Errorf("%s: nocloud schema = %v", key, schema)
				}
				if _, ok := headers["Cache-Control"]; !ok {
					t.Errorf("%s: Cache-Control header is not documented", key)
				}
			} else {
				if header, ok := headers["X-Proxcloud-Api-Level"].(map[string]any); !ok || header["$ref"] != "#/components/headers/ApiLevel" {
					t.Errorf("%s: response does not declare the X-Proxcloud-Api-Level header", key)
				}
				schema := resp["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
				if tc.kind == "redirect-union" {
					oneOf, _ := schema["oneOf"].([]any)
					if len(oneOf) != 2 {
						t.Errorf("%s: schema oneOf = %v, want data plus redirectUrl", key, schema)
					} else {
						dataSchema := oneOf[0].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
						redirect := oneOf[1].(map[string]any)["properties"].(map[string]any)["redirectUrl"].(map[string]any)
						if dataSchema["$ref"] != "#/components/schemas/PlatformConfigurationDefault" || redirect["type"] != "string" {
							t.Errorf("%s: redirect union = %v", key, oneOf)
						}
					}
					continue
				}
				switch tc.kind {
				case "data", "data-array", "list", "string-array", "boolean", "empty-envelope":
					data := schema["properties"].(map[string]any)["data"].(map[string]any)
					switch tc.kind {
					case "data":
						if data["$ref"] != tc.dataRef {
							t.Errorf("%s: data schema = %v, want %s", key, data, tc.dataRef)
						}
					case "data-array":
						if data["type"] != "array" || data["items"].(map[string]any)["$ref"] != tc.dataRef {
							t.Errorf("%s: data schema = %v, want array of %s", key, data, tc.dataRef)
						}
					case "list":
						if data["type"] != "array" || data["items"].(map[string]any)["$ref"] != tc.dataRef {
							t.Errorf("%s: list data schema = %v, want array of %s", key, data, tc.dataRef)
						}
						if schema["properties"].(map[string]any)["paging"].(map[string]any)["$ref"] != tc.pagingRef {
							t.Errorf("%s: paging schema = %v, want %s", key, schema["properties"].(map[string]any)["paging"], tc.pagingRef)
						}
					case "string-array":
						if data["type"] != "array" || data["items"].(map[string]any)["type"] != "string" {
							t.Errorf("%s: data schema = %v, want array of string", key, data)
						}
					case "boolean":
						if data["type"] != "boolean" {
							t.Errorf("%s: data schema = %v, want boolean", key, data)
						}
					case "empty-envelope":
						if data["$ref"] != "#/components/schemas/EmptySuccess" {
							t.Errorf("%s: data schema = %v, want EmptySuccess", key, data)
						}
					}
				}
			}
		}

		var gotQuery []string
		if params, ok := op["parameters"].([]any); ok {
			for _, raw := range params {
				pm, _ := raw.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					parts := strings.Split(ref, "/")
					pm = doc["components"].(map[string]any)["parameters"].(map[string]any)[parts[len(parts)-1]].(map[string]any)
				}
				if pm["in"] == "query" {
					gotQuery = append(gotQuery, fmt.Sprint(pm["name"]))
				}
			}
		}
		slices.Sort(gotQuery)
		wantQuery := slices.Clone(tc.query)
		slices.Sort(wantQuery)
		if !slices.Equal(gotQuery, wantQuery) {
			t.Errorf("%s: query parameters %v, want %v", key, gotQuery, wantQuery)
		}

		rb, hasBody := op["requestBody"].(map[string]any)
		if tc.bodyType == "" {
			checkOpenAPINoRequestBody(t, tc.method, tc.path, op["requestBody"])
			continue
		}
		if !hasBody {
			t.Errorf("%s: requestBody is not documented", key)
			continue
		}
		if hasBody {
			content, _ := rb["content"].(map[string]any)
			bodySchema, ok := content[tc.bodyType].(map[string]any)["schema"].(map[string]any)
			if !ok {
				t.Errorf("%s: %s request body schema is missing", key, tc.bodyType)
				continue
			}
			gotProps := slices.Sorted(maps.Keys(bodySchema["properties"].(map[string]any)))
			wantProps := slices.Clone(tc.bodyProps)
			slices.Sort(wantProps)
			if !slices.Equal(gotProps, wantProps) {
				t.Errorf("%s: request properties %v, want %v", key, gotProps, wantProps)
			}
			var gotRequired []string
			if raw, ok := bodySchema["required"].([]any); ok {
				for _, v := range raw {
					gotRequired = append(gotRequired, fmt.Sprint(v))
				}
			}
			slices.Sort(gotRequired)
			wantRequired := slices.Clone(tc.bodyRequired)
			slices.Sort(wantRequired)
			if !slices.Equal(gotRequired, wantRequired) {
				t.Errorf("%s: required request properties %v, want %v", key, gotRequired, wantRequired)
			}
		}
	}
	if len(documentedTargets) != 0 {
		t.Errorf("target-tag operations not covered by the table: %v", slices.Sorted(maps.Keys(documentedTargets)))
	}

	// No operation under the target tags may still point at the generic Success response.
	for p, raw := range paths {
		for method, rawOp := range raw.(map[string]any) {
			op, ok := rawOp.(map[string]any)
			if !ok {
				continue
			}
			tags, _ := op["tags"].([]any)
			if len(tags) == 0 || !targetTags[fmt.Sprint(tags[0])] {
				continue
			}
			for status, respRaw := range op["responses"].(map[string]any) {
				if resp, ok := respRaw.(map[string]any); ok && resp["$ref"] == "#/components/responses/Success" {
					t.Errorf("%s %s %s: still references the generic Success response", strings.ToUpper(method), p, status)
				}
			}
		}
	}

	// Credential-bearing responses and requests carry no literal examples in the document.
	var sample ExampleFinder
	for _, tc := range cases {
		op := paths[tc.path].(map[string]any)[strings.ToLower(tc.method)].(map[string]any)
		sample.scan(t, tc.method+" "+tc.path, op)
	}
	for _, name := range []string{"User", "UserIdentity", "UserToken", "UserAPIKey", "UserAPIKeyCreated", "UserCustomInfo", "AuthProvider", "AuthDiscovery"} {
		sample.scan(t, "schema "+name, openAPISchemaAt(t, doc, name))
	}
}

// ExampleFinder rejects example/example values under the touched user/auth surface: a pasted credential in an example
// would become a published secret-like value.
type ExampleFinder struct{}

func (ExampleFinder) scan(t *testing.T, where string, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if k == "example" || k == "examples" {
				t.Errorf("%s: must not contain example values", where)
			}
			ExampleFinder{}.scan(t, where, val)
		}
	case []any:
		for _, val := range x {
			ExampleFinder{}.scan(t, where, val)
		}
	}
}
