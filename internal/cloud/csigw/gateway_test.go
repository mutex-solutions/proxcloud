package csigw

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

// memReg is the registry in memory.
type memReg struct {
	lock  sync.Mutex // Locked
	mu    sync.Mutex
	creds map[string]*Credential
	vols  map[string]*Volume
	tasks map[string]*Task
}

func (m *memReg) Credential(_ context.Context, id string) (*Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.creds[id]; c != nil {
		cp := *c
		return &cp, nil
	}
	return nil, nil
}

func (m *memReg) Seen(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creds[id].LastSeenAt = &at
	return nil
}

func (m *memReg) InsertVolume(_ context.Context, v *Volume) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.vols[v.ID] != nil {
		return ErrExists
	}
	cp := *v
	m.vols[v.ID] = &cp
	return nil
}

func (m *memReg) Volume(_ context.Context, id string) (*Volume, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.vols[id]; v != nil {
		cp := *v
		return &cp, nil
	}
	return nil, nil
}

func (m *memReg) UpdateVolume(_ context.Context, id string, set pgdoc.M) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.vols[id]
	if v == nil {
		return nil
	}
	for k, val := range set {
		switch k {
		case "state":
			v.State = val.(string)
		case "volid":
			v.VolID = val.(string)
		case "sizeBytes":
			v.SizeBytes = val.(int64)
		case "deletedAt":
			t := val.(time.Time)
			v.DeletedAt = &t
		}
	}
	return nil
}

func (m *memReg) MoveVolume(ctx context.Context, id, from, to string) error {
	if v, _ := m.Volume(ctx, id); v == nil || v.State != from {
		return nil
	}
	return m.UpdateVolume(ctx, id, pgdoc.M{"state": to})
}

func (m *memReg) SwapVolume(_ context.Context, was, to *Volume) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !reflect.DeepEqual(m.vols[was.ID], was) {
		return false, nil
	}
	cp := *to
	m.vols[was.ID] = &cp
	return true, nil
}

func (m *memReg) DropVolume(_ context.Context, was *Volume) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !reflect.DeepEqual(m.vols[was.ID], was) {
		return false, nil
	}
	delete(m.vols, was.ID)
	return true, nil
}

func (m *memReg) GrowVolume(_ context.Context, id string, size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.vols[id]; v != nil && v.State != StateDeleted && v.SizeBytes < size {
		v.SizeBytes = size
	}
	return nil
}

func (m *memReg) ClusterVolumes(_ context.Context, cluster, svc, storage string) ([]Volume, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Volume
	for _, v := range m.vols {
		if v.ClusterID == cluster && v.ComputeServiceID == svc && v.Storage == storage && v.State != StateDeleted {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (m *memReg) ProjectBytes(_ context.Context, project, svc string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, v := range m.vols {
		if v.ProjectID == project && v.ComputeServiceID == svc && v.State != StateDeleted {
			n += v.SizeBytes
		}
	}
	return n, nil
}

func (m *memReg) Locked(ctx context.Context, _ string, fn func(context.Context) error) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	return fn(ctx)
}

func (m *memReg) PutTask(_ context.Context, t *Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *t
	m.tasks[t.ID] = &cp
	return nil
}

func (m *memReg) Task(_ context.Context, id string) (*Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.tasks[id]; t != nil {
		cp := *t
		return &cp, nil
	}
	return nil, nil
}

func (m *memReg) FinishTask(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tasks[id]
	if t == nil || t.Done {
		return false, nil
	}
	t.Done = true
	return true, nil
}

// fakePVE answers the calls the gateway forwards and records the mutations.
type fakePVE struct {
	mu      sync.Mutex
	writes  []string // "METHOD path form"
	config  map[string]map[string]any
	content map[string][]map[string]any // storage → entries
	failNew bool
	dropNew bool // create the disk, then lose the answer
	lateNew bool // with dropNew: the disk shows up only when the test adds late to content
	late    []map[string]any
	// onResize runs before a resize is answered, other calls go on meanwhile; a status other than 0 is the answer.
	onResize    func() int
	closedNodes func(context.Context) ([]string, error)
	gone        string // a store that is on no node; removed: Proxmox has it no more
	removed     bool
}

const (
	u1  = "11111111-1111-4111-8111-111111111111" // c1, attached to 101 on scsi1
	u1b = "1111bbbb-1111-4111-8111-111111111111" // c1, not attached
	u2  = "22222222-2222-4222-8222-222222222222" // c2, attached to 102 on scsi1
	u3  = "33333333-3333-4333-8333-333333333333" // nobody's
)

func newFake() *fakePVE {
	return &fakePVE{
		config: map[string]map[string]any{
			"101": {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "scsi1": "local-zfs:vm-9999-pvc-" + u1 + ",backup=0,size=1G,wwn=0x5000000000000001", "tags": "pc-k8s;pc-k8s-c1;proxcloud"},
			"102": {"scsi0": "local-zfs:vm-102-disk-0,size=10G", "scsi1": "local-zfs:vm-9999-pvc-" + u2 + ",size=1G", "tags": "pc-k8s-c2;proxcloud"},
			"103": {"scsi0": "local-zfs:vm-103-disk-0,size=10G"},
			"104": {"scsi0": "local-zfs:vm-104-disk-0,size=10G"},
		},
		content: map[string][]map[string]any{
			"local-zfs": {
				{"volid": "local-zfs:vm-101-disk-0", "size": 10 << 30},
				{"volid": "local-zfs:vm-103-disk-0", "size": 10 << 30},
				{"volid": "local-zfs:vm-9999-pvc-" + u1, "size": 1 << 30},
				{"volid": "local-zfs:vm-9999-pvc-" + u1b, "size": 1 << 30},
				{"volid": "local-zfs:vm-9999-pvc-" + u2, "size": 1 << 30},
			},
		},
	}
}

func (f *fakePVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	p := strings.TrimPrefix(r.URL.Path, "/api2/json")
	seg := strings.Split(strings.Trim(p, "/"), "/")
	data := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+p+" "+r.Form.Encode())
	}
	upid := "UPID:pve1:0000ABCD:00000001:6743A1B2:task:" + seg[len(seg)-1] + ":csi@pve!gateway:"
	switch {
	case p == "/cluster/resources":
		switch r.Form.Get("type") {
		case "node":
			data([]map[string]any{{"type": "node", "node": "pve1", "status": "online"}, {"type": "node", "node": "pve2", "status": "online"}})
		case "storage":
			var out []map[string]any
			for _, n := range []string{"pve1", "pve2"} {
				out = append(out, map[string]any{"type": "storage", "storage": "local-zfs", "node": n, "status": "available", "shared": 0},
					map[string]any{"type": "storage", "storage": "nas", "node": n, "status": "available", "shared": 1},
					map[string]any{"type": "storage", "storage": "other-store", "node": n, "status": "available", "shared": 0})
			}
			data(slices.DeleteFunc(out, func(e map[string]any) bool { return e["storage"] == f.gone }))
		case "vm":
			data([]map[string]any{
				{"type": "qemu", "vmid": 101, "node": "pve1", "pool": "pc-p1", "tags": "pc-k8s;pc-k8s-c1;proxcloud", "template": 0},
				{"type": "qemu", "vmid": 102, "node": "pve1", "pool": "pc-p2", "tags": "pc-k8s-c2;proxcloud", "template": 0},
				{"type": "qemu", "vmid": 103, "node": "pve1", "pool": "pc-p1", "tags": "proxcloud", "template": 0},
				{"type": "qemu", "vmid": 104, "node": "pve2", "pool": "pc-p2", "tags": "pc-k8s-c1", "template": 0},
				{"type": "qemu", "vmid": 105, "node": "pve1", "pool": "pc-p1", "tags": "pc-k8s-c1", "template": 1},
				{"type": "lxc", "vmid": 106, "node": "pve1", "pool": "pc-p1", "tags": "pc-k8s-c1", "template": 0},
			})
		}
	case p == "/access/permissions":
		data(map[string]any{r.Form.Get("path"): map[string]any{"Datastore.Allocate": 1, "Datastore.Audit": 1}})
	case p == "/storage":
		defs := []map[string]any{{"storage": "nas"}, {"storage": "other-store"}}
		if !f.removed {
			defs = append(defs, map[string]any{"storage": "local-zfs"})
		}
		data(defs)
	case p == "/nodes":
		data([]map[string]any{{"node": "pve1", "status": "online"}, {"node": "pve2", "status": "online"}})
	case len(seg) == 3 && seg[2] == "storage":
		data([]map[string]any{{"storage": "local-zfs", "active": 1, "shared": 0}, {"storage": "nas", "active": 1, "shared": 1}})
	case len(seg) == 2 && seg[0] == "storage":
		data(map[string]any{"storage": seg[1], "type": "zfspool"})
	case len(seg) == 5 && seg[4] == "status" && seg[2] == "storage":
		data(map[string]any{"avail": 1 << 40})
	case len(seg) == 5 && seg[4] == "content" && r.Method == http.MethodGet:
		data(f.content[seg[3]])
	case len(seg) == 5 && seg[4] == "content":
		if f.failNew {
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "message": "zfs error"})
			return
		}
		volid := seg[3] + ":" + r.Form.Get("filename")
		if disk := map[string]any{"volid": volid, "size": 1}; f.lateNew {
			f.late = append(f.late, disk)
		} else {
			f.content[seg[3]] = append(f.content[seg[3]], disk)
		}
		if f.dropNew {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		data(volid)
	case len(seg) >= 6 && seg[4] == "content" && r.Method == http.MethodPost:
		// PVE::API2::Storage::Content copy has no permissions key: check_api2_permissions leaves it to root@pam's own login.
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "message": "Permission check failed (user != root@pam)"})
	case len(seg) >= 6 && seg[4] == "content":
		data(upid)
	case len(seg) == 5 && seg[2] == "qemu" && seg[4] == "config":
		cfg := f.config[seg[3]]
		if r.Method == http.MethodPost {
			for k := range r.PostForm {
				cfg[k] = r.PostForm.Get(k)
			}
			data(upid)
			return
		}
		if r.Method == http.MethodPut {
			data(nil)
			return
		}
		data(cfg)
	case len(seg) == 5 && seg[4] == "unlink":
		delete(f.config[seg[3]], r.Form.Get("idlist"))
		data(nil)
	case len(seg) == 5 && seg[4] == "resize":
		if hook := f.onResize; hook != nil {
			f.mu.Unlock()
			code := hook()
			f.mu.Lock()
			if code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		data(upid)
	case len(seg) == 5 && seg[2] == "tasks":
		data(map[string]any{"status": "stopped", "exitstatus": "OK"})
	default:
		w.WriteHeader(501)
	}
}

