//go:build integration

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestLBUpdateConfigExpectedPostgres(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("lb"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, err := pgc.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	var calls, factories atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api2/json/cluster/resources" {
			t.Errorf("unexpected Proxmox call: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[]}`)
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	users, orgs := user.NewRepo(db), org.NewRepo(db)
	h := &Handler{cloud: cloud.NewRepo(db), sdnLock: lock.New(db), audit: audit.NewService(audit.NewRepo(db), nil),
		users: users, billing: billing.NewRepo(db), policy: NewPolicy(org.NewPolicy(orgs)), svc: NewService(NewRepo(db), orgs, nil, users, nil),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), nil),
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
			factories.Add(1)
			return ps, nil
		}}
	proj := &Project{ID: "p1", Status: StatusEnabled, Memberships: []Membership{{Sub: "owner", Role: RoleOwner}}, Services: []any{map[string]any{"serviceId": "svc"}}}
	if _, err := h.svc.repo.Insert(ctx, proj); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": "svc", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC()
	row := &cloud.CloudResource{ExternalID: "lb-abc", ServiceID: "svc", ProjectID: proj.ID, Type: cloud.TypeLoadBalancer, CreatedAt: &created}
	if err := setLBRow(row, &loadBalancer{ID: "abc", Name: "web", Status: lbStatusActive, PrivateIP: "10.0.0.31"}); err != nil {
		t.Fatal(err)
	}
	row, err = h.cloud.Insert(ctx, row)
	if err != nil {
		t.Fatal(err)
	}

	resourceRequest := func(method, suffix string, body []byte) *http.Request {
		r := httptest.NewRequest(method, "/project/"+proj.ID+"/cloud/"+row.ID+suffix, bytes.NewReader(body))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", proj.ID)
		rctx.URLParams.Add("resourceId", row.ID)
		return r.WithContext(httpx.WithRC(context.WithValue(r.Context(), chi.RouteCtxKey, rctx), &httpx.RequestContext{Sub: "owner"}))
	}
	read := func() (*cloud.CloudResource, map[string]any) {
		t.Helper()
		w := httptest.NewRecorder()
		h.cloudGet(w, resourceRequest(http.MethodGet, "", nil))
		var response httpx.Response[cloud.CloudResource]
		if err := json.Unmarshal(w.Body.Bytes(), &response); w.Code != http.StatusOK || err != nil || response.Data == nil {
			t.Fatalf("GET: %d %s (%v)", w.Code, w.Body, err)
		}
		out, _ := response.Data.Data[lbDataKey].(map[string]any)
		listeners, hasListeners := out["listeners"]
		pools, hasPools := out["pools"]
		if !hasListeners || !hasPools {
			t.Fatalf("GET lacks listeners or pools: %s", w.Body)
		}
		return response.Data, map[string]any{"listeners": listeners, "pools": pools}
	}
	config := func(ports ...int) map[string]any {
		ls := make([]pve.LBListener, 0, len(ports))
		for _, port := range ports {
			ls = append(ls, pve.LBListener{Port: port, Pool: "web"})
		}
		return map[string]any{"listeners": ls, "pools": []pve.LBPool{{Name: "web"}}}
	}
	update := func(data map[string]any, code int, message string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"action": "UPDATE_CONFIG", "data": data})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.cloudAction(w, resourceRequest(http.MethodPost, "/action", body))
		if w.Code != code || !strings.Contains(w.Body.String(), message) {
			t.Fatalf("UPDATE_CONFIG: got %d %s, want %d containing %q", w.Code, w.Body, code, message)
		}
	}
	_, empty := read()
	if empty["listeners"] != nil || empty["pools"] != nil {
		t.Fatalf("expected a new row's null lists, got %+v", empty)
	}
	first := config(80)
	first["expected"] = empty
	update(first, http.StatusOK, "")
	_, old := read()

	// D10: a console client omits expected and adds a listener after the IaC client read its baseline.
	update(config(80, 81), http.StatusOK, "")
	before, current := read()
	stale := config(82)
	stale["expected"] = old
	requests, providers := calls.Load(), factories.Load()
	malformed := config(82)
	malformed["expected"] = map[string]any{"listeners": current["listeners"]}
	update(malformed, http.StatusBadRequest, "expected")
	update(stale, http.StatusConflict, "changed since it was read")
	after, _ := read()
	if calls.Load() != requests || factories.Load() != providers || !after.UpdatedAt.Equal(*before.UpdatedAt) || !reflect.DeepEqual(after.Data, before.Data) {
		t.Fatalf("rejected request changed the row or reached Proxmox: before %+v, after %+v; %d calls, %d clients created (want none)",
			before, after, calls.Load()-requests, factories.Load()-providers)
	}

	// Unrelated status changes don't invalidate the read configuration.
	if _, err := h.lbEdit(ctx, es, row.ExternalID, func(lb *loadBalancer) { lb.StatusMessage = "A status change" }); err != nil {
		t.Fatal(err)
	}
	matching := config(83)
	matching["expected"] = current
	update(matching, http.StatusOK, "")
	cur, concurrent := read()
	requests, providers = calls.Load(), factories.Load()

	// Two writers of the same snapshot cannot both proceed to member lookup and save.
	start, results := make(chan struct{}), make(chan error, 2)
	for _, port := range []int{84, 85} {
		go func() {
			data := config(port)
			data["expected"] = concurrent
			<-start
			results <- h.pveLBUpdateConfig(ctx, es, proj, cur, data)
		}()
	}
	close(start)
	var accepted, conflicts int
	for range 2 {
		err := <-results
		var he *httpx.HTTPError
		switch {
		case err == nil:
			accepted++
		case errors.As(err, &he) && he.Status == http.StatusConflict && strings.Contains(he.Msg, "changed since it was read"):
			conflicts++
		default:
			t.Errorf("unexpected error from concurrent update: %v", err)
		}
	}
	// The winner's inventory lookup reads both the VMs and their nodes.
	if accepted != 1 || conflicts != 1 || factories.Load() != providers+1 || calls.Load() != requests+2 {
		t.Fatalf("concurrent updates: %d successes, %d conflicts, %d Proxmox clients and %d inventory calls; want 1, 1, 1 and 2",
			accepted, conflicts, factories.Load()-providers, calls.Load()-requests)
	}
}
