package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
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
		{"ambiguous provider conflict with Retry-After", 409, "", "5", "UNCERTAIN", "", ""},
		{"invalid answer", 200, "{", "", "UNCERTAIN", "", ""},
		{"rowless volume", 200, `{"data":{"projectId":"p","type":"VOLUME","serviceId":"svc","externalId":"storage:vol","data":{"volume":{"slot":"scsi1"}}}}`, "", "UNCERTAIN", "storage:vol", ""},
		{"no slot adoption", 200, `{"data":{"projectId":"p","type":"VOLUME","serviceId":"svc","data":{"volume":{"slot":"scsi1","name":"private"}}}}`, "", "UNCERTAIN", "", ""},
		{"rowless network", 200, `{"data":{"projectId":"p","type":"NETWORK","serviceId":"svc","externalId":"net1"}}`, "", "UNCERTAIN", "net1", ""},
		{"unconfirmed database", 202, `{"data":{"id":"dbrow","projectId":"p","type":"DATABASE_CLUSTER","serviceId":"svc","externalId":"db1","data":{"database":{"status":"CREATE_UNCONFIRMED"}}}}`, "", "UNCERTAIN", "db1", "dbrow"},
		{"unconfirmed cluster", 202, `{"data":{"id":"krow","projectId":"p","type":"KUBERNETES_CLUSTER","serviceId":"svc","externalId":"pc-c-12345678","data":{"cluster":{"status":"CREATE_UNCONFIRMED"}}}}`, "", "UNCERTAIN", "pc-c-12345678", "krow"},
		{"confirmed cluster", 200, `{"data":{"id":"krow","projectId":"p","type":"KUBERNETES_CLUSTER","serviceId":"svc","externalId":"pc-c-12345678","data":{"cluster":{"status":"PENDING"}}}}`, "", "DONE", "pc-c-12345678", "krow"},
		{"wrong project", 200, `{"data":{"id":"other","projectId":"elsewhere","externalId":"private","serviceId":"svc","type":"VOLUME"}}`, "", "UNCERTAIN", "", ""},
		{"server", 202, `{"data":{"id":"row","projectId":"p","type":"SERVER","serviceId":"svc","ephemeralData":{"password":"private"}}}`, "", "DONE", "", "row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			status := tc.status
			if tc.retry != "" {
				httpx.WriteError(w, httpx.NewError(tc.status, tc.status, "busy").WithRetryAfter(5))
				if w.Header().Get("Retry-After") != tc.retry {
					t.Fatal("missing Retry-After fixture")
				}
				status, tc.answer = w.Code, w.Body.String()
			}
			set := settleCreate("p", status, []byte(tc.answer), &createAttempt{dispatched: true}, now)
			state, _ := set["state"].(string)
			ext, _ := set["externalId"].(string)
			row, _ := set["resourceId"].(string)
			encoded, _ := json.Marshal(set)
			if state != tc.state || ext != tc.external || row != tc.row || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "scsi1") || (set["expiresAt"] != nil) != (state == "DONE") {
				t.Errorf("settlement: %s", encoded)
			}
		})
	}
	if got := settleCreate("p", 503, nil, &createAttempt{}, now); got != nil {
		t.Fatal("pre-dispatch refusal held")
	}
	a := &createAttempt{}
	ctx := context.WithValue(t.Context(), createAttemptKey{}, a)
	markCreateDispatch(context.WithoutCancel(ctx), "svc", cloud.TypeDatabaseCluster, "pc-d-12345678")
	if set := settleCreate("p", 500, nil, a, now); set["externalId"] != "pc-d-12345678" || set["state"] != "UNCERTAIN" {
		t.Fatal(set)
	}
}

// A disk that a busy storage or VM kept from being made frees the key, and the answer is "try again", not a broken backend.
func TestBusyVolumeCreateFreesItsKey(t *testing.T) {
	storage := &pve.TaskFailedError{ExitStatus: "cfs-lock 'storage-nas' error: got lock request timeout"}
	if he := pveVolumeErr(fmt.Errorf("%w: %w", pve.ErrVolumeNotMade, storage)); he.Status != http.StatusConflict || !strings.Contains(he.Msg, "storage is busy") {
		t.Errorf("answer %d %q", he.Status, he.Msg)
	}
	busy := fmt.Errorf("add: %w", pve.ErrHoldersBusy)
	if he := pveVolumeErr(busy); he.Status != http.StatusConflict || he.RetryAfter != 60 || !strings.HasSuffix(he.Msg, "still running. Try again in a minute") {
		t.Errorf("answer %d %q, Retry-After %d", he.Status, he.Msg, he.RetryAfter)
	}
	for _, tc := range []struct {
		err  error
		free bool
	}{{busy, true}, {fmt.Errorf("%w: %w", pve.ErrVolumeNotMade, storage), true}, {storage, false}} {
		a := &createAttempt{}
		ctx := context.WithValue(t.Context(), createAttemptKey{}, a)
		markCreateDispatch(ctx, "svc", cloud.TypeVolume, "")
		volumeCreateRefusal(ctx, tc.err)
		if free := settleCreate("p", 409, nil, a, time.Now()) == nil; free != tc.free {
			t.Errorf("%v: key free %v, want %v", tc.err, free, tc.free)
		}
	}
}

