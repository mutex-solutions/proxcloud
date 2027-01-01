package server

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// answerSchema is the schema of a documented JSON answer or, without a status, of the request body.
func answerSchema(t *testing.T, doc map[string]any, method, path, status string) map[string]any {
	t.Helper()
	keys := []string{"paths", path, method, "responses", status}
	if status == "" {
		keys = []string{"paths", path, method, "requestBody"}
	}
	return cloudCoreObject(t, doc, append(keys, "content", "application/json", "schema")...)
}

func wantValid(t *testing.T, doc, schema map[string]any, body string, valid bool) {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	if err := cloudCoreSchema(t, doc, schema).Validate(v); (err == nil) != valid {
		t.Errorf("%s: valid %t, want %t: %v", body, err == nil, valid, err)
	}
}

// The repository names are data itself, with paging beside it, as httpx.Page writes them.
func TestOpenAPIRegistryRepositoriesPage(t *testing.T) {
	doc := cloudCoreDocument(t)
	schema := answerSchema(t, doc, "get", "/api/v1/project/{id}/registry/repositories", "200")
	w := httptest.NewRecorder()
	httpx.Page(w, []string{"apps/api"}, httpx.Paging{Limit: new(1), Offset: new(int64(0)), Total: new(int64(2))})
	wantValid(t, doc, schema, w.Body.String(), true)
	wantValid(t, doc, schema, `{"data":{"data":["apps/api"],"paging":{"limit":1,"offset":0,"total":2}}}`, false)
}

