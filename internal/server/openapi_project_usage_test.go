package server

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func TestOpenAPIProjectUsageShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	checkOpenAPISchemaShape(t, doc, "ProjectUsageStats", project.ProjectStats{}, project.ProjectStats{})
	now := time.Now().UTC()
	row := cloud.CloudResource{
		ID: "r", UID: "2a35f278-d077-4719-987a-c4d037b86d21", VolumeBillingID: "b", ProjectID: "p", UserID: "u",
		ExternalID: "ext", ServiceID: "svc", Type: cloud.TypeVolume, PricePlan: "price", Region: "eu", AvailabilityZone: "az",
		Data: map[string]any{"volume": map[string]any{}}, CreatedAt: &now, UpdatedAt: &now, Info: &cloud.Info{CreatedAt: &now},
		PendingMigration: "m", HandedOverAt: &now, PausedBySuspension: true, DataSince: &now, ExternalIDSince: &now,
		PowerTask: "digest", MovingSince: &now, RestoringSince: &now, FormerIDs: []cloud.FormerID{{ExternalID: "ext"}}, DatabaseMeter: &cloud.DatabaseDeleteMeter{PriorStatus: "READY"},
		ClusterMeter: &cloud.DatabaseDeleteMeter{PriorStatus: "READY", AcceptedAt: &now},
		DatabaseDisk: map[string]any{"usage": 1},
	}
	row.ShowDatabaseDisk(now) // list projection, not the stored disk reading or creation-only ephemeral data
	checkOpenAPISchemaShape(t, doc, "ProjectUsageResource", cloud.CloudResource{}, row)
	for name, fields := range map[string]string{
		"ProjectUsageCosts":            "",
		"ProjectUsageQuota":            "gpu region serviceId warnings",
		"ProjectUsageGPUCapacity":      "capacity visible warnings",
		"ProjectUsageService":          "id name provider status type",
		"ProjectUsageServiceDetail":    "id name shared status type",
		"ProjectUsageServiceLocation":  "country displayName name order provider region serviceId",
		"ProjectUsageResourceLocation": "country counts displayName name order provider region resourceTypes serviceId serviceName",
		"ProjectUsageResourcePaging":   "limit offset total",
		"ProjectUsageCounts":           "TOTAL",
	} {
		schema := openAPISchemaAt(t, doc, name)
		var required []string
		if keys, ok := schema["required"].([]any); ok {
			for _, k := range keys {
				required = append(required, k.(string))
			}
		}
		slices.Sort(required)
		if !slices.Equal(required, strings.Fields(fields)) {
			t.Errorf("%s: required %v, want %s", name, required, fields)
		}
	}
	reasons := openAPISchemaAt(t, doc, "ProjectUsageInitHold")["properties"].(map[string]any)["reason"].(map[string]any)["enum"].([]any)
	for _, reason := range []string{project.ReasonDisabledByOperator, project.ReasonBillingProfileInactive,
		project.ReasonBillingProfileSuspended, project.ReasonBillingProfileMissing, project.ReasonScheduledForDeletion,
		project.ReasonDeletionInProgress, project.ReasonDeleted, project.ReasonNotEnabled} {
		if !slices.Contains(reasons, any(reason)) {
			t.Errorf("missing project init refusal %q", reason)
		}
	}
}

func TestOpenAPIProjectUsageOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	parameters := doc["components"].(map[string]any)["parameters"].(map[string]any)
	const offset = "OffsetPaging"
	for _, tc := range []struct {
		method, path, data, page, query, headers, errors string
	}{
		{"get", "{id}/billing", "BillingSummary", "", "", "", ""},
		{"post", "{id}/billing/{billingProfileId}", "Project", "", "", "", "400 409"},
		{"get", "{id}/cost-info", "ProjectUsageCosts", "", "", "", ""},
		{"get", "{id}/gpu-capacity", "ProjectUsageGPUCapacity", "", "serviceId", "x-service-id", "400"},
		{"post", "{id}/init", "", "", "", "", "409"},
		{"get", "{id}/instance-metadata-options", "ProjectUsageMetadataOption", offset, "limit offset", "x-region-id x-service-id", "400"},
		{"get", "{id}/public-networks", "ProjectUsagePublicNetwork", offset, "limit offset serviceId", "x-service-id", "400"},
		{"get", "{id}/quota-usage", "ProjectUsageQuota", "", "serviceId", "x-service-id", "400"},
		{"post", "{id}/resource", "ProjectUsageResource", "ProjectUsageResourcePaging", "after before limit location offset serviceId type uid", "x-service-id", "400 409"},
		{"get", "{id}/resource-types", "ProjectUsageResourceLocation", offset, "limit offset", "", "400"},
		{"get", "{id}/resource/count", "ProjectUsageStats", "", "", "", ""},
		{"get", "{id}/resources/counts", "ProjectUsageCounts", "", "includeDefaultGroups location", "", "400"},
		{"get", "{projectId}/service", "ProjectUsageService", offset, "limit offset", "", "400"},
		{"get", "{projectId}/service/{serviceType}", "ProjectUsageServiceDetail", "", "", "", ""},
		{"get", "{projectId}/service/{serviceType}/location", "ProjectUsageServiceLocation", offset, "limit offset", "", "400"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			op := paths["/api/v1/project/"+tc.path].(map[string]any)[tc.method].(map[string]any)
			checkOpenAPINoRequestBody(t, tc.method, tc.path, op["requestBody"])
			params := map[string][]string{}
			for _, raw := range op["parameters"].([]any) {
				p := raw.(map[string]any)
				if ref, ok := p["$ref"].(string); ok {
					p = parameters[strings.TrimPrefix(ref, "#/components/parameters/")].(map[string]any)
				}
				in, name := p["in"].(string), p["name"].(string)
				params[in] = append(params[in], name)
				if (in == "path") != (p["required"] == true) {
					t.Errorf("only path parameters are unconditionally required: %s", name)
				}
				if name == "uid" {
					re := regexp.MustCompile(p["schema"].(map[string]any)["pattern"].(string))
					valid := "2a35f278-d077-4719-987a-c4d037b86d21"
					if !re.MatchString(valid) || re.MatchString(strings.ToUpper(valid)) || re.MatchString(strings.Replace(valid, "-4719-", "-1719-", 1)) {
						t.Error("uid must be a canonical lowercase UUIDv4")
					}
				}
			}
			for in, want := range map[string]string{"query": tc.query, "header": tc.headers} {
				slices.Sort(params[in])
				if !slices.Equal(params[in], strings.Fields(want)) {
					t.Errorf("%s parameters %v, want %s", in, params[in], want)
				}
			}
			responses := op["responses"].(map[string]any)
			for _, status := range strings.Fields("401 403 404 503 default " + tc.errors) {
				if responses[status] == nil {
					t.Errorf("missing status %s", status)
				}
			}
			jsonSchema := func(status string) map[string]any {
				t.Helper()
				body, ok := responses[status].(map[string]any)["content"].(map[string]any)
				if !ok {
					t.Fatalf("no concrete %s response", status)
				}
				return body["application/json"].(map[string]any)["schema"].(map[string]any)
			}
			schema := jsonSchema("200")
			if tc.data == "" {
				if schema["type"] != "object" || schema["maxProperties"] != float64(0) {
					t.Errorf("init should return {}: %v", schema)
				}
				e := jsonSchema("409")["properties"].(map[string]any)["errors"].(map[string]any)
				if e["properties"].(map[string]any)["details"].(map[string]any)["$ref"] != "#/components/schemas/ProjectUsageInitHold" {
					t.Error("missing hold details on init refusal")
				}
				return
			}
			props := schema["properties"].(map[string]any)
			data := props["data"].(map[string]any)
			if tc.page != "" {
				if data["type"] != "array" || props["paging"].(map[string]any)["$ref"] != "#/components/schemas/"+tc.page {
					t.Fatalf("wrong paging: %v", props)
				}
				data = data["items"].(map[string]any)
			} else if props["paging"] != nil {
				t.Error("unexpected paging")
			}
			if either, ok := data["anyOf"].([]any); ok && tc.path == "{id}/billing" { // the short answer of who may not read the profile
				if len(either) != 2 || either[1].(map[string]any)["$ref"] != "#/components/schemas/BillingPayerSummary" {
					t.Errorf("answers %v", either)
				}
				data = either[0].(map[string]any)
			}
			if data["$ref"] != "#/components/schemas/"+tc.data {
				t.Errorf("data %v, want %s", data, tc.data)
			}
			for key := range props {
				if !slices.Contains(schema["required"].([]any), any(key)) {
					t.Errorf("envelope must require %s", key)
				}
			}
		})
	}
}