func (f *fakePVE) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

type rig struct {
	h      *Handler
	reg    *memReg
	pve    *fakePVE
	audits []audit.AuditEvent
}

func newRig(t *testing.T) *rig {
	t.Helper()
	f := newFake()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := func(context.Context, string) (*pve.Client, error) {
		return pve.New(pve.Config{APIURL: srv.URL, TokenID: "csi@pve!gateway", Secret: "x", ClosedNodes: f.closedNodes})
	}
	reg := &memReg{creds: map[string]*Credential{}, vols: map[string]*Volume{}, tasks: map[string]*Task{}}
	reg.creds["c1"] = &Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1",
		Storages: []string{"local-zfs", "nas"}, ControllerVMID: 9999, SecretSHA256: hashSecret("s1")}
	reg.creds["c2"] = &Credential{ID: "c2", ProjectID: "p2", ComputeServiceID: "svc", Pool: "pc-p2",
		Storages: []string{"local-zfs"}, ControllerVMID: 9999, SecretSHA256: hashSecret("s2")}
	now := time.Now()
	reg.creds["gone"] = &Credential{ID: "gone", ComputeServiceID: "svc", Pool: "pc-p1", ControllerVMID: 9999,
		SecretSHA256: hashSecret("s3"), RevokedAt: &now}
	for _, v := range []struct{ cluster, project, uuid string }{{"c1", "p1", u1}, {"c1", "p1", u1b}, {"c2", "p2", u2}} {
		name := "vm-9999-pvc-" + v.uuid
		reg.vols[VolumeID("svc", "local-zfs", name)] = &Volume{ID: VolumeID("svc", "local-zfs", name), ClusterID: v.cluster,
			ProjectID: v.project, ComputeServiceID: "svc", Storage: "local-zfs", Node: "pve1",
			VolID: "local-zfs:" + name, SizeBytes: 1 << 30, State: StateReady}
	}
	reg.tasks["UPID:pve1:c2task:"] = &Task{ID: "UPID:pve1:c2task:", ClusterID: "c2", ExpiresAt: now.Add(time.Hour)}
	reg.tasks["UPID:pve1:old:"] = &Task{ID: "UPID:pve1:old:", ClusterID: "c1", ExpiresAt: now.Add(-time.Minute)}
	r := &rig{reg: reg, pve: f}
	r.h = &Handler{Reg: reg, PVE: client, Portal: client, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Audit: func(ev audit.AuditEvent) { r.audits = append(r.audits, ev) }}
	return r
}

func (r *rig) do(auth, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

const (
	c1 = "PVEAPIToken=csi@proxcloud!c1=s1"
	c2 = "PVEAPIToken=csi@proxcloud!c2=s2"
	j  = "/api2/json"
)

var (
	disk1  = "local-zfs:vm-9999-pvc-" + u1
	disk1b = "local-zfs:vm-9999-pvc-" + u1b
	disk2  = "local-zfs:vm-9999-pvc-" + u2
)

func q(kv ...string) string {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v.Encode()
}

func TestAuthentication(t *testing.T) {
	r := newRig(t)
	for name, auth := range map[string]string{
		"none":          "",
		"bearer":        "Bearer s1",
		"wrong secret":  "PVEAPIToken=csi@proxcloud!c1=s2",
		"other realm":   "PVEAPIToken=csi@pve!c1=s1",
		"unknown":       "PVEAPIToken=csi@proxcloud!c9=s1",
		"revoked":       "PVEAPIToken=csi@proxcloud!gone=s3",
		"no secret":     "PVEAPIToken=csi@proxcloud!c1",
		"bad cluster":   "PVEAPIToken=csi@proxcloud!C1=s1",
		"ticket cookie": "PVEAuthCookie=abc",
	} {
		if rec := r.do(auth, "GET", j+"/cluster/resources?type=node", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, rec.Code)
		}
	}
	if len(r.audits) != 0 {
		t.Errorf("unauthenticated refusals are not audited: %d", len(r.audits))
	}
	// The plugin's client (resty) puts a space after the scheme; PVE takes both forms.
	for _, auth := range []string{c1, "PVEAPIToken csi@proxcloud!c1=s1"} {
		if rec := r.do(auth, "GET", j+"/cluster/resources?type=node", ""); rec.Code != http.StatusOK {
			t.Errorf("%q: %d", auth, rec.Code)
		}
	}
}

