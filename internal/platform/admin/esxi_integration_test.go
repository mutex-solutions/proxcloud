//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The recorded replies of an ESXi host through the operator routes: the list, one VM, and every refusal.
func TestESXiInventoryRoutes(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	for id, provider := range map[string]string{"svc": "proxmox", "k8s": "kamaji"} {
		if err := db.C(externalServiceCollection).Upsert(ctx, id, &externalservice.ExternalService{Config: pgdoc.M{"provider": provider}}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("../../cloud/pve/testdata/esxi/responses.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	const efi, bios = "source:ha-datacenter/lab-vmfs/old/guest.vmx", "source:ha-datacenter/lab-vmfs/other/other.vmx"
	meta := map[string]string{}
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("a write: %s %s", r.Method, path)
		case path == "/nodes":
			fmt.Fprint(w, `{"data":[{"node":"one","status":"online"},{"node":"two","status":"online"},{"node":"three","status":"offline"}]}`)
		case path == "/storage":
			fmt.Fprint(w, `{"data":[{"storage":"source","type":"esxi","content":"import","nodes":"one,three"},{"storage":"off","type":"esxi","content":"import","disable":1},{"storage":"local","type":"dir","content":"import"}]}`)
		case path == "/nodes/one/storage/source/content" && !down:
			_, _ = w.Write(recorded["content"])
		case path == "/nodes/one/storage/source/import-metadata" && !down:
			_, _ = w.Write(recorded[meta["source:"+r.URL.Query().Get("volume")]])
		case down:
			http.Error(w, "storage 'source' is not online", http.StatusInternalServerError)
		default:
			t.Errorf("a read that the checks should have stopped: %s", path)
		}
	}))
	defer srv.Close()
	h := &Handler{adminIssuer: "operator-realm", esSvc: externalservice.NewService(externalservice.NewRepo(db), nil),
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
			return pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "")
		}}
	router := chi.NewRouter()
	h.Routes(router)
	op := &httpx.RequestContext{SigV4KeyID: "pk"}
	list := func(svc, node, store string) string {
		return "/admin/service/" + svc + "/esxi-vms?" + url.Values{"node": {node}, "storage": {store}}.Encode()
	}
	one := func(node, volume string) string {
		return "/admin/service/svc/esxi-vm?" + url.Values{"node": {node}, "volume": {volume}}.Encode()
	}
	get := func(path string, rc *httpx.RequestContext, code int, want ...string) {
		t.Helper()
		w := tuDo(router, "GET", path, "", rc)
		if w.Code != code {
			t.Errorf("%s: %d %s, want %d", path, w.Code, w.Body, code)
		}
		for _, s := range want {
			if !strings.Contains(w.Body.String(), s) {
				t.Errorf("%s: no %s in %s", path, s, w.Body)
			}
		}
	}
	meta[efi], meta[bios] = "off", "running"
	get(list("svc", "one", "source"), op, 200, `{"volid":"`+efi+`","name":"Example VM"}`, `{"volid":"`+bios+`","name":"Other VM"}`)
	get(one("one", efi), op, 200, `"volid":"`+efi+`"`, `"uuid":"2b1a4d56-4d3c-6f5e-7081-92a3b4c5d6e7"`, `"firmware":"uefi"`, `"vcpus":6`, `"memoryMiB":8192`,
		`{"volid":"source:ha-datacenter/lab-vmfs/data + 1/data.vmdk","size":8589934592}`, `"net0":{"model":"vmxnet3","macaddr":"00:50:56:2a:00:01"}`, `"observedPower":"off"`)
	get(one("one", bios), op, 200, `"firmware":"bios"`, `"observedPower":"on"`)

	tenant := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}
	get(list("svc", "one", "source"), tenant, 403)
	get(one("one", efi), tenant, 403)
	get(list("k8s", "one", "source"), op, 400)
	for _, at := range [][2]string{{"one", "local"}, {"one", "off"}, {"one", "missing"}, {"one", ""}, {"two", "source"}, {"three", "source"}, {"", "source"}, {"one/x", "source"}} {
		get(list("svc", at[0], at[1]), op, 400)
		get(one(at[0], at[1]+":ha-datacenter/lab-vmfs/old/guest.vmx"), op, 400)
	}
	for _, volume := range []string{"source:ha-datacenter/lab-vmfs/old/other.vmx", "source:Example VM", "source:"} {
		get(one("one", volume), op, 404, "not listed")
	}
	meta[bios] = "child"
	get(one("one", bios), op, 409, "consolidate")
	down = true
	get(list("svc", "one", "source"), op, 502)
	get(one("one", efi), op, 502)
}
