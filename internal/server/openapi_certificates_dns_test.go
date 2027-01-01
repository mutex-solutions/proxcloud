package server

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type projectCertDNSOpenAPIObject = map[string]any

func projectCertDNSOpenAPIGet(value any, path ...string) any {
	for _, part := range path {
		obj, _ := value.(projectCertDNSOpenAPIObject)
		value = obj[part]
	}
	return value
}

func projectCertDNSOpenAPIDoc(t *testing.T) projectCertDNSOpenAPIObject {
	t.Helper()
	var doc projectCertDNSOpenAPIObject
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// Every registered certificate and DNS operation must have its typed response,
// applicable body and query parameters, and the handler's permission and status codes.
func TestOpenAPIProjectCertificateDNSOperations(t *testing.T) {
	const prefix = "/api/v1/project/{id}/"
	const schema = "#/components/schemas/"
	const response = "#/components/responses/"
	const read, manage, api = rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage, rbac.ProjectCloudResourceAPIAcc
	doc := projectCertDNSOpenAPIDoc(t)
	cases := []struct {
		method, suffix, permission, request, data, query, statuses string
		optional, noStore                                          bool
	}{
		{"get", "certificate-options", read, "", "ProjectCertOptions|ProjectCertOptionsSummary", "view", "", false, false},
		{"get", "certificates", read, "", "[]ProjectCertView", "", "", false, false},
		{"post", "certificates", manage, "ProjectCertCreate", "ProjectCertView", "", "400 409", false, false},
		{"post", "certificates/check", manage, "ProjectCertCheck", "[]ProjectDNSTodoItem", "", "400 409", false, false},
		{"get", "certificates/{certId}", read, "", "ProjectCertView", "", "", false, false},
		{"put", "certificates/{certId}", manage, "ProjectCertReplace", "ProjectCertView", "", "400 409", false, false},
		{"delete", "certificates/{certId}", manage, "", "EmptySuccess", "", "409", false, false},
		{"post", "certificates/{certId}/renew", manage, "ProjectCertRenew", "ProjectCertView", "", "400 409", false, false},
		{"get", "dns-credentials", read, "", "[]ProjectDNSCredentialView|[]ProjectDNSCredentialSummary", "view", "", false, false},
		{"post", "dns-credentials", api, "ProjectDNSCredentialCreate", "ProjectDNSCredentialView", "", "400 409 502", false, false},
		{"put", "dns-credentials/{credId}", api, "ProjectDNSCredentialReplace", "ProjectDNSCredentialView", "", "400 409 502", false, false},
		{"delete", "dns-credentials/{credId}", api, "", "ProjectDNSCredentialDeleted", "", "409", false, false},
		{"post", "dns-credentials/{credId}/check", api, "ProjectDNSCredentialCheckInput", "ProjectDNSCredentialChecked", "", "400 409 502", true, false},
		{"post", "dns-lookup", read, "ProjectDNSLookupInput", "ProjectDNSLookupResult", "", "400 502", false, false},
		{"get", "dns-names", read, "", "[]ProjectDNSNameView", "", "", false, false},
		{"post", "dns-names/{nameId}/put-back", manage, "", "ProjectDNSNameView", "", "409 502", false, false},
		{"get", "public-addresses", read, "", "[]ProjectPublicAddress", "", "", false, false},
		{"put", "public-addresses/{serviceId}/{ip}/reverse", manage, "ProjectReverseNameInput", "ProjectPublicAddress", "", "400 409", false, false},
		{"delete", "public-addresses/{serviceId}/{ip}/reverse", manage, "", "ProjectPublicAddress", "", "", false, false},
		{"post", "dns-ownership", manage, "ProjectDNSOwnershipStart", "ProjectDNSOwnershipChallenge", "", "400 409 502", false, true},
		{"get", "dns-ownership/{ownershipId}", manage, "", "ProjectDNSOwnershipStatus", "serviceId", "", false, true},
		{"delete", "dns-ownership/{ownershipId}", manage, "", "ProjectDNSOwnershipStatus", "serviceId", "", false, false},
		{"post", "dns-ownership/{ownershipId}/verify", manage, "ProjectDNSOwnershipVerify", "ProjectDNSOwnershipStatus", "", "400 409 502", false, true},
	}
	security, _ := doc["security"].([]any)
	if len(security) != 1 || projectCertDNSOpenAPIGet(security[0], "bearerAuth") == nil {
		t.Fatalf("root security = %v, want bearerAuth", security)
	}
	checkData := func(t *testing.T, value any, want string) {
		t.Helper()
		var shapes []any
		if alts, ok := projectCertDNSOpenAPIGet(value, "anyOf").([]any); ok {
			shapes = alts
		} else {
			shapes = []any{value}
		}
		var got []string
		for _, shape := range shapes {
			if projectCertDNSOpenAPIGet(shape, "type") == "array" {
				r, _ := projectCertDNSOpenAPIGet(shape, "items", "$ref").(string)
				got = append(got, "[]"+strings.TrimPrefix(r, schema))
			} else {
				r, _ := projectCertDNSOpenAPIGet(shape, "$ref").(string)
				got = append(got, strings.TrimPrefix(r, schema))
			}
		}
		if !slices.Equal(got, strings.Split(want, "|")) {
			t.Errorf("data schema = %v, want %s", got, want)
		}
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		path := prefix + tc.suffix
		key := strings.ToUpper(tc.method) + " " + path
		covered[key] = true
		t.Run(key, func(t *testing.T) {
			op, ok := projectCertDNSOpenAPIGet(doc, "paths", path, tc.method).(projectCertDNSOpenAPIObject)
			if !ok {
				t.Fatal("operation missing")
			}
			if _, set := op["security"]; set {
				t.Error("operation must inherit global bearer security")
			}
			desc, _ := op["description"].(string)
			if strings.HasPrefix(tc.suffix, "public-addresses") && !strings.Contains(desc, "API level 13") {
				t.Error("reverse names require API level 13")
			}
			if !strings.Contains(desc, "Requires `"+tc.permission+"`.") {
				t.Errorf("missing required permission %s", tc.permission)
			}
			params, _ := op["parameters"].([]any)
			query := map[string]bool{}
			for _, p := range params {
				if projectCertDNSOpenAPIGet(p, "in") == "query" {
					name, _ := projectCertDNSOpenAPIGet(p, "name").(string)
					query[name] = projectCertDNSOpenAPIGet(p, "required") == true
				}
			}
			wantQuery := map[string]bool{}
			if tc.query != "" {
				wantQuery[tc.query] = tc.query == "serviceId"
			}
			if !maps.Equal(query, wantQuery) {
				t.Errorf("query = %v, want %v", query, wantQuery)
			}
			body := op["requestBody"]
			if tc.request == "" {
				checkOpenAPINoRequestBody(t, tc.method, path, body)
			} else if projectCertDNSOpenAPIGet(body, "required") != !tc.optional || projectCertDNSOpenAPIGet(body, "content", "application/json", "schema", "$ref") != schema+tc.request {
				t.Errorf("request body = %v, want %s (optional = %t)", body, tc.request, tc.optional)
			}

			resp, _ := op["responses"].(projectCertDNSOpenAPIObject)
			statuses := append([]string{"200", "401", "403", "404", "503", "default"}, strings.Fields(tc.statuses)...)
			if tc.method != "get" {
				statuses = append(statuses, "429")
			}
			if tc.request != "" {
				statuses = append(statuses, "413")
			}
			if got, want := slices.Sorted(maps.Keys(resp)), slices.Sorted(slices.Values(statuses)); !slices.Equal(got, want) {
				t.Errorf("responses %v, want %v", got, want)
			}
			for _, status := range statuses {
				want := response + "Error"
				switch {
				case status == "200":
					continue
				case status == "401":
					want = response + "Unauthorized"
				case status == "409" && tc.method == "put" && tc.suffix == "certificates/{certId}":
					if got := projectCertDNSOpenAPIGet(resp[status], "content", "application/json", "schema", "$ref"); got != schema+"ProjectCertReplaceConflict" {
						t.Errorf("certificate replacement conflict schema = %v", got)
					}
					continue
				}
				if got := projectCertDNSOpenAPIGet(resp[status], "$ref"); got != want {
					t.Errorf("%s response ref = %v, want %s", status, got, want)
				}
			}
			if got := projectCertDNSOpenAPIGet(resp["200"], "headers", "X-Proxcloud-Api-Level", "$ref"); got != "#/components/headers/ApiLevel" {
				t.Errorf("200 API level header ref = %v", got)
			}
			if got := projectCertDNSOpenAPIGet(resp["200"], "headers", "Cache-Control", "schema", "const"); (got == "no-store") != tc.noStore {
				t.Errorf("Cache-Control = %v, want no-store = %t", got, tc.noStore)
			}
			success := projectCertDNSOpenAPIGet(resp["200"], "content", "application/json", "schema")
			if got, _ := projectCertDNSOpenAPIGet(success, "required").([]any); !slices.Equal(got, []any{"data"}) {
				t.Errorf("success required = %v, want only data", got)
			}
			props, _ := projectCertDNSOpenAPIGet(success, "properties").(projectCertDNSOpenAPIObject)
			if len(props) != 1 {
				t.Errorf("success properties = %v, want only data without paging", props)
			}
			checkData(t, props["data"], tc.data)
		})
	}
	for key, route := range openAPICustomerRoutes(t) {
		suffix := strings.TrimPrefix(route, prefix)
		if (strings.HasPrefix(suffix, "certificate") || strings.HasPrefix(suffix, "dns")) && !covered[key] {
			t.Errorf("uncovered project certificate or DNS operation: %s", key)
		}
	}
}

// Compare reusable view components to the wire keys of their Go types. The
// private project views are checked by their public projection contract rather
// than exposing storage types in production merely for OpenAPI tests.
func TestOpenAPIProjectCertificateDNSShapes(t *testing.T) {
	doc := projectCertDNSOpenAPIDoc(t)
	schemas := projectCertDNSOpenAPIGet(doc, "components", "schemas")
	now := time.Unix(1700000000, 0).UTC()
	fields := dnsnames.Field{Choices: []string{"one"}, Max: 64, Pattern: "x"}
	provider := dnsnames.Provider{Fields: []dnsnames.Field{fields}, Levels: []string{"certificates"}}
	item := dnsnames.Item{Values: []dnsnames.LabelValue{{Label: "Type", Value: "TXT"}}, CheckedAt: &now, Message: "wait", Replace: []string{"previous"}}
	zone := dnsnames.Zone{CheckedAt: &now, ProvedFor: "_acme-challenge.example.invalid", NameServers: []string{"ns.example.invalid"}}
	probe := dnsnames.Record{Name: "_acme-challenge.example.invalid", Value: "synthetic-txt"}
	credential := dnsnames.View{CheckedAt: &now, Problem: "unavailable", Pending: []dnsnames.Record{probe}, Leftover: []dnsnames.Record{probe}}
	result := dnsnames.CheckResult{Zone: "example.invalid", Record: probe.Name, Message: "checked"}
	set := powerdns.RRSet{TTL: 60, ChangeType: "REPLACE", Records: []powerdns.Record{{Content: "192.0.2.1", Proxied: true, ID: "not-on-wire"}}}
	check := func(name string, want, required []string) {
		t.Helper()
		s := projectCertDNSOpenAPIGet(schemas, name)
		props, _ := projectCertDNSOpenAPIGet(s, "properties").(projectCertDNSOpenAPIObject)
		if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, want) {
			t.Errorf("%s properties = %v, want %v", name, got, want)
		}
		var got []string
		if r, ok := projectCertDNSOpenAPIGet(s, "required").([]any); ok {
			for _, key := range r {
				got = append(got, key.(string))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, required) {
			t.Errorf("%s required = %v, want %v", name, got, required)
		}
		if projectCertDNSOpenAPIGet(s, "additionalProperties") != false {
			t.Errorf("%s should describe only the properties returned in its view", name)
		}
	}
	for _, tc := range []struct {
		name       string
		full, zero any
	}{
		{"ProjectCertAuthority", dnsnames.Authority{}, dnsnames.Authority{}},
		{"ProjectDNSProviderField", fields, dnsnames.Field{}},
		{"ProjectDNSProvider", provider, dnsnames.Provider{}},
		{"ProjectDNSCredentialZone", zone, dnsnames.Zone{}},
		{"ProjectDNSCredentialProbe", probe, dnsnames.Record{}},
		{"ProjectDNSCredentialView", credential, dnsnames.View{}},
		{"ProjectDNSCredentialCheckResult", result, dnsnames.CheckResult{}},
		{"ProjectDNSCredentialChecked", struct {
			dnsnames.View
			Check *dnsnames.CheckResult `json:"check"`
		}{credential, &result}, struct {
			dnsnames.View
			Check *dnsnames.CheckResult `json:"check"`
		}{}},
		{"ProjectDNSLabelValue", dnsnames.LabelValue{}, dnsnames.LabelValue{}},
		{"ProjectDNSTodoItem", item, dnsnames.Item{}},
		{"ProjectDNSRestoredRecord", set.Records[0], powerdns.Record{}},
		{"ProjectDNSRestoredSet", set, powerdns.RRSet{}},
		{"ProjectDNSNameView", dnsnames.NameView{Item: item, Replaced: []powerdns.RRSet{set}}, dnsnames.NameView{}},
		{"ProjectPublicAddress", project.PublicAddress{}, project.PublicAddress{}},
		{"ProjectPublicAddressResource", project.PublicAddressResource{Name: "web"}, project.PublicAddressResource{}},
		{"ProjectReverseName", project.ReverseName{Message: "wait", ForwardOK: new(true), Current: "a.example.org", Warning: "old", CheckedAt: &now}, project.ReverseName{}},
		{"ProjectDNSLookupResult", dnsnames.Hosted{Zone: "example.invalid", Provider: "cloudflare", Alias: "host.example.invalid", Addresses: []string{"192.0.2.1"}, Pointer: []string{"host.example.invalid"}, Here: "example.invalid"}, dnsnames.Hosted{}},
	} {
		check(tc.name, sortedJSONKeys(t, tc.full), sortedJSONKeys(t, tc.zero))
	}
	keys := func(names string) []string { return slices.Sorted(slices.Values(strings.Fields(names))) }
	requiredCert := append(sortedJSONKeys(t, pve.LBCertificate{}), strings.Fields("id name createdAt generation status source names usedBy places")...)
	slices.Sort(requiredCert)
	fullCert := append(slices.Clone(requiredCert), strings.Fields("updatedAt acme reason nextTryAt renewAt items alarms public revoked revocation mayServe warnings")...)
	slices.Sort(fullCert)
	check("ProjectCertView", fullCert, requiredCert)
	check("ProjectCertPlace", keys("kind ref name state reason"), keys("kind ref name state"))
	check("ProjectCertRevocation", keys("state generation askedAt revokeAt revokedAt waitsFor message nextTryAt"), keys("state generation askedAt revokeAt"))
	const owner = "id serviceId name state recordName recordType expiresAt verifiedUntil nextVerifyAt"
	check("ProjectDNSOwnershipStatus", keys(owner), keys(owner))
	check("ProjectDNSOwnershipChallenge", keys(owner+" recordValue"), keys(owner+" recordValue"))
	for _, name := range []string{"verifiedUntil", "nextVerifyAt"} {
		for _, schema := range []string{"ProjectDNSOwnershipStatus", "ProjectDNSOwnershipChallenge"} {
			got, _ := projectCertDNSOpenAPIGet(schemas, schema, "properties", name, "type").([]any)
			if !slices.Contains(got, "null") {
				t.Errorf("%s.%s must accept the null value returned before verification", schema, name)
			}
		}
	}
	for _, tc := range [][2]string{{"ProjectCertCreate", "privateKey"}, {"ProjectCertReplace", "privateKey"}, {"ProjectDNSCredentialCreate", "fields"}, {"ProjectDNSCredentialCreate", "token"}, {"ProjectDNSCredentialReplace", "fields"}, {"ProjectDNSCredentialReplace", "token"}} {
		if got := projectCertDNSOpenAPIGet(schemas, tc[0], "properties", tc[1], "writeOnly"); got != true {
			t.Errorf("%s.%s must be write-only", tc[0], tc[1])
		}
	}
	details := projectCertDNSOpenAPIGet(schemas, "ProjectCertReplaceConflict", "properties", "errors", "properties", "details", "properties")
	if got := sortedJSONKeys(t, details); !slices.Equal(got, []string{"generation", "lostNames"}) {
		t.Errorf("replace conflict details = %v, want generation and lostNames", got)
	}
	if got := sortedJSONKeys(t, httpx.Response[dnsnames.Hosted]{Data: &dnsnames.Hosted{}}); !slices.Equal(got, []string{"data"}) {
		t.Errorf("success envelope keys = %v, want only data", got)
	}
}