// The gateway allows the calls of one driver version, which clusters get from their chart. v0.22.1 makes those of v0.22.0
// (upstream changed the node plugin, and the controller for replicated volumes only, whose /cluster/nextid is refused as
// before). Another version comes with a look at its calls: TestRoutes has the one of v0.23.0 that is refused.
func TestChartDriverIsTheOneTheGatewayServes(t *testing.T) {
	values, err := os.ReadFile("../../../deploy/charts/proxmox-kamaji-cluster/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, string(values), "controller: ghcr.io/sergelogvinov/proxmox-csi-controller:v0.22.1@sha256:")
	mustContain(t, string(values), `chart: proxmox-csi-plugin, version: "0.5.16"}`)
}

// TestRoutes runs every allowed call once and the refusals of each.
func TestRoutes(t *testing.T) {
	cases := []struct {
		name, auth, method, target, body string
		want                             int
		check                            func(t *testing.T, r *rig, body string)
	}{
		// #1
		{name: "nodes", target: j + "/cluster/resources?type=node", want: 200,
			check: func(t *testing.T, r *rig, b string) { mustContain(t, b, `"pve2"`) }},
		{name: "stores filtered", target: j + "/cluster/resources?type=storage", want: 200,
			check: func(t *testing.T, r *rig, b string) { mustContain(t, b, `"nas"`); mustLack(t, b, "other-store") }},
		{name: "workers only", target: j + "/cluster/resources?type=vm", want: 200,
			check: func(t *testing.T, r *rig, b string) {
				mustContain(t, b, `"vmid":101`)
				for _, id := range []string{"102", "103", "104", "105", "106"} {
					mustLack(t, b, `"vmid":`+id)
				}
			}},
		{name: "resources without type", target: j + "/cluster/resources", want: 403},
		{name: "resources of pools", target: j + "/cluster/resources?type=pool", want: 403},
		{name: "resources extra param", target: j + "/cluster/resources?type=vm&full=1", want: 403},
		// #2
		{name: "storage config", target: j + "/storage/local-zfs", want: 200},
		{name: "every storage config, as proxmox-csi v0.23.0 asks", target: j + "/storage", want: 403},
		{name: "storage config of another store", target: j + "/storage/other-store", want: 403},
		// #3
		{name: "storage status", target: j + "/nodes/pve1/storage/local-zfs/status", want: 200},
		{name: "status of another store", target: j + "/nodes/pve1/storage/other-store/status", want: 403},
		{name: "status on a node without the store", target: j + "/nodes/pve9/storage/local-zfs/status", want: 403},
		// #4
		{name: "content filtered", target: j + "/nodes/pve1/storage/local-zfs/content", want: 200,
			check: func(t *testing.T, r *rig, b string) {
				mustContain(t, b, disk1)
				mustContain(t, b, disk1b)
				mustLack(t, b, u2)
				mustLack(t, b, "vm-101-disk-0")
				mustLack(t, b, "vm-103-disk-0")
			}},
		{name: "content with a filter param", target: j + "/nodes/pve1/storage/local-zfs/content?vmid=102", want: 403},
		// #5
		{name: "create", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1048576"), want: 200,
			check: func(t *testing.T, r *rig, b string) {
				v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u3))
				if v == nil || v.State != StateReady || v.ClusterID != "c1" || v.SizeBytes != 1<<30 || v.VolID != "local-zfs:vm-9999-pvc-"+u3 {
					t.Fatalf("row %+v", v)
				}
				if w := r.pve.writes; len(w) != 1 || !strings.Contains(w[0], "filename=vm-9999-pvc-"+u3+"&size=1048576&vmid=9999") {
					t.Fatalf("forwarded %v", w)
				}
			}},
		{name: "create in the body", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content", body: q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1G"), want: 200},
		{name: "create retried after a lost answer", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u1b, "vmid", "9999", "size", "1G"), want: 200,
			check: func(t *testing.T, r *rig, b string) { mustContain(t, b, disk1b); noWrites(t, r) }},
		{name: "create a name another cluster holds", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u2, "vmid", "9999", "size", "1G"), want: 409,
			check: func(t *testing.T, r *rig, b string) { noWrites(t, r) }},
		{name: "create on a worker vmid", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-101-pvc-"+u3, "vmid", "101", "size", "1G"), want: 403},
		{name: "create with a foreign name", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-disk-0", "vmid", "9999", "size", "1G"), want: 403},
		{name: "create with format", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1G", "format", "qcow2"), want: 403},
		{name: "create without size", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999"), want: 403},
		{name: "create with a relative size", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "-1"), want: 403},
		{name: "StorageClass on another store", method: "POST", target: j + "/nodes/pve1/storage/other-store/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1G"), want: 403},
		{name: "replicate StorageClass asks for a vmid", target: j + "/cluster/nextid?vmid=10000", want: 403},
		// #6
		{name: "snapshot copy", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1 + "?" + q("target", "vm-9999-snapshot-"+u3), want: 403,
			check: func(t *testing.T, r *rig, b string) { copyRefused(t, r, b, "vm-9999-snapshot-"+u3) }},
		{name: "copy into a new volume", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1 + "?" + q("target", "vm-9999-pvc-"+u3), want: 403,
			check: func(t *testing.T, r *rig, b string) { copyRefused(t, r, b, "vm-9999-pvc-"+u3) }},
		{name: "copy of another cluster's disk", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u2 + "?" + q("target", "vm-9999-snapshot-"+u3), want: 403},
		{name: "copy to a foreign name", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1 + "?" + q("target", "vm-103-disk-1"), want: 403},
		{name: "copy onto another node's missing store", method: "POST", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1 + "?" + q("target", "vm-9999-pvc-"+u3, "target_node", "pve9"), want: 403},
		{name: "copy from the wrong node", method: "POST", target: j + "/nodes/pve2/storage/local-zfs/content/vm-9999-pvc-" + u1 + "?" + q("target", "vm-9999-pvc-"+u3), want: 403},
		// #7
		{name: "delete", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1b, want: 200,
			check: func(t *testing.T, r *rig, b string) {
				id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1b)
				if v, _ := r.reg.Volume(context.Background(), id); v.State != StateDeleting {
					t.Fatalf("before the task: %s", v.State)
				}
				upid := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b), `{"data":"`), `"}`)
				r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", "")
				if v, _ := r.reg.Volume(context.Background(), id); v.State != StateDeleted || v.DeletedAt == nil {
					t.Fatalf("after the task: %+v", v)
				}
			}},
		{name: "crafted volumeHandle of another cluster", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u2, want: 403},
		{name: "delete a boot disk", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/vm-101-disk-0", want: 403},
		{name: "delete on the wrong node", method: "DELETE", target: j + "/nodes/pve2/storage/local-zfs/content/vm-9999-pvc-" + u1b, want: 403},
		{name: "delete with a long delay", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1b + "?delay=99", want: 403},
		{name: "delete under another vmid directory", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/9998/vm-9999-pvc-" + u1b, want: 403},
		// #8
		{name: "worker config", target: j + "/nodes/pve1/qemu/101/config?current=1", want: 200},
		{name: "forged NodeID: another cluster's worker", target: j + "/nodes/pve1/qemu/102/config", want: 403},
		{name: "server of the same pool", target: j + "/nodes/pve1/qemu/103/config", want: 403},
		{name: "tag outside the pool", target: j + "/nodes/pve2/qemu/104/config", want: 403},
		{name: "template", target: j + "/nodes/pve1/qemu/105/config", want: 403},
		{name: "container", target: j + "/nodes/pve1/qemu/106/config", want: 403},
		{name: "worker on the wrong node", target: j + "/nodes/pve2/qemu/101/config", want: 403},
		{name: "vmid with a leading zero", target: j + "/nodes/pve1/qemu/0101/config", want: 403},
		{name: "config of a snapshot", target: j + "/nodes/pve1/qemu/101/config?snapshot=s", want: 403},
		// #9
		{name: "attach", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b+",backup=0,iothread=1,replicate=0,ssd=1,wwn=0x5000000000000002"), want: 200},
		{name: "rewrite the disk on its slot", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi1", disk1+",backup=0,size=1G,wwn=0x5000000000000001"), want: 200},
		{name: "attach another cluster's disk", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk2), want: 403},
		{name: "attach nobody's disk", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", "local-zfs:vm-103-disk-0"), want: 403},
		{name: "attach to another cluster's worker", method: "POST", target: j + "/nodes/pve1/qemu/102/config?" + q("scsi2", disk1b), want: 403},
		{name: "attach onto a taken slot", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi1", disk1b), want: 403},
		{name: "attach on scsi0", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi0", disk1b), want: 403},
		{name: "attach on scsi30", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi30", disk1b), want: 403},
		{name: "attach on ide", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("ide2", disk1b), want: 403},
		{name: "attach on virtio", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("virtio1", disk1b), want: 403},
		{name: "args", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("args", "-drive file=/dev/sda"), want: 403},
		{name: "hostpci", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("hostpci0", "0000:01:00"), want: 403},
		{name: "two keys", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b, "scsi3", disk1b), want: 403},
		{name: "replicated drive", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b+",replicate=1"), want: 403},
		{name: "drive importing", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b+",import-from=local-zfs:vm-103-disk-0"), want: 403},
		{name: "drive with two files", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b+",file="+disk2), want: 403},
		{name: "drive on another store", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", "other-store:vm-9999-pvc-"+u1b), want: 403},
		// #10
		{name: "revert", method: "PUT", target: j + "/nodes/pve1/qemu/101/config?" + q("revert", "scsi2,scsi3"), want: 200},
		{name: "revert scsi0", method: "PUT", target: j + "/nodes/pve1/qemu/101/config?" + q("revert", "scsi0"), want: 403},
		{name: "revert with a change", method: "PUT", target: j + "/nodes/pve1/qemu/101/config?" + q("revert", "scsi2", "memory", "99999"), want: 403},
		{name: "config change", method: "PUT", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b), want: 403},
		// #11
		{name: "unlink", method: "PUT", target: j + "/nodes/pve1/qemu/101/unlink?idlist=scsi1", want: 200},
		{name: "unlink the boot disk", method: "PUT", target: j + "/nodes/pve1/qemu/101/unlink?idlist=scsi0", want: 403},
		{name: "unlink an empty slot", method: "PUT", target: j + "/nodes/pve1/qemu/101/unlink?idlist=scsi5", want: 403},
		{name: "unlink with force", method: "PUT", target: j + "/nodes/pve1/qemu/101/unlink?idlist=scsi1&force=1", want: 403},
		{name: "unlink two", method: "PUT", target: j + "/nodes/pve1/qemu/101/unlink?idlist=scsi1,scsi0", want: 403},
		{name: "unlink on another cluster's worker", method: "PUT", target: j + "/nodes/pve1/qemu/102/unlink?idlist=scsi1", want: 403},
		// #12
		{name: "resize", method: "PUT", target: j + "/nodes/pve1/qemu/101/resize?" + q("disk", "scsi1", "size", "2048M"), want: 200,
			check: func(t *testing.T, r *rig, b string) {
				upid := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b), `{"data":"`), `"}`)
				r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", "")
				if v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1)); v.SizeBytes != 2<<30 {
					t.Fatalf("size %d", v.SizeBytes)
				}
			}},
		{name: "resize the boot disk", method: "PUT", target: j + "/nodes/pve1/qemu/101/resize?" + q("disk", "scsi0", "size", "20G"), want: 403},
		{name: "resize by a delta", method: "PUT", target: j + "/nodes/pve1/qemu/101/resize?" + q("disk", "scsi1", "size", "+1G"), want: 403},
		{name: "resize on another cluster's worker", method: "PUT", target: j + "/nodes/pve1/qemu/102/resize?" + q("disk", "scsi1", "size", "2G"), want: 403},
		// #13
		{name: "task of another cluster", target: j + "/nodes/pve1/tasks/UPID:pve1:c2task:/status", want: 403},
		{name: "task from elsewhere", target: j + "/nodes/pve1/tasks/UPID:pve1:0000ABCD:00000001:6743A1B2:qmstart:101:root@pam:/status", want: 403},
		{name: "expired task", target: j + "/nodes/pve1/tasks/UPID:pve1:old:/status", want: 403},
		{name: "task log", target: j + "/nodes/pve1/tasks/UPID:pve1:c2task:/log", want: 403},
		// never
		{name: "nextid", target: j + "/cluster/nextid", want: 403},
		{name: "VM create", method: "POST", target: j + "/nodes/pve1/qemu?" + q("vmid", "10000"), want: 403},
		{name: "replication", method: "POST", target: j + "/cluster/replication?" + q("id", "101-0", "target", "pve2", "type", "local"), want: 403},
		{name: "migrate", method: "POST", target: j + "/nodes/pve1/qemu/101/migrate?target=pve2", want: 403},
		{name: "ticket", method: "POST", target: j + "/access/ticket?" + q("username", "root@pam", "password", "x"), want: 403},
		{name: "version", target: j + "/version", want: 403},
		{name: "outside the api", target: "/api2/extjs/cluster/resources?type=vm", want: 403},
		// path tricks
		{name: "encoded slash", target: j + "/nodes/pve1/storage/local-zfs/content/9999%2Fvm-9999-pvc-" + u2, method: "DELETE", want: 403},
		{name: "encoded letter", target: j + "/cluster/resource%73?type=vm", want: 403},
		{name: "double slash", target: j + "/nodes//pve1/qemu/101/config", want: 403},
		{name: "leading double slash", target: "/api2/json//cluster/resources?type=vm", want: 403},
		{name: "case", target: j + "/Cluster/Resources?type=vm", want: 403},
		{name: "trailing slash", target: j + "/cluster/resources/?type=vm", want: 403},
		{name: "trailing segment", target: j + "/nodes/pve1/qemu/101/config/x", want: 403},
		{name: "dot segments", method: "DELETE", target: j + "/nodes/pve1/storage/local-zfs/content/../../../qemu/102", want: 403},
		{name: "dot", target: j + "/nodes/pve1/./qemu/101/config", want: 403},
		{name: "repeated parameter", target: j + "/cluster/resources?type=vm&type=node", want: 403},
		{name: "parameter in query and body", method: "POST", target: j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b), body: q("scsi2", disk2), want: 403},
		{name: "json body", method: "POST", target: j + "/nodes/pve1/qemu/101/config", body: `{"scsi2":"x"}`, want: 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			if tc.method == "" {
				tc.method = "GET"
			}
			if tc.auth == "" {
				tc.auth = c1
			}
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			if tc.body != "" {
				ct := "application/x-www-form-urlencoded"
				if strings.HasPrefix(tc.body, "{") {
					ct = "application/json"
				}
				req.Header.Set("Content-Type", ct)
			}
			req.Header.Set("Authorization", tc.auth)
			rec := httptest.NewRecorder()
			r.h.ServeHTTP(rec, req)
			body, _ := io.ReadAll(rec.Body)
			if rec.Code != tc.want {
				t.Fatalf("%s %s: %d %s, want %d", tc.method, tc.target, rec.Code, body, tc.want)
			}
			if tc.want == 403 || tc.want == 409 {
				noWrites(t, r)
				if len(r.audits) != 1 || r.audits[0].Action != audit.ActionDeny || r.audits[0].ProjectID != "p1" {
					t.Fatalf("audit %+v", r.audits)
				}
			}
			if tc.check != nil {
				tc.check(t, r, string(body))
			}
		})
	}
}

