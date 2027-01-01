package server

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

const cloudCorePath = "/api/v1/project/{id}/cloud"

func cloudCoreDocument(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func cloudCoreObject(t *testing.T, root map[string]any, keys ...string) map[string]any {
	t.Helper()
	for _, key := range keys {
		next, ok := root[key].(map[string]any)
		if !ok {
			t.Fatalf("missing object at %v (key %q)", keys, key)
		}
		root = next
	}
	return root
}

// Re-root OpenAPI's local schema references into $defs for the JSON Schema validator.
func cloudCoreSchema(t *testing.T, doc, leaf map[string]any) *jsonschema.Resolved {
	t.Helper()
	wrapper := map[string]any{"$defs": cloudCoreObject(t, doc, "components", "schemas"), "allOf": []any{leaf}}
	b, err := json.Marshal(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(b), "#/components/schemas/", "#/$defs/")), &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestOpenAPICloudCoreOperations(t *testing.T) {
	doc := cloudCoreDocument(t)
	resource := "/{resourceId}"
	for _, tc := range []struct {
		name, method, suffix, code string
		jsonBody                   bool
	}{
		{"create", "post", "", "200", true},
		{"collection action", "post", "/action", "200", true},
		{"create lookup", "get", "/creates/{key}", "200", true},
		{"detail", "get", resource, "200", true},
		{"delete", "delete", resource, "202", false},
		{"resource action", "post", resource + "/action", "200", true},
		{"records", "get", resource + "/records", "200", true},
		{"bucket upload", "post", resource + "/upload-bucket-file", "204", false},
		{"disk upload", "post", resource + "/upload-server-disk/{slot}", "200", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := cloudCoreObject(t, doc, "paths", cloudCorePath+tc.suffix, tc.method)
			res := cloudCoreObject(t, op, "responses")
			want := []string{tc.code}
			if tc.name == "create" {
				want = append(want, "202")
			}
			var codes []string
			for _, code := range slices.Sorted(maps.Keys(res)) {
				if !strings.HasPrefix(code, "2") {
					continue
				}
				codes = append(codes, code)
				response := cloudCoreObject(t, res, code)
				if tc.jsonBody {
					cloudCoreObject(t, response, "content", "application/json", "schema")
				} else if _, ok := response["content"]; ok {
					t.Errorf("%s must have no content", code)
				}
				if got := cloudCoreObject(t, response, "headers", "X-Proxcloud-Api-Level")["$ref"]; got != "#/components/headers/ApiLevel" {
					t.Errorf("%s API level header = %v", code, got)
				}
			}
			if !slices.Equal(codes, want) {
				t.Errorf("success statuses = %v, want %v", codes, want)
			}
			if security, defined := op["security"]; defined {
				t.Errorf("operation must inherit customer authentication, got %v", security)
			}
			errors := map[string]string{"401": "Unauthorized", "default": "Error"}
			if tc.name == "collection action" {
				errors["503"] = "Error"
			}
			for code, ref := range errors {
				if got := cloudCoreObject(t, res, code)["$ref"]; got != "#/components/responses/"+ref {
					t.Errorf("%s response = %v", code, got)
				}
			}
		})
	}
}

