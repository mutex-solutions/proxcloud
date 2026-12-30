package project

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// TestOpenAPIRegistryWireShapes ties the published schema field names of the registry/S3 area to the Go structs the
// project handlers encode. It is an offline check: it reads the embedded document file and marshals zero-cost structs.
func TestOpenAPIRegistryWireShapes(t *testing.T) {
	raw, err := os.ReadFile("../../server/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	cases := []struct {
		schema string
		value  any
	}{
		{"RegistryMirror", mirrorView{
			Host: "ghcr.io", Username: "robot", UpdatedAt: now, State: "ready",
			CheckedAt: &now, Last429: &now, RetryAt: &now, Limit: "100", Remaining: "99",
		}},
		{"RegistryMirrorSettings", externalservice.RegistryMirrors{
			Enabled: true, Hosts: []string{"ghcr.io"}, AnyPublic: true, Anonymous: true, Max: 5,
		}},
		{"RegistryToken", registryToken{
			ID: "id", ProjectID: "p1", Kind: "user", Name: "ci", Hint: "pcr_1234…abcd", Push: true,
			RegistryID: "reg-1", ServiceID: "svc-1", RefID: "ext-1", Namespace: "default", Sub: "sub-1",
			CreatedAt: now, ExpiresAt: &now, LastUsedAt: &now,
		}},
		{"S3Key", s3KeyDTO{
			ID: "id", Name: "backup-app", RGWUID: "p1-backup-app", AccessKey: "access",
			SecretKey: "secret", CreatedAt: now, Warning: "old key still works",
		}},
	}
	for _, tc := range cases {
		b, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatalf("%s: %v", tc.schema, err)
		}
		var wire map[string]any
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatalf("%s: %v", tc.schema, err)
		}
		schema, ok := doc.Components.Schemas[tc.schema]
		if !ok {
			t.Errorf("schema %s missing from openapi.json", tc.schema)
			continue
		}
		got := slices.Sorted(maps.Keys(wire))
		want := slices.Sorted(maps.Keys(schema.Properties))
		if !slices.Equal(got, want) {
			t.Errorf("%s: handler marshals %v, openapi documents %v", tc.schema, got, want)
		}
	}
}