// copyRefused: the answer says what is not offered, and the name keeps no row.
func copyRefused(t *testing.T, r *rig, body, name string) {
	t.Helper()
	mustContain(t, body, "volume clones and snapshots are not available on this platform")
	if v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", name)); v != nil {
		t.Fatalf("row %+v", v)
	}
}

func TestClosedNodeGateway(t *testing.T) {
	r := newRig(t)
	const storage = j + "/nodes/pve1/storage/local-zfs"
	if w := r.do(c1, "GET", storage+"/status", ""); w.Code != 200 {
		t.Fatal("warm storage cache:", w.Code)
	}
	var unavailable error
	r.pve.closedNodes = func(context.Context) ([]string, error) { return []string{"pve1"}, unavailable }
	const resources = j + "/cluster/resources?type="
	for _, typ := range []string{"node", "storage"} {
		w := r.do(c1, "GET", resources+typ, "")
		if w.Code != 200 {
			t.Fatal(typ, w.Code)
		}
		mustContain(t, w.Body.String(), "pve2")
		mustLack(t, w.Body.String(), "pve1")
		mustLack(t, w.Body.String(), "other-store")
	}
	const name = "vm-9999-pvc-" + u3
	create := func(want int) {
		t.Helper()
		w := r.do(c1, "POST", storage+"/content", q("filename", name, "vmid", "9999", "size", "1G"))
		if w.Code != want || r.reg.vols[VolumeID("svc", "local-zfs", name)] != nil {
			t.Fatalf("create: %d, %s; want %d and no row", w.Code, w.Body, want)
		}
		noWrites(t, r)
	}
	create(409)
	// A closed node is still a member: its tasks and the disks of its shared stores are looked up as before.
	if nodeRemoved(t.Context(), "pve1", "svc", []func(context.Context, string) (*pve.Client, error){r.h.PVE}) {
		t.Fatal("a closed node was taken for a removed one")
	}
	r.pve.content["nas"] = []map[string]any{}
	cl, err := r.h.PVE(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, node, err := newCensus(cl).find(t.Context(), &Volume{Node: "pve1", Storage: "nas", VolID: "nas:" + name}); err != nil || node != "" {
		t.Fatalf("absent disk of a closed node: %q, %v", node, err)
	}
	unavailable = context.DeadlineExceeded
	create(502)
	if w := r.do(c1, "GET", resources+"node", ""); w.Code != 502 {
		t.Fatalf("unknown gate: %d", w.Code)
	}
	w := r.do(c1, "GET", resources+"vm", "")
	mustContain(t, w.Body.String(), `"vmid":101`)
	mustLack(t, w.Body.String(), `"vmid":102`)
}

// The plugin deletes a PersistentVolume whose disk is gone only when the look at the store answers 404. A store that was
// removed from Proxmox answers so; one that no node offers for now does not: its disks are still there.
func TestRemovedStoreAnswersNotFound(t *testing.T) {
	for removed, want := range map[bool]int{true: http.StatusNotFound, false: http.StatusForbidden} {
		r := newRig(t)
		r.pve.gone, r.pve.removed = "local-zfs", removed
		for _, call := range []string{"/status", "/content"} {
			if w := r.do(c1, "GET", j+"/nodes/pve1/storage/local-zfs"+call, ""); w.Code != want {
				t.Errorf("removed %v: %s answers %d %s, want %d", removed, call, w.Code, w.Body, want)
			}
		}
		// A store that is not the cluster's tells nothing, whatever became of it.
		if w := r.do(c1, "GET", j+"/nodes/pve1/storage/never-there/status", ""); w.Code != http.StatusForbidden {
			t.Errorf("a store of nobody: %d", w.Code)
		}
		noWrites(t, r)
	}
}

func TestCreateRefusedByPVELeavesNoRow(t *testing.T) {
	r := newRig(t)
	r.pve.failNew = true
	rec := r.do(c1, "POST", j+"/nodes/pve1/storage/local-zfs/content?"+q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1G"), "")
	if rec.Code != 500 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u3)); v != nil {
		t.Fatalf("row left: %+v", v)
	}
}