func TestOpenAPICloudCoreWireShapes(t *testing.T) {
	doc := cloudCoreDocument(t)
	for _, tc := range []struct {
		name, method, suffix, status string
		valid, invalid               []string
	}{
		{"create returns resource data", "post", "", "200", []string{`{"data":{"id":"bucket","type":"BUCKET","data":{"name":"example"}}}`, `{"data":{"type":"VOLUME","data":{"volume":{"size":1}}}}`}, []string{`{}`, `{"data":[]}`}},
		{"accepted create still has a row", "post", "", "202", []string{
			`{"data":{"id":"server","type":"SERVER","data":{"server":{"status":"BUILD"}}}}`,
			`{"data":{"id":"image","type":"IMAGE","data":{"image":{"status":"pending","visibility":"private"}}}}`,
			`{"data":{"id":"db","type":"DATABASE_CLUSTER"}}`,
			`{"data":{"id":"row","type":"KUBERNETES_CLUSTER","data":{"cluster":{"id":"pc-c-12345678","status":"CREATE_UNCONFIRMED"}}}}`,
		}, []string{`{}`, `{"data":{"type":"SERVER"}}`, `{"data":{"type":"KUBERNETES_CLUSTER"}}`, `{"data":{"id":"bucket","type":"BUCKET"}}`}},
		{"collection actions return a list", "post", "/action", "200", []string{`{"data":{"result":[]}}`, `{"data":{"result":["A warning"]}}`, `{"data":{"result":[{"id":"small"}]}}`}, []string{`{"data":["warning"]}`, `{"data":{"result":true}}`}},
		{"resource actions return different payloads", "post", "/{resourceId}/action", "200", []string{
			`{"data":{"result":true}}`, `{"data":{"result":"UPDATING","backupStarted":false,"credentials":{}}}`, `{"data":{"result":[{"name":"one"}]}}`,
			`{"data":{"result":{"rules":"unavailable"}}}`, `{"data":{"result":{"kubeconfig":"example"}}}`, `{"data":{"id":"lb","type":"LOAD_BALANCER"}}`,
		}, []string{`{"result":false}`, `{"data":[]}`, `{"data":{"unknown":true}}`}},
		{"detail still validates provider-specific fields", "get", "/{resourceId}", "200", []string{
			`{"data":{"type":"SERVER","data":{"server":{"networkIds":{"net0":"my-net"},"securityGroupIds":"unavailable"}}}}`,
			`{"data":{"type":"BUCKET","data":{"objectLockEnabled":true,"objectLockReadback":"live"}}}`,
			`{"data":{"type":"BUCKET","data":{"objectLockEnabled":true,"objectLockReadback":"unavailable"}}}`,
			`{"data":{"type":"DATABASE_CLUSTER","data":{"database":{"allowed_cidrs":["192.0.2.1/32"],"platform_access":{"cidrs":[],"reason":"maintenance"}}}}}`,
			`{"data":{"projectId":"p","id":"row","serviceId":"db","type":"DATABASE_CLUSTER","state":"RELEASED"}}`,
			`{"data":{"projectId":"p","id":"row","serviceId":"k8s","type":"KUBERNETES_CLUSTER","state":"REGISTERED","computeServiceId":"pve"}}`,
		}, []string{`{"data":{"data":{"server":{"networkIds":[]}}}}`, `{"data":{"data":{"objectLockReadback":"cached"}}}`, `{"data":{"data":{"database":{"allowed_cidrs":true}}}}`,
			`{"data":{"id":"row","type":"DATABASE_CLUSTER","state":"RELEASED"}}`,
			`{"data":{"projectId":"p","id":"row","serviceId":"db","type":"DATABASE_CLUSTER","state":"RELEASED","target":{}}}`}},
		{"records are not an action envelope", "get", "/{resourceId}/records", "200", []string{
			`{"data":[]}`, `{"data":[{"name":"example.test.","type":"A","records":[{"content":"192.0.2.1","disabled":false}],"managed":[{"owner":"another project","values":["192.0.2.1"]}]}]}`,
		}, []string{`{"data":{"result":[]}}`, `{"data":[{"name":"example.test.","type":"A","records":[{"content":"192.0.2.1"}]}]}`}},
		{"disk upload receipt", "post", "/{resourceId}/upload-server-disk/{slot}", "200", []string{`{"data":{"uploaded":true}}`}, []string{`{}`, `{"data":{"uploaded":false}}`, `{"data":{"result":{"uploaded":true}}}`}},
		{"create key receipt remains scoped", "get", "/creates/{key}", "200", []string{`{"data":{"state":"FREE"}}`, `{"data":{"state":"UNCERTAIN","serviceId":"pve"}}`}, []string{`{"data":{"state":"READY"}}`, `{"data":{"state":"DONE","ephemeralData":{}}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := cloudCoreObject(t, doc, "paths", cloudCorePath+tc.suffix, tc.method, "responses", tc.status, "content", "application/json", "schema")
			schema := cloudCoreSchema(t, doc, response)
			for _, validity := range []struct {
				ok   bool
				data []string
			}{{true, tc.valid}, {false, tc.invalid}} {
				for _, raw := range validity.data {
					var instance any
					if err := json.Unmarshal([]byte(raw), &instance); err != nil {
						t.Fatal(err)
					}
					if err := schema.Validate(instance); (err == nil) != validity.ok {
						t.Errorf("%s: validity want %v, got %v", raw, validity.ok, err)
					}
				}
			}
		})
	}
}

func TestOpenAPICloudServerExactGroups(t *testing.T) {
	doc := cloudCoreDocument(t)
	request := cloudCoreObject(t, doc, "paths", cloudCorePath, "post", "requestBody", "content", "application/json", "schema")
	schema := cloudCoreSchema(t, doc, request)
	for _, tc := range []struct {
		data string
		ok   bool
	}{
		{`{"securityGroupIds":["gweb0002","gdb00001"]}`, true},
		{`{"securityGroupNames":["web"]}`, true},
		{`{"securityGroupIds":[]}`, false},
		{`{"securityGroupIds":null}`, false},
		{`{"securityGroupIds":["web"]}`, false},
		{`{"securityGroupIds":["gweb0002","gweb0002"]}`, false},
		{`{"securityGroupIds":["gweb0002"],"securityGroupNames":[]}`, false},
		{`{"securityGroupIds":["gweb0002"],"import":{}}`, false},
		{`{"gateway":false,"imageId":"debian"}`, true},
		{`{"gateway":true,"imageId":"debian"}`, false},
		{`{"gateway":"true"}`, false},
		{`{"gateway":true,"name":"fw","flavorId":"small","networkIds":["n"],"source":{"type":"media","mediaId":"0123456789abcdef01234567"},"hardware":{"profile":"bios"},"rootVolume":{"sizeGiB":32}}`, true},
	} {
		var data map[string]any
		if err := json.Unmarshal([]byte(tc.data), &data); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(map[string]any{"type": "SERVER", "data": data}); (err == nil) != tc.ok {
			t.Errorf("%s: valid=%t, want %t (%v)", tc.data, err == nil, tc.ok, err)
		}
	}
}

func TestOpenAPICloudGatewayNetwork(t *testing.T) {
	doc := cloudCoreDocument(t)
	post := cloudCoreObject(t, doc, "paths", cloudCorePath, "post")
	request := cloudCoreSchema(t, doc, cloudCoreObject(t, post, "requestBody", "content", "application/json", "schema"))
	answer := cloudCoreSchema(t, doc, cloudCoreObject(t, post, "responses", "200", "content", "application/json", "schema"))
	for mode, ok := range map[string]bool{"platform": true, "customer": true, "server": false} {
		if err := request.Validate(map[string]any{"type": "NETWORK", "data": map[string]any{"gatewayMode": mode}}); (err == nil) != ok {
			t.Errorf("create with gatewayMode %s: valid=%t, want %t (%v)", mode, err == nil, ok, err)
		}
		// The row names only the customer's gateway.
		network := map[string]any{"gatewayMode": mode, "gateway": "192.0.2.1"}
		err := answer.Validate(map[string]any{"data": map[string]any{"type": "NETWORK", "data": map[string]any{"network": network}}})
		if (err == nil) != (mode == "customer") {
			t.Errorf("row with gatewayMode %s: %v", mode, err)
		}
	}
}

func TestOpenAPICloudCoreUploadRequests(t *testing.T) {
	doc := cloudCoreDocument(t)
	for _, tc := range []struct {
		path, media string
		minLength   float64
		maxLength   any
		query       string
	}{
		{"upload-bucket-file", "*/*", 0, nil, "objectName"},
		{"upload-server-disk/{slot}", "application/octet-stream", 1, float64(200 << 30), ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			op := cloudCoreObject(t, doc, "paths", cloudCorePath+"/{resourceId}/"+tc.path, "post")
			body := cloudCoreObject(t, op, "requestBody")
			if got := cloudCoreObject(t, body, "content", tc.media, "schema")["format"]; body["required"] != true || got != "binary" {
				t.Errorf("expected required %s binary body, got %v", tc.media, body)
			}
			var length, query bool
			for _, raw := range op["parameters"].([]any) {
				p := raw.(map[string]any)
				switch {
				case p["in"] == "header" && p["name"] == "Content-Length":
					schema := cloudCoreObject(t, p, "schema")
					length = p["required"] == true && schema["minimum"] == tc.minLength && schema["maximum"] == tc.maxLength
				case p["in"] == "query" && p["name"] == tc.query:
					query = p["required"] == true
				}
			}
			if !length || (tc.query != "" && !query) {
				t.Errorf("expected content length and upload target parameters, got %v", op["parameters"])
			}
		})
	}
}

func TestOpenAPICloudCoreDTOWireKeys(t *testing.T) {
	doc := cloudCoreDocument(t)
	now := time.Now()
	checkOpenAPISchemaShape(t, doc, "ManagedDeleteMeter", cloud.DatabaseDeleteMeter{}, cloud.DatabaseDeleteMeter{PriorStatus: "READY", AcceptedAt: &now})
	checkOpenAPISchemaShape(t, doc, "CloudResource", cloud.CloudResource{}, cloud.CloudResource{
		ID: "row", UID: "uid", VolumeBillingID: "volume", VerifiedVolume: true, ProjectID: "project", UserID: "user", ExternalID: "external", ServiceID: "service", Type: cloud.TypeServer,
		PricePlan: "price", Region: "region", AvailabilityZone: "zone", Data: map[string]any{"server": map[string]any{}}, EphemeralData: map[string]any{"example": true},
		CreatedAt: &now, UpdatedAt: &now, Info: &cloud.Info{}, PendingMigration: "migration", HandedOverAt: &now, PausedBySuspension: true, DataSince: &now, ExternalIDSince: &now,
		PowerTask: "digest", MovingSince: &now, RestoringSince: &now, FormerIDs: []cloud.FormerID{{ExternalID: "ext"}}, DatabaseDisk: map[string]any{"size": 1}, DatabaseMeter: &cloud.DatabaseDeleteMeter{}, ClusterMeter: &cloud.DatabaseDeleteMeter{},
	})
	for _, name := range []string{"CloudResource", "ProjectUsageResource"} {
		for _, field := range []string{"databaseDeleteMeter", "clusterDeleteMeter"} {
			s := cloudCoreObject(t, openAPISchemaAt(t, doc, name), "properties", field)
			if s["$ref"] != "#/components/schemas/ManagedDeleteMeter" {
				t.Errorf("%s.%s: missing removal meter contract", name, field)
			}
		}
	}
	checkOpenAPISchemaShape(t, doc, "CloudDNSRecordSet", dnsnames.Set{}, dnsnames.Set{
		RRSet:   powerdns.RRSet{Name: "example.test.", Type: "A", TTL: 60, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "192.0.2.1"}}},
		Managed: []dnsnames.Managed{{Owner: "another project", Values: []string{"192.0.2.1"}}},
	})
}