// An error answer names its body. The exceptions have none, or one that is not JSON.
func TestOpenAPIErrorAnswersNameTheirBody(t *testing.T) {
	doc := cloudCoreDocument(t)
	plain := []string{
		"get /api/v1/affiliate/check 404",
		"get /api/v1/events/{projectId} 403",
		"get /api/v1/metal/iso/{token} 416",
		"head /api/v1/metal/iso/{token} 416",
	}
	var got []string
	for path, item := range cloudCoreObject(t, doc, "paths") {
		for method, op := range item.(map[string]any) {
			op, ok := op.(map[string]any)
			if !ok || op["responses"] == nil {
				continue
			}
			for status, response := range op["responses"].(map[string]any) {
				response := response.(map[string]any)
				if strings.ContainsAny(status[:1], "45d") && response["$ref"] == nil && response["content"] == nil {
					got = append(got, method+" "+path+" "+status)
				}
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, plain) {
		t.Errorf("error answers without a body: %v, want %v", got, plain)
	}

	w := httptest.NewRecorder()
	httpx.WriteError(w, user.ErrDeleted)
	wantValid(t, doc, cloudCoreObject(t, doc, "components", "responses", "Unauthorized", "content", "application/json", "schema"), w.Body.String(), true)
}

// The template delete answers no data, or the names that an alias delete leaves.
func TestOpenAPISandboxTemplateDelete(t *testing.T) {
	doc := cloudCoreDocument(t)
	schema := answerSchema(t, doc, "delete", "/api/v1/project/{id}/sandbox-templates/{templateId}", "200")
	wantValid(t, doc, schema, `{"data":{}}`, true)
	wantValid(t, doc, schema, `{"data":{"aliases":["app"]}}`, true)
	wantValid(t, doc, schema, `{"data":{"removed":true}}`, false)
}

func TestOpenAPISandboxBuildConflicts(t *testing.T) {
	doc := cloudCoreDocument(t)
	for suffix, reason := range map[string]string{
		"builds":              "already in use",
		"{templateId}/builds": "leaves the failed child under its name",
	} {
		path := "/api/v1/project/{id}/sandbox-templates/" + suffix
		response := cloudCoreObject(t, doc, "paths", path, "post", "responses", "409")
		description, _ := response["description"].(string)
		if response["$ref"] != "#/components/responses/Error" || !strings.Contains(description, reason) {
			t.Errorf("%s: 409 does not document %q with the error envelope: %v", path, reason, response)
		}
	}
}

// The document refuses the request bodies that the API refuses, and no others.
func TestOpenAPIRequestsMatchTheAPI(t *testing.T) {
	doc := cloudCoreDocument(t)
	const billing = "BillingProfileUpdateRequest"
	const details = `{"firstName":"Ada","lastName":"Lovelace","address":"1 Main St","city":"London","country":"GB","phone":"+447400123456"`
	for _, tc := range []struct {
		schema, body string
		valid        bool
	}{
		{"FunctionUpdateRequest", `{"port":8080}`, true},
		{"FunctionUpdateRequest", `{"prot":8080}`, false},
		{"FunctionRollbackRequest", `{"deploymentId":"d"}`, true},
		{"FunctionRollbackRequest", `{"deploymentId":"d","port":8080}`, false},
		{"SandboxAPIKeyRequest", `{"name":"ci","note":"ignored"}`, true},
		{"SandboxTemplateAliasesRequest", `{"aliases":["a"],"note":"ignored"}`, true},
		{billing, `{"paymentMode":"PREPAID"}`, true},
		{billing, `{"paymentMode":"PREPAID","paymentGatewayId":""}`, true},
		{billing, `{"contacts":[]}`, true},
		{billing, `{"contacts":[{"name":"Ada","email":"ada@example.com"}]}`, true},
		{billing, details + `}`, true},
		{billing, details + `,"company":false}`, true},
		{billing, details + `,"company":true,"companyName":"Example","contacts":[],"paymentMode":"PREPAID"}`, true},
		{billing, `{}`, false},
		{billing, `{"firstName":"Ada"}`, false},
		{billing, `{"paymentMode":"PREPAID","contacts":[]}`, false},
		{billing, `{"paymentMode":"PREPAID","firstName":"Ada"}`, false},
		{billing, `{"contacts":[],"city":"London"}`, false},
		{billing, details + `,"company":true}`, false},
		{billing, details + `,"company":true,"companyName":" "}`, false},
		{billing, strings.Replace(details, "London", " ", 1) + `}`, false},
	} {
		t.Run(tc.schema, func(t *testing.T) {
			wantValid(t, doc, cloudCoreObject(t, doc, "components", "schemas", tc.schema), tc.body, tc.valid)
		})
	}
}

// What the Terraform provider sends and reads is in the document. The tests of the cluster, database and bucket data
// check that the API emits these fields.
func TestOpenAPIProviderContract(t *testing.T) {
	doc := cloudCoreDocument(t)
	var header bool
	for _, p := range cloudCoreObject(t, doc, "paths", cloudCorePath, "post")["parameters"].([]any) {
		p := p.(map[string]any)
		header = header || p["in"] == "header" && p["name"] == "x-region-id"
	}
	if !header {
		t.Error("the create does not name x-region-id")
	}
	data := cloudCoreObject(t, doc, "components", "schemas", "CloudResource", "properties", "data", "properties")
	for group, fields := range map[string][]string{
		"cluster":  {"cp_status", "network_id", "sync_status"},
		"database": {"memory_gib", "sync_status"},
	} {
		for _, field := range fields {
			cloudCoreObject(t, data, group, "properties", field)
		}
	}
	cloudCoreObject(t, data, "bucketName")

	lock := cloudCoreSchema(t, doc, answerSchema(t, doc, "post", cloudCorePath+"/{resourceId}/action", "200"))
	for enabled, valid := range map[any]bool{true: true, "yes": false} {
		if err := lock.Validate(map[string]any{"data": map[string]any{"result": map[string]any{"objectLock": map[string]any{"enabled": enabled}}}}); (err == nil) != valid {
			t.Errorf("objectLock.enabled %v: %v", enabled, err)
		}
	}
	b, err := json.Marshal(client.BucketSettings{ObjectLock: &client.ObjectLockSettings{Enabled: true}})
	if err != nil || !strings.Contains(string(b), `"objectLock":{"enabled":true`) {
		t.Errorf("bucket settings: %s %v", b, err)
	}
}