func TestQuotaRefusesCreate(t *testing.T) {
	r := newRig(t)
	var used int
	r.h.Quota = func(_ context.Context, project, svc string, add int, csiUsed func() (int, error)) error {
		used, _ = csiUsed()
		if project != "p1" || add != 5 {
			t.Errorf("quota asked for %s %d", project, add)
		}
		return conflict("Quota exceeded for diskGb")
	}
	rec := r.do(c1, "POST", j+"/nodes/pve1/storage/local-zfs/content?"+q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "5G"), "")
	if rec.Code != 409 || used != 2 {
		t.Fatalf("%d %s, csi used %d", rec.Code, rec.Body, used)
	}
	noWrites(t, r)
}

func TestTaskResultAppliedOnce(t *testing.T) {
	r := newRig(t)
	rec := r.do(c1, "DELETE", j+"/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-"+u1b, "")
	upid := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rec.Body.String()), `{"data":"`), `"}`)
	r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", "")
	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1b)
	_ = r.reg.UpdateVolume(context.Background(), id, pgdoc.M{"state": StateReady})
	r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", "")
	if v, _ := r.reg.Volume(context.Background(), id); v.State != StateReady {
		t.Fatalf("a second poll applied the result again: %s", v.State)
	}
	if rec := r.do(c2, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", ""); rec.Code != 403 {
		t.Fatalf("another cluster polled it: %d", rec.Code)
	}
}

