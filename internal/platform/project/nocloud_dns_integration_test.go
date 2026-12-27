//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// The DNS servers in a server's seed are the ones Proxmox's own cloud-init drive would give it: those the clone took
// over from its template, in their order, else the node's. Both for the first boot and when the seed is written again.
// A server whose first NIC has DHCP keeps the node's: the template's must not compete with the lease.
func TestSeedTakesTheTemplatesDNSServers(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("seed"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })

	const (
		static = "ip=10.0.0.5/24,gw=10.0.0.1"
		nic0   = "virtio=BC:24:11:00:00:01,bridge=v1,firewall=1"
		nic1   = "virtio=BC:24:11:00:00:02,bridge=vmbr1,firewall=1"
		public = "ip=192.0.2.5/24,gw=192.0.2.1"
	)
	node := []string{"198.51.100.9", "198.51.100.3"} // neither list is in sorted order
	for _, tt := range []struct {
		name, vmid string
		static     bool
		cfg        pve.VMConfig
		want       []string
	}{
		{"static address, the template sets DNS servers", "101", true,
			pve.VMConfig{"net0": nic0, "ipconfig0": static, "nameserver": "203.0.113.9 203.0.113.3"}, []string{"203.0.113.9", "203.0.113.3"}},
		{"static address, the template's DNS servers with a comma", "104", true,
			pve.VMConfig{"net0": nic0, "ipconfig0": static, "nameserver": "203.0.113.9,203.0.113.3"}, []string{"203.0.113.9", "203.0.113.3"}},
		{"static address, the template sets none", "102", true,
			pve.VMConfig{"net0": nic0, "ipconfig0": static}, node},
		{"DHCP with a public NIC, the template sets DNS servers", "103", false,
			pve.VMConfig{"net0": nic0, "ipconfig0": "ip=dhcp", "net1": nic1, "ipconfig1": public, "nameserver": "203.0.113.9 203.0.113.3"}, node},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var file pve.StorageContent
			tt.cfg["digest"] = "d"
			const uuid = "142a9407-bb39-4159-b3a1-da7c0c01ae38"
			tt.cfg["smbios1"] = "uuid=" + uuid
			reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
				case p == "/nodes/n1/dns":
					reply(w, map[string]any{"dns1": node[0], "dns2": node[1]})
				case p == "/nodes/n1/qemu/"+tt.vmid+"/config" && r.Method == http.MethodGet:
					reply(w, tt.cfg)
				case p == "/nodes/n1/qemu/"+tt.vmid+"/config":
					_ = r.ParseForm()
					for k := range r.PostForm {
						tt.cfg[k] = r.PostForm.Get(k)
					}
					reply(w, "UPID:n1:0:0:0:qmconfig:"+tt.vmid+":t:")
				case p == "/cluster/status":
					reply(w, []map[string]any{{"type": "node", "name": "n1", "local": 1, "online": 1, "ip": "192.0.2.10"}})
				case p == "/nodes/n1/certificates/info":
					if tt.vmid == "102" { // No cleanup authority. Create and rebuild must still work.
						http.Error(w, "denied", http.StatusForbidden)
						return
					}
					reply(w, []map[string]string{{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}})
				case p == "/nodes":
					reply(w, []pve.Node{{Node: "n1", Status: "online"}})
				case p == "/storage/iso":
					reply(w, map[string]any{"type": "dir", "path": "/test"})
				case p == "/storage":
					reply(w, []map[string]any{{"storage": "iso", "type": "dir", "content": "iso"}})
				case p == "/cluster/resources":
					reply(w, []any{})
				case p == "/access/permissions": // no global audit grant during rebuild
					reply(w, map[string]any{})
				case p == "/nodes/n1/storage/iso/upload":
					f, part, err := r.FormFile("filename")
					if err != nil {
						t.Error(err)
						return
					}
					f.Close()
					file = pve.StorageContent{VolID: "iso:iso/" + part.Filename, Size: part.Size, Content: "iso", CTime: 1000}
					reply(w, "UPID:n1:0:0:0:imgcopy::t:")
				case p == "/nodes/n1/storage/iso/content":
					if tt.vmid == "104" { // An unreadable upload must not block attachment.
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					reply(w, []pve.StorageContent{file})
				case strings.HasPrefix(p, "/nodes/n1/tasks/"):
					reply(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
				default:
					t.Errorf("unexpected PVE call %s %s", r.Method, p)
					http.Error(w, "unexpected", http.StatusTeapot)
				}
			}))
			defer srv.Close()
			ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{seeds: NewSeedRepo(db, textcrypt.New("k")), apiBaseURL: "https://portal.example.com"}
			es := &externalservice.ExternalService{ID: "svc", Config: pgdoc.M{"metadata": map[string]any{"isoStorage": "iso"}}}
			proj := &Project{ID: "p1"}
			check := func(when string) {
				t.Helper()
				s, err := h.seeds.ForServer(ctx, "svc", "p1", tt.vmid)
				if err != nil || s == nil {
					t.Fatalf("%s: seed %+v, %v", when, s, err)
				}
				var net struct {
					Config []struct {
						Type    string
						Address []string
					}
				}
				if err := json.Unmarshal([]byte(s.NetworkConfig), &net); err != nil || len(net.Config) == 0 {
					t.Fatalf("%s: network-config %q: %v", when, s.NetworkConfig, err)
				}
				if last := net.Config[len(net.Config)-1]; last.Type != "nameserver" || !slices.Equal(last.Address, tt.want) {
					t.Errorf("%s: DNS servers %v, want %v", when, last.Address, tt.want)
				}
			}

			vmid, _ := strconv.Atoi(tt.vmid)
			if err := h.pveSeedStep(ps, es, proj, pveSeedInput{Name: "web", PasswordHash: "$2a$10$x"}, tt.static, func() {})(ctx, "n1", vmid, uuid); err != nil {
				t.Fatal(err)
			}
			check("create")
			s, err := h.seeds.ForServer(ctx, "svc", "p1", tt.vmid)
			if err != nil || s == nil {
				t.Fatal(err)
			}
			s.InstanceID, s.NetworkConfig = "iid-rebuilt", ""
			if err := h.pveWriteSeed(ctx, ps, es, s, ""); err != nil {
				t.Fatal(err)
			}
			check("rebuild")
			if tt.static {
				artifacts, err := h.seeds.artifacts.ForSeed(ctx, es.ID, s.ID)
				if err != nil || len(artifacts) != 2 {
					t.Fatalf("create and rebuild journals: %d, %v", len(artifacts), err)
				}
				for _, a := range artifacts {
					if (a.ISOSize > 0 && a.ISOCTime == 1000) != (tt.vmid == "101") || a.VMUUID != uuid || (a.Cluster == "") != (tt.vmid == "102") {
						t.Fatalf("wrong seed identity: %+v", a)
					}
				}
			}
		})
	}
}
