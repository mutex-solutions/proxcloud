//go:build integration

package project

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// An attach that ended without a poll does not hold a registered cluster's delete, also when the gateway's token may not
// read the task (an earlier token started it): the portal's token is asked then.
func TestSettleCSITasksAsksThePortalToo(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	st := csigw.NewStore(db)
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutTask(ctx, &csigw.Task{ID: "UPID:pve1:1:", ClusterID: "c1", Kind: "attach", ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	drained := func() error { return st.CheckClusterDrained(ctx, "c1", "p1", "svc", "pc-p1", true) }
	if drained() == nil {
		t.Fatal("an open task does not hold the delete")
	}
	client := func(code int, body string) *pve.Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "t@pve!x", Secret: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	gateway, portal := client(403, `{"data":null}`), client(200, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
	ks := &kamaji.Service{WorkerProxmox: func(context.Context, string) (*pve.Service, error) { return &pve.Service{C: portal}, nil }}
	gw := &CSIGateway{Reg: st, GW: func(context.Context, string) (*pve.Client, error) { return gateway, nil }}
	if err := settleCSI(ctx, ks, cloud.NewRepo(db), gw, cloud.ClusterLifecycle{ClusterID: "c1", ComputeID: "svc"}); err != nil {
		t.Fatal(err)
	}
	if err := drained(); err != nil {
		t.Fatalf("after the task was settled: %v", err)
	}

	// A closed row is looked up before the delete goes on: this gateway's token cannot tell whether its disk is there.
	old := time.Now().UTC().Add(-time.Hour)
	if err := st.InsertVolume(ctx, &csigw.Volume{ID: csigw.VolumeID("svc", "nfs", "vm-9999-pvc-a"), ClusterID: "c1", ProjectID: "p1", ComputeServiceID: "svc",
		Storage: "nfs", Node: "pve1", VolID: "nfs:vm-9999-pvc-a", State: csigw.StateDeleted, CreatedAt: &old, DeletedAt: &old}); err != nil {
		t.Fatal(err)
	}
	if err := settleCSI(ctx, ks, cloud.NewRepo(db), gw, cloud.ClusterLifecycle{ClusterID: "c1", ComputeID: "svc"}); err == nil {
		t.Error("the delete goes on without knowing whether a closed row's disk is there")
	}
}

// Proxmox deletes a disk and answers only after the cluster's delete closed the gateway for it: the sync has closed the
// row by then, so nothing held the delete, and the controller cannot poll the task that comes now. The release asks
// Proxmox about it. It waits while that task runs or cannot be read, and ends once it stopped.
func TestRegisteredReleaseSettlesALateTask(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	st, repo, ips := csigw.NewStore(db), cloud.NewRepo(db), NewPublicIPRepo(db)
	const cluster, disk, upid = "pc-c-12345678", "vm-9999-pvc-33333333-3333-4333-8333-333333333333", "UPID:pve1:1:"
	gone, answer := make(chan struct{}), make(chan struct{})
	var deleted, cloneGone atomic.Bool // the clone: one whose answer was lost, no Machine has it
	var workerLeft atomic.Bool         // a worker that runs on without a Machine
	var task atomic.Value
	task.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := func(s string) { fmt.Fprintf(w, `{"data":%s}`, s) }
		switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
		case r.Method == "DELETE" && strings.Contains(p, "/content/"):
			deleted.Store(true)
			close(gone)
			<-answer
			data(`"` + upid + `"`)
		case strings.Contains(p, "/tasks/") && strings.Contains(p, "qmdestroy"):
			data(`{"status":"stopped","exitstatus":"OK"}`)
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm" && workerLeft.Load():
			data(`[{"type":"qemu","vmid":127,"node":"pve1","name":"` + cluster + `-workers-pve1-x7k2p","pool":"pc-p1","status":"running"}]`)
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm" && !cloneGone.Load():
			data(`[{"type":"qemu","vmid":126,"node":"pve1","name":"` + cluster + `-workers-pve1-lost1","pool":"pc-p1","status":"stopped"}]`)
		case r.Method == "GET" && p == "/nodes/pve1/qemu/126/config":
			data(`{"name":"` + cluster + `-workers-pve1-lost1","tags":"proxcloud;pc-k8s;pc-k8s-1-33","boot":"order=scsi0","scsi0":"local-zfs:vm-126-disk-0,size=20G"}`)
		case r.Method == "DELETE" && p == "/nodes/pve1/qemu/126":
			cloneGone.Store(true)
			data(`"UPID:pve1:0:0:0:qmdestroy:126:u:"`)
		case strings.Contains(p, "/tasks/") && task.Load() == "":
			w.WriteHeader(500)
		case strings.Contains(p, "/tasks/"):
			data(task.Load().(string))
		case p == "/access/permissions":
			data(fmt.Sprintf(`{%q:{"Sys.Audit":1,"VM.Audit":1,"Datastore.Allocate":1}}`, r.URL.Query().Get("path")))
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "storage":
			data(`[{"type":"storage","storage":"local-zfs","node":"pve1","status":"available","shared":0}]`)
		case p == "/cluster/status":
			data(`[{"type":"cluster","name":"c","quorate":1},{"type":"node","name":"pve1","online":1}]`)
		case p == "/nodes":
			data(`[{"node":"pve1","status":"online"}]`)
		case p == "/nodes/pve1/storage":
			data(`[{"storage":"local-zfs","active":1,"shared":0}]`)
		case strings.HasSuffix(p, "/content") && !deleted.Load():
			data(`[{"volid":"local-zfs:` + disk + `","size":1073741824}]`)
		case p == "/pools/pc-p1":
			data(`{"poolid":"pc-p1","members":[]}`)
		case r.Method == "GET": // no VM, no ACL row, no firewall group, no token of the cluster, no disk
			data(`[]`)
		default:
			data(`null`)
		}
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t@pve!x", Secret: "x"}, "svc", "")
	if err != nil {
		t.Fatal(err)
	}
	client := func(context.Context, string) (*pve.Client, error) { return ps.C, nil }

	now := time.Now().UTC().Truncate(time.Second)
	a := cloud.ClusterLifecycle{ClusterID: cluster, ProjectID: "p1", ServiceID: "k8s", ComputeID: "svc", Pool: "pc-p1", Bridge: "v1",
		AddressStamp: now, AcceptedAt: &now, SecretUIDs: map[string]string{kamaji.CSIGatewaySecretName(cluster): "uid"}}
	for i := range kamajiWorkerAddrs + kamajiLBAddrs {
		ip := fmt.Sprintf("192.0.2.%d", i+1)
		a.Addresses = append(a.Addresses, ip)
		if _, err := ips.col.InsertOne(ctx, &PublicIP{ID: "svc/v1/" + ip, ServiceID: "svc", ProjectID: "p1", NetworkID: "v1",
			ServerID: kamajiReservation(cluster), NIC: ReservedNIC, IP: ip, CreatedAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	token, secret, err := st.MintCredential(ctx, csigw.Credential{ID: cluster, ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1",
		Storages: []string{"local-zfs"}, ControllerVMID: 9999})
	if err != nil {
		t.Fatal(err)
	}
	v := &csigw.Volume{ID: csigw.VolumeID("svc", "local-zfs", disk), ClusterID: cluster, ProjectID: "p1", ComputeServiceID: "svc",
		Storage: "local-zfs", Node: "pve1", VolID: "local-zfs:" + disk, SizeBytes: 1 << 30, State: csigw.StateReady, CreatedAt: &now}
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	h := &csigw.Handler{Reg: st, PVE: client, Portal: client, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest("DELETE", "/api2/json/nodes/pve1/storage/local-zfs/content/"+disk, nil)
		r.Header.Set("Authorization", "PVEAPIToken="+token+"="+secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		done <- w
	}()
	select {
	case <-gone:
	case w := <-done:
		t.Fatalf("the delete did not reach Proxmox: %d %s", w.Code, w.Body)
	}

	ks := kamaji.NewWithAPI(nil, kamaji.Config{}, "k8s")
	ks.WorkerProxmox = func(context.Context, string) (*pve.Service, error) { return ps, nil }
	gw := &CSIGateway{Reg: st, GW: client, Portal: client}
	_, syncErr := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: client}).List(ctx)
	settleErr := settleCSI(ctx, ks, repo, gw, a)
	closeErr := st.CloseDrainedCluster(ctx, cluster, "p1", "svc", "pc-p1")
	close(answer)
	if w := <-done; syncErr != nil || settleErr != nil || closeErr != nil || w.Code != 200 {
		t.Fatalf("sync %v, settle %v, close %v, late answer %d %s", syncErr, settleErr, closeErr, w.Code, w.Body)
	}
	if late, err := st.Task(ctx, upid); err != nil || late == nil || late.Done {
		t.Fatalf("late task %+v %v, want an open one", late, err)
	}
	release := registeredInfrastructure(ks, repo, ips, gw, nil)
	workerLeft.Store(true)
	if err := release(ctx, a); err == nil || !strings.Contains(err.Error(), "on node pve1: qm stop 127 && qm destroy 127 --purge") {
		t.Errorf("a worker is left, and the operator reads: %v", err)
	}
	workerLeft.Store(false)
	for _, c := range []struct {
		status string
		ok     bool
	}{{"", false}, {`{"status":"running"}`, false}, {`{"status":"stopped","exitstatus":"OK"}`, true}} {
		task.Store(c.status)
		if err := release(ctx, a); (err == nil) != c.ok {
			t.Errorf("release with the task %q: %v", c.status, err)
		}
	}
	if !cloneGone.Load() {
		t.Error("the release left the lost clone")
	}
}