// Proxmox shows a token its own tasks alone. A task started before the token was replaced is read with the portal's
// token, and its result is applied; where the portal's may not read it either, the 403 stays.
func TestTaskOfTheReplacedToken(t *testing.T) {
	r := newRig(t)
	rec := r.do(c1, "DELETE", j+"/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-"+u1b, "")
	upid := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rec.Body.String()), `{"data":"`), `"}`)
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer refuses.Close()
	forbidden := func(context.Context, string) (*pve.Client, error) {
		return pve.New(pve.Config{APIURL: refuses.URL, TokenID: "csi@pve!gateway-0a1b2c3d", Secret: "x"})
	}
	portal := r.h.Portal
	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1b)
	r.h.PVE, r.h.Portal = forbidden, forbidden
	if rec := r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", ""); rec.Code != 403 {
		t.Fatalf("neither token may read it: %d %s", rec.Code, rec.Body)
	}
	if v, _ := r.reg.Volume(context.Background(), id); v.State != StateDeleting {
		t.Fatalf("applied without an answer: %s", v.State)
	}
	r.h.Portal = portal
	if rec := r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"stopped"`) {
		t.Fatalf("the portal's token may: %d %s", rec.Code, rec.Body)
	}
	if v, _ := r.reg.Volume(context.Background(), id); v != nil && v.State != StateDeleted {
		t.Fatalf("the result was not applied: %s", v.State)
	}
}

func TestSizeAndNames(t *testing.T) {
	for in, want := range map[string]int64{"1048576": 1 << 30, "1024M": 1 << 30, "2G": 2 << 30, "1T": 1 << 40, "4K": 4 << 10} {
		if got, ok := sizeBytes(in); !ok || got != want {
			t.Errorf("%s: %d %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "0", "+1G", "1.5G", "1P", "-1", "1g", "99999999999999999999"} {
		if _, ok := sizeBytes(in); ok {
			t.Errorf("%s accepted", in)
		}
	}
	for disk, want := range map[string]bool{"vm-9999-pvc-x": true, "9999/vm-9999-pvc-x.raw": true, "9998/vm-9999-pvc-x.raw": false, "9999/a/b": false, "9999/": false} {
		if _, ok := baseName(9999, disk); ok != want {
			t.Errorf("%s: %v", disk, ok)
		}
	}
}

// A worker destroyed and its vmid handed to another project's VM stops being the cluster's on the next call: the worker
// list is not cached.
func TestReusedVMIDRefused(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	pool, tags := "pc-p1", "pc-k8s-c1"
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"type": "qemu", "vmid": 101, "node": "pve1", "pool": pool, "tags": tags, "template": 0}}})
	}))
	t.Cleanup(portal.Close)
	r.h.Portal = func(context.Context, string) (*pve.Client, error) {
		return pve.New(pve.Config{APIURL: portal.URL, TokenID: "p@pve!p", Secret: "x"})
	}
	if rec := r.do(c1, "GET", j+"/nodes/pve1/qemu/101/config", ""); rec.Code != 200 {
		t.Fatalf("own worker: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	pool, tags = "pc-p2", "pc-k8s-c2"
	mu.Unlock()
	if rec := r.do(c1, "GET", j+"/nodes/pve1/qemu/101/config", ""); rec.Code != 403 {
		t.Errorf("read another project's VM config under a reused vmid: %d", rec.Code)
	}
	if rec := r.do(c1, "POST", j+"/nodes/pve1/qemu/101/config?"+q("scsi2", disk1b+",backup=0"), ""); rec.Code != 403 {
		t.Errorf("attached to another project's VM under a reused vmid: %d", rec.Code)
	}
	noWrites(t, r)
}

// The vmid changes hands between the worker list and the config read: the tag on the config itself refuses it.
func TestConfigTagRechecked(t *testing.T) {
	r := newRig(t)
	r.pve.config["101"]["tags"] = "pc-k8s-c2;proxcloud"
	for _, c := range []struct{ m, target string }{
		{"GET", j + "/nodes/pve1/qemu/101/config?current=1"},
		{"POST", j + "/nodes/pve1/qemu/101/config?" + q("scsi2", disk1b)},
		{"PUT", j + "/nodes/pve1/qemu/101/unlink?idlist=scsi1"},
		{"PUT", j + "/nodes/pve1/qemu/101/resize?" + q("disk", "scsi1", "size", "2G")},
	} {
		if rec := r.do(c1, c.m, c.target, ""); rec.Code != 403 {
			t.Errorf("%s %s: %d", c.m, c.target, rec.Code)
		}
	}
	noWrites(t, r)
}

// The row takes a resize's size when PVE accepts the call, so skipping the task poll does not leave quota counting the
// old size.
func TestResizeCountsAtOnce(t *testing.T) {
	r := newRig(t)
	const limit = 10
	r.h.Quota = func(_ context.Context, _, _ string, add int, used func() (int, error)) error {
		n, _ := used()
		if n+add > limit {
			return conflict("Quota exceeded for diskGb")
		}
		return nil
	}
	r.pve.config["101"]["scsi2"] = disk1b + ",size=1G"
	if rec := r.do(c1, "PUT", j+"/nodes/pve1/qemu/101/resize", q("disk", "scsi1", "size", "6G")); rec.Code != 200 {
		t.Fatalf("first resize: %d %s", rec.Code, rec.Body)
	}
	if v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1)); v.SizeBytes != 6<<30 {
		t.Fatalf("row size before any poll: %d", v.SizeBytes)
	}
	if rec := r.do(c1, "PUT", j+"/nodes/pve1/qemu/101/resize", q("disk", "scsi2", "size", "9G")); rec.Code != 409 {
		t.Errorf("second resize to 15 GiB total under a 10 GiB quota: %d", rec.Code)
	}
}

// A resize leaves on the row when it was let through, and its target on the task. One that Proxmox refuses gives the size
// back, but not the size of a later resize, also of one to the same size.
func TestRefusedResizeKeepsALaterOne(t *testing.T) {
	r := newRig(t)
	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1)
	resize := func(size string, want int) {
		t.Helper()
		if rec := r.do(c1, "PUT", j+"/nodes/pve1/qemu/101/resize", q("disk", "scsi1", "size", size)); rec.Code != want {
			t.Fatalf("resize to %s: %d %s", size, rec.Code, rec.Body)
		}
	}
	size := func(want int64) {
		t.Helper()
		if v, _ := r.reg.Volume(context.Background(), id); v.SizeBytes != want<<30 {
			t.Errorf("row holds %d bytes, want %d GiB", v.SizeBytes, want)
		}
	}
	r.pve.onResize = func() int { return 500 }
	resize("3G", 500)
	size(1)
	var later time.Time
	r.pve.onResize = func() int { // the second resize passes while the first is on its way
		later = time.Now().UTC()
		r.reg.mu.Lock()
		defer r.reg.mu.Unlock()
		r.reg.vols[id].ResizingAt = &later
		return 500
	}
	resize("3G", 500)
	size(3)
	resize("3G", 500) // and the same with a row that has the size already
	if v, _ := r.reg.Volume(context.Background(), id); v.SizeBytes != 3<<30 || !v.ResizingAt.Equal(later) {
		t.Errorf("row holds %d bytes since %v, want the later resize of %v", v.SizeBytes, v.ResizingAt, later)
	}
	r.pve.onResize = nil
	resize("4G", 200)
	size(4)
	var target int64
	for _, task := range r.reg.tasks {
		if task.Kind == "resize" {
			target = task.SizeBytes
		}
	}
	if v, _ := r.reg.Volume(context.Background(), id); v.ResizingAt == nil || target != 4<<30 {
		t.Errorf("resizing since %v, the task's target %d", v.ResizingAt, target)
	}
}

// A resize that gets no clear answer may still grow the disk: its size stays on the row, for the sync to settle. One that
// Proxmox refuses gives back the row as it was before, also when it asked for the size the row had already.
func TestResizeWithoutAnAnswerKeepsItsSize(t *testing.T) {
	r := newRig(t)
	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1)
	for _, c := range []struct {
		size         string
		answer, want int
		gib          int64
	}{{"5G", 504, 504, 5}, {"5G", 500, 500, 5}, {"6G", 500, 500, 5}, {"6G", 595, 595, 6}, {"7G", 403, 403, 6}} {
		before, _ := r.reg.Volume(context.Background(), id)
		r.pve.onResize = func() int { return c.answer }
		rec := r.do(c1, "PUT", j+"/nodes/pve1/qemu/101/resize", q("disk", "scsi1", "size", c.size))
		v, _ := r.reg.Volume(context.Background(), id)
		if rec.Code != c.want || v.SizeBytes != c.gib<<30 || v.ResizingAt == nil {
			t.Errorf("%s answered %d: %d, row %d bytes since %v, want %d GiB", c.size, c.answer, rec.Code, v.SizeBytes, v.ResizingAt, c.gib)
		}
		if kept := reflect.DeepEqual(before, v); kept != (v.SizeBytes == before.SizeBytes) {
			t.Errorf("%s answered %d: the row was %+v and is %+v", c.size, c.answer, before, v)
		}
	}
}

// While a resize to 5 GiB is on its way, one to 3 GiB of the same disk is refused and never reaches Proxmox. It would run
// without a reservation once the first one is refused and gives its size back.
func TestSmallerResizeDuringALargerOne(t *testing.T) {
	r := newRig(t)
	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1)
	resize := func(size string) int {
		return r.do(c1, "PUT", j+"/nodes/pve1/qemu/101/resize", q("disk", "scsi1", "size", size)).Code
	}
	calls, second, tasks := 0, 0, len(r.reg.tasks)
	r.pve.onResize = func() int {
		if calls++; calls > 1 {
			return 0
		}
		second = resize("3G")
		return 500
	}
	if code := resize("5G"); code != 500 || second != 409 || calls != 1 {
		t.Errorf("resize to 5 GiB: %d, to 3 GiB meanwhile: %d, %d calls to Proxmox", code, second, calls)
	}
	if v, _ := r.reg.Volume(context.Background(), id); v.SizeBytes != 1<<30 || len(r.reg.tasks) != tasks {
		t.Errorf("row holds %d bytes, tasks %v", v.SizeBytes, r.reg.tasks)
	}
	r.pve.onResize = nil
	if code := resize("3G"); code != 200 {
		t.Errorf("the next resize to 3 GiB: %d", code)
	}
}

// A disk PVE has under a name with no row (one from before the gateway) is never taken over by a create.
func TestRowlessDiskNameRefused(t *testing.T) {
	legacy := "vm-9999-pvc-" + u3
	r := newRig(t)
	r.pve.content["local-zfs"] = append(r.pve.content["local-zfs"], map[string]any{"volid": "local-zfs:" + legacy})
	if rec := r.do(c1, "POST", j+"/nodes/pve1/storage/local-zfs/content?"+q("filename", legacy, "vmid", "9999", "size", "1G"), ""); rec.Code != 409 {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	noWrites(t, r)
	if v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", legacy)); v != nil {
		t.Errorf("row %+v", v)
	}
}

// A create whose answer is lost but whose disk PVE made keeps its row, ready, and the plugin's retry gets the disk.
func TestCreateLostAnswerKeepsRow(t *testing.T) {
	r := newRig(t)
	r.pve.dropNew = true
	target := j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", "vm-9999-pvc-"+u3, "vmid", "9999", "size", "1G")
	if rec := r.do(c1, "POST", target, ""); rec.Code != 502 {
		t.Fatalf("lost answer: %d %s", rec.Code, rec.Body)
	}
	v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u3))
	if v == nil || v.State != StateReady || v.ClusterID != "c1" {
		t.Fatalf("row %+v", v)
	}
	r.pve.dropNew = false
	if rec := r.do(c1, "POST", target, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "vm-9999-pvc-"+u3) {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	if n := r.pve.writeCount(); n != 1 {
		t.Fatalf("PVE asked to create %d times", n)
	}
}

// The answer of a create is lost and the disk is not on the store yet when the gateway looks: the row stays, so the disk
// that shows up later has an owner. A create that Proxmox refused leaves no row, and the name is free again.
func TestCreateUnansweredKeepsItsRow(t *testing.T) {
	r := newRig(t)
	name := "vm-9999-pvc-" + u3
	target := j + "/nodes/pve1/storage/local-zfs/content?" + q("filename", name, "vmid", "9999", "size", "1G")
	row := func() *Volume {
		v, _ := r.reg.Volume(context.Background(), VolumeID("svc", "local-zfs", name))
		return v
	}
	r.pve.failNew = true
	if rec := r.do(c1, "POST", target, ""); rec.Code < 400 || row() != nil {
		t.Fatalf("refused create: %d, row %+v", rec.Code, row())
	}
	r.pve.failNew, r.pve.dropNew, r.pve.lateNew = false, true, true
	if rec := r.do(c1, "POST", target, ""); rec.Code != 502 {
		t.Fatalf("lost answer: %d %s", rec.Code, rec.Body)
	}
	if v := row(); v == nil || v.State != StateCreating || v.ClusterID != "c1" {
		t.Fatalf("row %+v, want creating", v)
	}
	n := r.pve.writeCount()
	r.pve.content["local-zfs"] = append(r.pve.content["local-zfs"], r.pve.late...)
	if rec := r.do(c1, "POST", target, ""); rec.Code != 409 || !strings.Contains(rec.Body.String(), "is creating") || r.pve.writeCount() != n {
		t.Fatalf("retry before the reconciler: %d %s, %d writes", rec.Code, rec.Body, r.pve.writeCount()-n)
	}
}

func TestRefused(t *testing.T) {
	for status, want := range map[int]bool{400: true, 403: true, 500: true, 502: false, 503: false, 504: false, 595: false, 596: false} {
		if got := refused(fmt.Errorf("x: %w", &pve.APIError{Status: status})); got != want {
			t.Errorf("%d: %v", status, got)
		}
	}
	if !refused(&net.OpError{Op: "dial", Err: io.EOF}) || refused(&net.OpError{Op: "read", Err: io.EOF}) || refused(context.DeadlineExceeded) {
		t.Error("only a request that never left counts as not created")
	}
}

// A polled attach is done like any other task, and a failed delete polled late does not reopen a row that a later delete
// closed.
func TestEveryStoppedTaskIsFinished(t *testing.T) {
	r := newRig(t)
	poll := func(upid string) {
		t.Helper()
		if rec := r.do(c1, "GET", j+"/nodes/pve1/tasks/"+upid+"/status", ""); rec.Code != 200 {
			t.Fatalf("poll: %d %s", rec.Code, rec.Body)
		}
		if task, _ := r.reg.Task(context.Background(), upid); !task.Done {
			t.Errorf("%s task is not done after its poll said stopped", task.Kind)
		}
	}
	rec := r.do(c1, "POST", j+"/nodes/pve1/qemu/101/config", q("scsi2", disk1b))
	var out struct{ Data string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || out.Data == "" {
		t.Fatalf("attach: %d %s %v", rec.Code, rec.Body, err)
	}
	poll(out.Data)

	id := VolumeID("svc", "local-zfs", "vm-9999-pvc-"+u1b)
	r.reg.vols[id].State = StateDeleted
	r.reg.tasks["UPID:pve1:first:"] = &Task{ID: "UPID:pve1:first:", ClusterID: "c1", Kind: "delete", VolumeID: id, ExpiresAt: time.Now().Add(time.Hour)}
	if err := r.h.finish(context.Background(), r.reg.tasks["UPID:pve1:first:"], false); err != nil || r.reg.vols[id].State != StateDeleted {
		t.Errorf("an old failed delete reopened the row: %s %v", r.reg.vols[id].State, err)
	}
}

// Requests dressed up to reach a disk, VM or parameter the cluster does not own; none may write to PVE.
func TestTricksRefused(t *testing.T) {
	n2 := "vm-9999-pvc-" + u2
	for _, c := range []struct{ m, path, body string }{
		{"DELETE", j + "/nodes/pve1/storage/local-zfs/content/9999/" + n2, ""},
		{"DELETE", j + "/nodes/pve1/storage/local-zfs/content/" + n2 + ".raw", ""},
		{"DELETE", j + "/nodes/pve1/storage/local-zfs/content/local-zfs:" + n2, ""},
		{"DELETE", j + "/nodes/pve1/storage/nas/content/" + n2, ""},
		{"DELETE", j + "/nodes/pve1/storage/local-zfs/content/" + n2 + "?delay=5&delay=5", ""},
		{"DELETE", j + "/nodes/pve1/storage/local-zfs/content/%76m-9999-pvc-" + u2, ""},
		{"POST", j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1, q("target", "9999/../"+n2)},
		{"POST", j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1, q("target", n2)},
		{"POST", j + "/nodes/pve1/storage/local-zfs/content/vm-9999-pvc-" + u1, q("target", "local-zfs:vm-9999-pvc-"+u3)},
		{"POST", j + "/nodes/pve1/qemu/101/config", q("scsi2", "file="+disk2)},
		{"POST", j + "/nodes/pve1/qemu/101/config", q("scsi2", disk1b+",volume="+disk2)},
		{"POST", j + "/nodes/pve1/qemu/101/config", q("scsi2", "cache=none,"+disk2)},
		{"POST", j + "/nodes/pve1/qemu/101/config?scsi2=" + disk1b, q("scsi3", disk1b)},
		{"PUT", j + "/nodes/pve1/qemu/101/unlink", q("idlist", "scsi0")},
		{"PUT", j + "/nodes/pve1/qemu/101/unlink", q("idlist", "scsi1", "force", "1")},
		{"PUT", j + "/nodes/pve1/qemu/101/config", q("revert", "scsi1", "delete", "scsi0")},
		{"GET", j + "/nodes/pve1/qemu/102/config", ""},
		{"GET", j + "/nodes/pve2/qemu/104/config", ""},
		{"HEAD", j + "/cluster/resources?type=vm", ""},
		{"GET", j + "/nodes/pve1/storage/local-zfs/content?vmid=102", ""},
	} {
		r := newRig(t)
		rec := r.do(c1, c.m, c.path, c.body)
		if rec.Code < 400 || rec.Code >= 500 || r.pve.writeCount() != 0 {
			t.Errorf("%s %s %s: %d writes=%d %s", c.m, c.path, c.body, rec.Code, r.pve.writeCount(), rec.Body)
		}
	}
}

func mustContain(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("missing %q in %s", sub, s)
	}
}

func mustLack(t *testing.T, s, sub string) {
	t.Helper()
	if strings.Contains(s, sub) {
		t.Fatalf("%q leaked in %s", sub, s)
	}
}

func noWrites(t *testing.T, r *rig) {
	t.Helper()
	if n := r.pve.writeCount(); n != 0 {
		t.Fatalf("PVE got %d writes: %v", n, r.pve.writes)
	}
}

// A token that may not see the clusters' disks gets a short list from PVE, not an error. Nothing may take the disks it
// does not see for gone: the list is an error, and so is the release that would close their rows.
func TestListDisksNeedsTheRightToSeeThem(t *testing.T) {
	privs := `"Datastore.Audit":1`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access/permissions") {
			_, _ = io.WriteString(w, `{"data":{"/storage/local-zfs":{`+privs+`}}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/nodes/pve1/storage") {
			_, _ = io.WriteString(w, `{"data":[{"storage":"local-zfs","active":1,"shared":0}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()
	cl, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "csi@pve!gateway", Secret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if got := listDisks(context.Background(), cl, "pve1", "local-zfs"); got.err == nil || !strings.Contains(got.err.Error(), "lacks Datastore.Allocate on /storage/local-zfs") {
		t.Fatalf("a token without the right: %+v", got)
	}
	v := &Volume{VolID: "local-zfs:vm-9999-pvc-" + u1, Storage: "local-zfs", Node: "pve1"}
	if _, _, err := newCensus(cl).find(context.Background(), v); err == nil {
		t.Fatal("the delete took a hidden disk for gone")
	}
	privs = `"Datastore.Allocate":1`
	if got := listDisks(context.Background(), cl, "pve1", "local-zfs"); got.err != nil {
		t.Fatal(got.err)
	}
}

// An authenticated call records when the controller was last seen, at most once a minute; a refused one records nothing.
func TestGatewayRecordsTheLastCall(t *testing.T) {
	r := newRig(t)
	r.do("PVEAPIToken=csi@proxcloud!c1=wrong", "GET", j+"/cluster/resources?type=node", "")
	if r.reg.creds["c1"].LastSeenAt != nil {
		t.Fatal("a refused credential counts as a call")
	}
	r.do(c1, "GET", j+"/cluster/resources?type=node", "")
	first := r.reg.creds["c1"].LastSeenAt
	if first == nil {
		t.Fatal("no last call")
	}
	r.do(c1, "GET", j+"/cluster/resources?type=node", "")
	if r.reg.creds["c1"].LastSeenAt != first {
		t.Fatal("written again within a minute")
	}
}

// A refused value reaches the log and the audit event cut, however long the caller made it.
func TestRefusalIsCut(t *testing.T) {
	r := newRig(t)
	var log strings.Builder
	r.h.Log = slog.New(slog.NewTextHandler(&log, nil))
	long := strings.Repeat("A", 60<<10)
	for _, target := range []string{"/nodes/pve1/qemu/101/resize?disk=scsi1&size=" + long, "/nodes/" + long} {
		r.audits = nil
		log.Reset()
		if rec := r.do(c1, "PUT", j+target, ""); rec.Code != http.StatusForbidden {
			t.Fatalf("answer %d %.200s", rec.Code, rec.Body)
		}
		if len(r.audits) != 1 {
			t.Fatalf("%d audit events", len(r.audits))
		}
		path, _ := r.audits[0].ResourceMetadata["path"].(string)
		if msg := r.audits[0].ErrorMessage; msg == "" || len(msg) > 512 || path == "" || len(path) > 512 || log.Len() > 2048 {
			t.Errorf("message %d bytes, path %d, log %d", len(msg), len(path), log.Len())
		}
	}
	if n := NewServer("", nil).MaxHeaderBytes; n != 64<<10 {
		t.Errorf("header limit %d", n)
	}
}

// A controller that is refused again and again leaves a bounded number of events, and the next minute says how many were
// left out. Another cluster's refusals are recorded all the same.
func TestRepeatedRefusalsAreBounded(t *testing.T) {
	r := newRig(t)
	for range 100 {
		if rec := r.do(c1, "GET", j+"/cluster/nextid", ""); rec.Code != http.StatusForbidden {
			t.Fatalf("answer %d", rec.Code)
		}
	}
	if len(r.audits) != refusalsAMinute {
		t.Fatalf("%d audit events, want %d", len(r.audits), refusalsAMinute)
	}
	if record, _ := r.h.recordRefusal("c2"); !record {
		t.Error("another cluster's refusal is left out")
	}
	r.h.refusals["c1"].start = time.Now().Add(-time.Minute)
	r.do(c1, "GET", j+"/cluster/nextid", "")
	if n := len(r.audits); n != refusalsAMinute+1 || r.audits[n-1].ResourceMetadata["leftOut"] != 100-refusalsAMinute {
		t.Errorf("%d audit events, the last %v", n, r.audits[n-1].ResourceMetadata)
	}
}
