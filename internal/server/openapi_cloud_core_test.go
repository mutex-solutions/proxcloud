package server

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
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

func TestOpenAPIAppLevel(t *testing.T) {
	doc := cloudCoreDocument(t)
	op := cloudCoreObject(t, doc, "paths", "/api/v1/project/{id}/apps", "get")
	failure := cloudCoreObject(t, doc, "components", "schemas", "CloudResource", "properties", "data", "properties", "createFailure")
	for _, section := range []map[string]any{op, failure} {
		if desc, _ := section["description"].(string); !strings.Contains(desc, "API level 13") {
			t.Error("project apps and server createFailure require API level 13")
		}
	}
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
			if tc.name == "create" || tc.name == "resource action" {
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
		{"accepted app actions return the app row", "post", "/{resourceId}/action", "202", []string{`{"data":{"id":"row","type":"APP"}}`}, []string{`{"data":{"type":"APP"}}`, `{"data":{"id":"row","type":"SERVER"}}`}},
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

// lbHTTPExample is the UPDATE_CONFIG body of docs/api.md.
func lbHTTPExample(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(raw), "### HTTP rules and cookie sessions on a load balancer")
	_, section, _ = strings.Cut(section, "```json\n")
	example, _, found := strings.Cut(section, "```")
	if !found {
		t.Fatal("docs/api.md has no example of HTTP rules")
	}
	return example
}

func TestOpenAPICloudLoadBalancerHTTPRules(t *testing.T) {
	doc := cloudCoreDocument(t)
	schema := cloudCoreSchema(t, doc, map[string]any{"$ref": "#/components/schemas/LoadBalancerHTTPRule"})
	for _, tc := range []struct {
		rule string
		ok   bool
	}{
		{`{"host":"shop.example.org","action":"forward","pool":"web"}`, true},
		{`{"host":"shop.example.org","path":"/","action":"forward","pool":"web"}`, true},
		{`{"path":"/a/","action":"fixed","status":200}`, true},
		{`{"pathPrefix":"/","action":"fixed","status":403}`, true},
		{`{"pathPrefix":"/api/v1.2/~x_y-z","action":"fixed","status":404}`, true},
		{`{"path":"/...","action":"fixed","status":503}`, true},
		{`{"host":"1.2.3","action":"redirect_https"}`, true},
		{`{"host":"shop.example.org","pathPrefix":"/old","action":"redirect_https"}`, true},
		{`{"path":"/` + strings.Repeat("a", 199) + `","action":"fixed","status":200}`, true},
		{`{"path":"/` + strings.Repeat("a", 200) + `","action":"fixed","status":200}`, false},
		{`{"host":"` + strings.Repeat("a", 64) + `.example.org","action":"redirect_https"}`, false},
		{`{"host":"` + strings.Repeat("a.", 127) + `a","action":"redirect_https"}`, false},
		{`{"host":"Shop.example.org","action":"redirect_https"}`, false},
		{`{"host":"*.example.org","action":"redirect_https"}`, false},
		{`{"host":"shop.example.org.","action":"redirect_https"}`, false},
		{`{"host":"shop.example.org:80","action":"redirect_https"}`, false},
		{`{"host":"-shop.example.org","action":"redirect_https"}`, false},
		{`{"host":"192.0.2.1","action":"redirect_https"}`, false},
		{`{"path":"api","action":"fixed","status":200}`, false},
		{`{"path":"/a//b","action":"fixed","status":200}`, false},
		{`{"path":"/a/../b","action":"fixed","status":200}`, false},
		{`{"path":"/.","action":"fixed","status":200}`, false},
		{`{"path":"/a%2Fb","action":"fixed","status":200}`, false},
		{`{"pathPrefix":"/api/","action":"fixed","status":200}`, false},
		{`{"path":"/a","pathPrefix":"/a","action":"fixed","status":200}`, false},
		{`{"action":"forward","pool":"web"}`, false},
		{`{"path":"/a","action":"forward"}`, false},
		{`{"path":"/a","action":"forward","pool":""}`, false},
		{`{"path":"/a","action":"forward","pool":"web","status":200}`, false},
		{`{"path":"/a","action":"redirect_https"}`, false},
		{`{"host":"shop.example.org","action":"redirect_https","pool":"web"}`, false},
		{`{"host":"shop.example.org","action":"redirect_https","status":200}`, false},
		{`{"path":"/a","action":"fixed"}`, false},
		{`{"path":"/a","action":"fixed","status":302}`, false},
		{`{"path":"/a","action":"fixed","status":200,"pool":"web"}`, false},
		{`{"path":"/a","action":"rewrite"}`, false},
		{`{"path":"/a"}`, false},
	} {
		var instance any
		if err := json.Unmarshal([]byte(tc.rule), &instance); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(instance); (err == nil) != tc.ok {
			t.Errorf("%s: documented as valid %t, want %t (%v)", tc.rule, err == nil, tc.ok, err)
		}
		// The published grammar is the one the API applies.
		var rule pve.LBHTTPRule
		if err := json.Unmarshal([]byte(tc.rule), &rule); err != nil {
			t.Fatal(err)
		}
		spec := pve.LBSpec{
			Listeners: []pve.LBListener{{Port: 80, Protocol: "http", Pool: "web", Rules: []pve.LBHTTPRule{rule}}, {Port: 443, Protocol: "https", Pool: "web", Certificates: []string{"c1"}}},
			Pools:     []pve.LBPool{{Name: "web", Protocol: "http"}},
		}
		if why := spec.Validate(); (why == "") != tc.ok {
			t.Errorf("%s: the API says %q, want valid %t", tc.rule, why, tc.ok)
		}
	}
	for _, rule := range []string{ // refused before the typed decoder would drop them
		`{"path":"/a","action":"fixed","status":200,"header":{"name":"X-Release","value":"blue"}}`,
		`{"path":"/a","action":"fixed","status":200,"headers":[]}`,
		`{"path":"/a","action":"fixed","status":200,"pool":null}`,
		`{"path":"/a","action":"fixed","status":200,"host":""}`,
		`{"path":"/a","Action":"fixed","status":200}`,
	} {
		var instance any
		if err := json.Unmarshal([]byte(rule), &instance); err != nil {
			t.Fatal(err)
		}
		if schema.Validate(instance) == nil {
			t.Errorf("%s is documented as valid", rule)
		}
	}
}

func TestOpenAPICloudLoadBalancerConfig(t *testing.T) {
	doc := cloudCoreDocument(t)
	action := cloudCoreObject(t, doc, "paths", cloudCorePath+"/{resourceId}/action", "post")
	request := cloudCoreSchema(t, doc, cloudCoreObject(t, action, "requestBody", "content", "application/json", "schema"))
	validate := func(raw string, ok bool) {
		t.Helper()
		var instance any
		if err := json.Unmarshal([]byte(raw), &instance); err != nil {
			t.Fatal(err)
		}
		if err := request.Validate(instance); (err == nil) != ok {
			t.Errorf("%s: valid=%t, want %t (%v)", raw, err == nil, ok, err)
		}
	}
	update := func(data string) string { return `{"action":"UPDATE_CONFIG","data":` + data + `}` }

	example := lbHTTPExample(t)
	validate(example, true)
	var body struct{ Data pve.LBSpec }
	if err := json.Unmarshal([]byte(example), &body); err != nil {
		t.Fatal(err)
	}
	if why := body.Data.Validate(); why != "" || !body.Data.HasHTTPPolicy() {
		t.Errorf("the API refuses the example of docs/api.md: %q", why)
	}

	const (
		pools = `"pools":[{"name":"web"}]`
		ruled = `"listeners":[{"port":80,"pool":"web","rules":[{"path":"/off","action":"fixed","status":503}]}]`
		fresh = `"expected":{"listeners":null,"pools":null}`
		read  = `{"listeners":[{"port":80,"pool":"web","rules":[{"path":"/off","action":"fixed","status":503}]},{"port":443,"protocol":"https","pool":"web","certificates":["c1"],"certFiles":["c1.pem"]}],` +
			`"pools":[{"name":"web","protocol":"http","algorithm":"roundrobin","members":[{"serverId":"101","port":80,"weight":1,"address":"10.0.0.5","stamp":"1"}],"sessionPersistence":{"type":"cookie"}},{"name":"old","protocol":"http","algorithm":"source","members":null}]}`
	)
	for _, tc := range []struct {
		data string
		ok   bool
	}{
		{`{"listeners":[{"port":80,"pool":"web"}],` + pools + `}`, true}, // as before rules: no protocol, no baseline
		{`{"listeners":[{"port":80,"protocol":"","pool":"web"}],"pools":[{"name":"web","protocol":"","algorithm":"","healthCheck":{"type":""}}]}`, true},
		{`{` + strings.Replace(ruled, `"port":80`, `"port":80,"protocol":""`, 1) + `,` + pools + `,` + fresh + `}`, true},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"protocol":"https"`, `"protocol":""`, 1) + `}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"protocol":"http"`, `"protocol":""`, 1) + `}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"algorithm":"source"`, `"algorithm":""`, 1) + `}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"members":null`, `"members":null,"healthCheck":{"type":""}`, 1) + `}`, false},
		{`{"listeners":[{"port":80,"pool":"web","rules":[]}],"pools":[{"name":"web","sessionPersistence":null}]}`, true},
		{`{"listeners":null,"pools":null}`, true},
		{`{"listeners":[],"pools":[{"name":"web","sessionPersistence":{"type":"source_ip","timeout":60}}]}`, true},
		{`{` + ruled + `,` + pools + `,` + fresh + `}`, true},
		{`{` + ruled + `,` + pools + `}`, false}, // rules need the baseline
		{`{"listeners":[],"pools":[{"name":"web","sessionPersistence":{"type":"cookie"}}]}`, false},
		{`{"listeners":[],"pools":[],"expected":` + read + `}`, true}, // a removal sends what was read
		{`{"listeners":[],"pools":[],"expected":{"pools":null}}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"algorithm":"source",`, ``, 1) + `}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"certFiles"`, `"files"`, 1) + `}`, false},
		{`{"listeners":[],"pools":[],"expected":` + strings.Replace(read, `"members":null`, `"members":null,"extra":1`, 1) + `}`, false},
		{`{` + strings.Replace(ruled, `"pool":"web"`, `"protocol":"tcp","pool":"web"`, 1) + `,` + pools + `,` + fresh + `}`, false},
		{`{` + strings.Replace(ruled, `"status":503`, `"status":503,"headers":{}`, 1) + `,` + pools + `,` + fresh + `}`, false},
		{`{"listeners":[{"port":443,"protocol":"https","pool":"web","rules":[{"host":"shop.example.org","action":"redirect_https"}]}],` + pools + `,` + fresh + `}`, false},
		{`{"listeners":[{"port":80,"pool":"web","rules":[` + strings.TrimSuffix(strings.Repeat(`{"path":"/off","action":"fixed","status":503},`, 17), ",") + `]}],` + pools + `,` + fresh + `}`, false},
		{`{"listeners":[],"pools":[{"name":"web","sessionPersistence":{"type":"cookie","timeout":86401}}],` + fresh + `}`, false},
		{`{"listeners":[],"pools":[{"name":"web","sessionPersistence":{"type":"cookie","name":"SID"}}],` + fresh + `}`, false},
	} {
		validate(update(tc.data), tc.ok)
	}
	// The listeners and pools of other actions are not this one's.
	validate(`{"action":"SOMETHING_ELSE","data":{"listeners":[{"rules":"any"}],"pools":"any"}}`, true)

	// The row reads the same on the detail route and in the action's answer.
	row := `{"data":{"id":"row","type":"LOAD_BALANCER","data":{"loadbalancer":` + strings.Replace(read, `{`, `{"status":"ACTIVE","converged":false,"flavorId":"small",`, 1) + `}}}`
	for name, schema := range map[string]map[string]any{
		"detail": cloudCoreObject(t, doc, "paths", cloudCorePath+"/{resourceId}", "get", "responses", "200", "content", "application/json", "schema"),
		"action": cloudCoreObject(t, action, "responses", "200", "content", "application/json", "schema"),
	} {
		resolved := cloudCoreSchema(t, doc, schema)
		for raw, ok := range map[string]bool{
			row: true,
			`{"data":{"id":"row","type":"LOAD_BALANCER","data":{"loadbalancer":{"listeners":null,"pools":null}}}}`: true,
			strings.Replace(row, `"status":503`, `"status":500`, 1):                                                false,
			strings.Replace(row, `"protocol":"https"`, `"protocol":""`, 1):                                         false,
			strings.Replace(row, `"algorithm":"source"`, `"algorithm":""`, 1):                                      false,
			strings.Replace(row, `"converged":false`, `"converged":"no"`, 1):                                       false,
		} {
			var instance any
			if err := json.Unmarshal([]byte(raw), &instance); err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(instance); (err == nil) != ok {
				t.Errorf("%s %s: valid=%t, want %t (%v)", name, raw, err == nil, ok, err)
			}
		}
	}
}

func TestOpenAPICloudLoadBalancerWireKeys(t *testing.T) {
	doc := cloudCoreDocument(t)
	rule := pve.LBHTTPRule{Host: "h", Path: "/", PathPrefix: "/", Action: "fixed", Pool: "p", Status: 200}
	checkOpenAPISchemaShape(t, doc, "LoadBalancerHTTPRule", pve.LBHTTPRule{}, rule)
	checkOpenAPISchemaShape(t, doc, "LoadBalancerSessionPersistence", pve.LBPersistence{}, pve.LBPersistence{Type: "cookie", Timeout: 1})
	checkOpenAPISchemaShape(t, doc, "LoadBalancerMember", pve.LBMember{}, pve.LBMember{Weight: 1, Address: "a", Stamp: "s", Missing: true, Node: true})
	checkOpenAPISchemaShape(t, doc, "LoadBalancerListener", pve.LBListener{}, pve.LBListener{Protocol: "http", Rules: []pve.LBHTTPRule{rule},
		Certificates: []string{"c"}, CertFiles: []string{"f"}, SourceRanges: []string{"r"}, VIP: "v", ConnectionLimit: 1, TimeoutClientData: 1000})
	// A request may leave out the type of a check and everything of a pool but its name, which reads always have.
	for name, filled := range map[string]any{
		"LoadBalancerHealthCheck": pve.LBHealthCheck{Port: 1, Path: "/", Interval: 1, Timeout: 1, Rise: 1, Fall: 1, Payload: "00", RequireReply: true},
		"LoadBalancerPool": pve.LBPool{HealthCheck: &pve.LBHealthCheck{}, ProxyProtocol: true, ProxyVersion: 2, SessionPersistence: &pve.LBPersistence{},
			TimeoutMemberConnect: 1000, TimeoutMemberData: 1000},
	} {
		if got, want := slices.Sorted(maps.Keys(cloudCoreObject(t, openAPISchemaAt(t, doc, name), "properties"))), sortedJSONKeys(t, filled); !slices.Equal(got, want) {
			t.Errorf("%s: documented properties %v, serialized %v", name, got, want)
		}
	}
	location := cloudCoreObject(t, openAPISchemaAt(t, doc, "ProjectUsageResourceLocation"), "properties", "lbHttpRouting")
	if modes, _ := location["enum"].([]any); !slices.Equal(modes, []any{"edit", "clear"}) {
		t.Errorf("lbHttpRouting: %v", location)
	}
}
