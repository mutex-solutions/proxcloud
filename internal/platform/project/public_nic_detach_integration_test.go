//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A server that still boots does not release its public network card: it keeps the card, the address and the address
// filter, and nothing stays pending in Proxmox. The same request works once the server has booted.
func TestPublicNICThatTheGuestDidNotRelease(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("nic"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	const vm, up = "/api2/json/nodes/pve1/qemu/101/", "UPID:pve1:0:0:0:qmconfig:101:u:"
	cfg := map[string]any{"net1": "virtio=BC:24:11:00:00:01,bridge=vmbr1", "ipconfig1": "ip=203.0.113.5/29"}
	filter, booted, pending, exit := []string{"203.0.113.5"}, false, false, "OK"
	refuse := 0        // how many writes of the addresses fail
	var blocked func() // set: what happens while the write that removes the card waits for its answer
	after := 0         // the writes that come then
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if blocked != nil && r.Method != http.MethodGet {
			if r.PostForm.Get("delete") == "net1" {
				blocked()
			} else if cfg["net1"] == nil {
				after++
			}
		}
		var data any
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, vm) {
		case "GET config":
			data = cfg
		case "GET pending":
			rows := []map[string]any{}
			if pending {
				rows = append(rows, map[string]any{"key": "net1", "value": cfg["net1"], "delete": 1})
			}
			data = rows
		case "POST config":
			data, exit = up, "OK"
			if r.PostForm.Get("delete") == "ipconfig1" && refuse > 0 {
				refuse--
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if v := r.PostForm.Get("ipconfig0"); v != "" {
				cfg["ipconfig0"] = v
			}
			if r.PostForm.Get("revert") == "net1" {
				pending = false
			}
			for key := range strings.SplitSeq(r.PostForm.Get("delete"), ",") {
				if key == "net1" && !booted {
					pending, exit = true, "400 Parameter verification failed."
				} else {
					delete(cfg, key)
				}
			}
		case "GET firewall/ipset":
			data = []map[string]any{{"name": "ipfilter-net1"}}
		case "GET firewall/ipset/ipfilter-net1":
			rows := []map[string]any{}
			for _, ip := range filter {
				rows = append(rows, map[string]any{"cidr": ip})
			}
			data = rows
		case "DELETE firewall/ipset/ipfilter-net1":
			filter = nil
		case "POST firewall/ipset":
		case "POST firewall/ipset/ipfilter-net1":
			filter = append(filter, strings.TrimSuffix(r.PostForm.Get("cidr"), "/32"))
		case "GET /api2/json/cluster/sdn/vnets":
			data = []map[string]any{{"vnet": "v1", "zone": "z1", "alias": "st:p1:net"}}
		case "GET /api2/json/cluster/sdn/zones":
			data = []map[string]any{{"zone": "z1", "type": "simple"}}
		case "GET /api2/json/cluster/sdn/vnets/v1/subnets":
			data = []map[string]any{{"cidr": "10.0.0.0/24", "gateway": "10.0.0.1"}}
		case "GET /api2/json/nodes/pve1/tasks/" + up + "/status":
			data = map[string]any{"status": "stopped", "exitstatus": exit}
		default:
			t.Errorf("reached PVE: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cloud: cloud.NewRepo(db), publicIPs: NewPublicIPRepo(db)}
	if _, err := h.publicIPs.col.InsertOne(ctx, PublicIP{ID: "svc/vmbr1/203.0.113.5", ServiceID: "svc", NetworkID: "vmbr1", IP: "203.0.113.5", Prefix: 29, ProjectID: "p1", ServerID: "101", NIC: publicNIC}); err != nil {
		t.Fatal(err)
	}
	work := ctx
	detach := func() (int, error) {
		err := h.pveDetachPublicNIC(work, ps, &externalservice.ExternalService{ID: "svc"}, &Project{ID: "p1"}, &pve.ClusterResource{Node: "pve1", VMID: 101}, "101", nil)
		held, herr := h.publicIPs.ForServer(ctx, "svc", "101")
		if herr != nil {
			t.Fatal(herr)
		}
		return len(held), err
	}
	held, err := detach()
	var refused *pve.ConflictError
	if !errors.As(err, &refused) || held != 1 || pending || cfg["net1"] == nil || cfg["ipconfig1"] == nil || !slices.Equal(filter, []string{"203.0.113.5"}) {
		t.Fatalf("err=%v held=%d pending=%v cfg=%v filter=%v", err, held, pending, cfg, filter)
	}
	booted = true
	if held, err = detach(); err != nil || held != 0 || len(cfg) != 0 || len(filter) != 0 {
		t.Fatalf("err=%v held=%d cfg=%v filter=%v", err, held, cfg, filter)
	}

	// An earlier rollback restored a different static address. Only the allocation
	// tied to this VM's row goes back, not another VM's under the same number.
	server, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{"pveUUID": "current"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		row, uuid string
		wantHeld  int
	}{{"", "current", 1}, {"previous", "current", 1}, {server.ID, "different", 1}, {server.ID, "current", 0}} {
		ip := PublicIP{ID: "svc/vmbr1/203.0.113.5", ServiceID: "svc", NetworkID: "vmbr1", IP: "203.0.113.5", Prefix: 29, ProjectID: "p1", ServerID: "101", NIC: publicNIC, RowID: tc.row}
		if _, err := h.publicIPs.col.InsertOne(ctx, ip); err != nil {
			t.Fatal(err)
		}
		cfg["net1"], cfg["ipconfig1"], cfg["smbios1"] = "virtio=BC:24:11:00:00:01,bridge=vmbr1", "ip=203.0.113.6/29", "uuid="+tc.uuid
		if held, err = detach(); err != nil || held != tc.wantHeld {
			t.Fatalf("after rollback: %+v err=%v held=%d", tc, err, held)
		}
		if held > 0 {
			if _, err := h.publicIPs.col.DeleteByID(ctx, ip.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Proxmox refuses the write that gives the private card its gateway back, once: the detach still ends complete.
	for _, ip := range []PublicIP{
		{ID: "svc/vmbr1/203.0.113.5", NetworkID: "vmbr1", IP: "203.0.113.5", Prefix: 29, NIC: publicNIC},
		{ID: "svc/v1/10.0.0.30", NetworkID: "v1", IP: "10.0.0.30", Prefix: 24, NIC: "net0"},
	} {
		ip.ServiceID, ip.ProjectID, ip.ServerID = "svc", "p1", "101"
		if _, err := h.publicIPs.col.InsertOne(ctx, ip); err != nil {
			t.Fatal(err)
		}
	}
	cfg["net1"], cfg["ipconfig1"], cfg["ipconfig0"] = "virtio=BC:24:11:00:00:01,bridge=vmbr1", "ip=203.0.113.5/29", "ip=10.0.0.30/24"
	refuse = 1
	if held, err = detach(); err != nil || held != 1 || refuse != 0 || cfg["net1"] != nil || cfg["ipconfig1"] != nil || cfg["ipconfig0"] != "ip=10.0.0.30/24,gw=10.0.0.1" {
		t.Fatalf("a refused second write: err=%v held=%d cfg=%v", err, held, cfg)
	}

	// The hold on the server is lost while Proxmox removes the card. Another action may have the server by now: this one
	// writes nothing more, and the address stays held for the next detach.
	if _, err := h.publicIPs.col.InsertOne(ctx, PublicIP{ID: "svc/vmbr1/203.0.113.5", ServiceID: "svc", NetworkID: "vmbr1", IP: "203.0.113.5", Prefix: 29, ProjectID: "p1", ServerID: "101", NIC: publicNIC}); err != nil {
		t.Fatal(err)
	}
	cfg["net1"], cfg["ipconfig1"] = "virtio=BC:24:11:00:00:01,bridge=vmbr1", "ip=203.0.113.5/29"
	lost, lose := context.WithCancel(ctx)
	work, blocked = lost, func() { delete(cfg, "net1"); lose() }
	if held, err = detach(); err == nil || held != 2 || after != 0 || cfg["ipconfig1"] == nil {
		t.Fatalf("the hold was lost: err=%v held=%d, %d writes after it, cfg=%v", err, held, after, cfg)
	}
}
