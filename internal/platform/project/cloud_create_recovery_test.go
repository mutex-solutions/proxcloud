package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestCreateRecoverySettlement(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name                                string
		status                              int
		answer, retry, state, external, row string
	}{
		{"lost response", 0, "", "", "UNCERTAIN", "", ""},
		{"provider error", 502, `{"errors":{"message":"private"}}`, "", "UNCERTAIN", "", ""},
		{"conflict after dispatch", 409, "", "", "UNCERTAIN", "", ""},
		{"busy before write", 409, "", "5", "", "", ""},
		{"invalid answer", 200, "{", "", "UNCERTAIN", "", ""},
		{"rowless volume", 200, `{"data":{"projectId":"p","type":"VOLUME","serviceId":"svc","externalId":"storage:vol","data":{"volume":{"slot":"scsi1"}}}}`, "", "UNCERTAIN", "storage:vol", ""},
		{"no slot adoption", 200, `{"data":{"projectId":"p","type":"VOLUME","serviceId":"svc","data":{"volume":{"slot":"scsi1","name":"private"}}}}`, "", "UNCERTAIN", "", ""},
		{"rowless network", 200, `{"data":{"projectId":"p","type":"NETWORK","serviceId":"svc","externalId":"net1"}}`, "", "UNCERTAIN", "net1", ""},
		{"unconfirmed database", 202, `{"data":{"id":"dbrow","projectId":"p","type":"DATABASE_CLUSTER","serviceId":"svc","externalId":"db1","data":{"database":{"status":"CREATE_UNCONFIRMED"}}}}`, "", "UNCERTAIN", "db1", "dbrow"},
		{"wrong project", 200, `{"data":{"id":"other","projectId":"elsewhere","externalId":"private","serviceId":"svc","type":"VOLUME"}}`, "", "UNCERTAIN", "", ""},
		{"server", 202, `{"data":{"id":"row","projectId":"p","type":"SERVER","serviceId":"svc","ephemeralData":{"password":"private"}}}`, "", "DONE", "", "row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := settleCreate("p", tc.status, []byte(tc.answer), &createAttempt{dispatched: true}, tc.retry, now)
			state, _ := set["state"].(string)
			ext, _ := set["externalId"].(string)
			row, _ := set["resourceId"].(string)
			encoded, _ := json.Marshal(set)
			if state != tc.state || ext != tc.external || row != tc.row || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "scsi1") || (set["expiresAt"] != nil) != (state == "DONE") {
				t.Errorf("settlement: %s", encoded)
			}
		})
	}
	if got := settleCreate("p", 503, nil, &createAttempt{}, "", now); got != nil {
		t.Fatal("pre-dispatch refusal held")
	}
	a := &createAttempt{}
	ctx := context.WithValue(t.Context(), createAttemptKey{}, a)
	markCreateDispatch(context.WithoutCancel(ctx), "svc", cloud.TypeDatabaseCluster, "pc-d-12345678")
	if set := settleCreate("p", 500, nil, a, "", now); set["externalId"] != "pc-d-12345678" || set["state"] != "UNCERTAIN" {
		t.Fatal(set)
	}
}

func TestCreateRecoveryLookup(t *testing.T) {
	now := time.Now().UTC()
	owner := &httpx.RequestContext{Sub: "machine", Issuer: "issuer"}
	id := idempotencyID("p", owner, "k")
	for _, tc := range []struct {
		name  string
		state string
	}{
		{"done", "DONE"}, {"other caller", "FREE"}, {"other project", "FREE"}, {"running", "IN_PROGRESS"}, {"crash", "UNCERTAIN"}, {"expired", "UNCERTAIN"}, {"gone", "UNCERTAIN"}, {"foreign", "UNCERTAIN"}, {"account", "UNCERTAIN"}, {"changed service", "UNCERTAIN"}, {"malformed", "UNCERTAIN"}, {"unconfirmed", "UNCERTAIN"}, {"read error", ""}, {"row error", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := id
			d := idempotencyDoc{ID: id, ProjectID: "p", State: "DONE", ResourceID: "row", Status: 202, ActualServiceID: "svc", ResourceType: cloud.TypeNetwork, ExternalID: "net1", JobID: "private", RequestHash: "private", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
			row := &cloud.CloudResource{ID: "row", ProjectID: "p", ServiceID: "svc", Type: cloud.TypeNetwork, ExternalID: "net1", Data: map[string]any{"secret": "private"}}
			switch tc.name {
			case "other caller":
				query = idempotencyID("p", &httpx.RequestContext{Sub: "other", Issuer: "issuer"}, "k")
			case "other project":
				query = idempotencyID("other", owner, "k")
			case "running":
				d.State = "IN_PROGRESS"
			case "crash":
				d.State = "IN_PROGRESS"
				d.CreatedAt = now.Add(-idempotencyRunning)
			case "expired":
				d.ExpiresAt = now.Add(-time.Second)
			case "gone":
				row = nil
			case "foreign":
				row.ProjectID = "foreign"
			case "account":
				row.Type = cloud.TypeKeypair
				row.ProjectID = ""
			case "changed service":
				row.ServiceID = "other"
			case "malformed":
				d.State = "unexpected"
				d.ResourceID = ""
				d.ExternalID = ""
			case "unconfirmed":
				d.ResourceID = ""
				d.State = "UNCERTAIN"
			}
			get := func(_ context.Context, key string, out any) (bool, error) {
				if tc.name == "read error" {
					return false, errors.New("unavailable")
				}
				*out.(*idempotencyDoc) = d
				return key == id, nil
			}
			find := func(_ context.Context, key string) (*cloud.CloudResource, error) {
				if tc.name == "row error" {
					return nil, errors.New("unavailable")
				}
				if key != "row" {
					t.Fatal(key)
				}
				return row, nil
			}
			got, err := lookupCreate(t.Context(), "p", query, now, get, find)
			b, _ := json.Marshal(got)
			if (err != nil) != (tc.state == "") || got.State != tc.state || strings.Contains(string(b), "private") {
				t.Fatalf("lookup %s %v", b, err)
			}
			switch tc.name {
			case "done":
				if got.ResourceID != "row" || got.ServiceID != "svc" {
					t.Fatal(got)
				}
			case "unconfirmed":
				if got.ExternalID != "net1" || got.ResourceID != "" {
					t.Fatal(got)
				}
			case "foreign", "account", "changed service", "gone", "other project", "other caller":
				if got.ResourceID != "" || got.ExternalID != "" {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestCreateRecoveryPathAndBuild(t *testing.T) {
	for _, k := range []string{"uuid-1", "a/b", "a%2Fb", "a?c#d", "a+b", "a b", strings.Repeat("x", 256)} {
		r := httptest.NewRequest("GET", "/api/v1/project/p/cloud/creates/"+url.PathEscape(k), nil)
		if got, ok := createKeyFromPath(r); got != k || ok != validIdempotencyKey(k) {
			t.Fatalf("key %q => %q %v", k, got, ok)
		}
	}
	for _, code := range []string{"clone_left_busy", "build_unproven", "resume_failed", "media_publish_unknown", "cleaned_up", "build_failed"} {
		if !serverCreateUncertain(&pveServerBuild{BuildName: "clone"}, code) {
			t.Fatal(code)
		}
	}
	if serverCreateUncertain(&pveServerBuild{BuildName: "not-dispatched"}, "image_gone") {
		t.Fatal("source refusal held")
	}
}