func TestCreateRecoveryPreflight(t *testing.T) {
	for _, kind := range []string{cloud.TypeNetwork, cloud.TypeSecurityGroup, cloud.TypeVolume, cloud.TypeLoadBalancer, cloud.TypeKeypair, cloud.TypeImage, "UNKNOWN"} {
		t.Run(kind, func(t *testing.T) {
			a := &createAttempt{}
			r := httptest.NewRequest("POST", "/project/p/cloud", nil)
			r = r.WithContext(context.WithValue(r.Context(), createAttemptKey{}, a))
			w := httptest.NewRecorder()
			(&Handler{}).pveCreate(w, r, nil, &Project{ID: "p"}, &externalservice.ExternalService{ID: "svc"}, kind, map[string]any{})
			if w.Code != 400 || a.dispatched || settleCreate("p", w.Code, w.Body.Bytes(), a, time.Now()) != nil {
				t.Fatalf("preflight %d %+v", w.Code, a)
			}
		})
	}
	for _, tc := range []struct {
		kind string
		err  error
		free bool
	}{
		{cloud.TypeSecurityGroup, pve.ErrFirewallBusy, true},
		{cloud.TypeSecurityGroup, pve.ErrFirewallLockBusy, true},
		{cloud.TypeSecurityGroup, httpx.NewError(409, 409, "busy").WithRetryAfter(5), false},
		{cloud.TypeNetwork, pve.ErrFirewallBusy, false},
	} {
		a := &createAttempt{}
		ctx := context.WithValue(t.Context(), createAttemptKey{}, a)
		markCreateDispatch(ctx, "svc", tc.kind, "")
		securityGroupCreateRefusal(ctx, tc.err)
		if released := settleCreate("p", 409, nil, a, time.Now()) == nil; released != tc.free {
			t.Errorf("%s %v released=%t", tc.kind, tc.err, released)
		}
	}
}

// A database create that is refused before its first write frees its key, so the same request can be sent again. From the
// first write on the key stays.
func TestCreateRecoveryDatabaseBeforeItsFirstWrite(t *testing.T) {
	for _, storeAway := range []bool{true, false} {
		h, a, p, es, _ := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
		old, _ := h.dbaasFor(es)
		cfg := old.Config()
		cfg.Limits, cfg.ChartVersion = dbaas.Limits{MaxCPU: 32, MaxMemoryGiB: 128, MaxStorageGiB: 2048}, "0.8.0"
		if storeAway {
			cfg.Backup = dbaas.BackupConfig{Endpoint: "https://store.example", Bucket: "backups", PlatformManaged: true}
			cfg.BackupKey = func(context.Context, string) (string, string, error) { return "", "", errors.New("no answer") }
		}
		api := &createStopAPI{readInvariantAPI: a}
		svc := dbaas.NewWithAPI(api, cfg, es.ID)
		h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) { return svc, nil }
		attempt, w := &createAttempt{}, httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/fixture", nil)
		h.dbaasCreate(w, r.WithContext(context.WithValue(r.Context(), createAttemptKey{}, attempt)), nil, p, es, providers.CreateRequest{Type: cloud.TypeDatabaseCluster, Data: map[string]any{
			"name": "fixture", "engine": "postgresql", "version": "fixture", "replicas": float64(1), "cpu": float64(2), "memoryGiB": float64(4), "storageGiB": float64(20)}})
		freed := settleCreate("p1", w.Code, w.Body.Bytes(), attempt, time.Now()) == nil
		if w.Code < 400 || freed != storeAway || (api.writes == 0) != storeAway {
			t.Errorf("store away %t: %d %s, %d writes, key freed %t", storeAway, w.Code, w.Body, api.writes, freed)
		}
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
