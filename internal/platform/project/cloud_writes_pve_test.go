package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestPVEPlacementPerNodeCopies(t *testing.T) {
	caps := map[string]pve.StorageCapability{"local-zfs": {Storage: "local-zfs", Nodes: map[string]pve.StorageNodeState{
		"pve1": {Active: true, Total: 100 << 30, Avail: 90 << 30},
		"pve2": {Active: true, Total: 100 << 30, Avail: 90 << 30},
		"pve3": {Active: true, Total: 100 << 30, Avail: 90 << 30},
	}}}
	profiles := map[string]externalservice.PVEStorageProfile{"std": {Slug: "std", Storages: map[string]string{"*": "local-zfs"}}}
	tpl := &externalservice.PVETemplate{Slug: "debian-13", VMID: 9001, Node: "pve1", Copies: map[string]int{"pve1": 9001, "pve2": 9002}}
	pl, herr := pvePlacement(tpl, false, "std", profiles, caps)
	if herr != nil {
		t.Fatal(herr)
	}
	if !pl.allowed["pve1"] || !pl.allowed["pve2"] || pl.allowed["pve3"] {
		t.Fatalf("allowed = %v, want the two nodes with a copy", pl.allowed)
	}
	if tpl.OnNode("pve2") != 9002 || tpl.OnNode("pve3") != 0 {
		t.Fatalf("OnNode: pve2=%d pve3=%d", tpl.OnNode("pve2"), tpl.OnNode("pve3"))
	}
}

func TestPVEPlacement(t *testing.T) {
	const g = int64(1) << 30
	roomy := pve.StorageNodeState{Active: true, Total: 1000 * g, Avail: 900 * g}
	full := pve.StorageNodeState{Active: true, Total: 1000 * g, Avail: 10 * g}
	caps := map[string]pve.StorageCapability{
		"local-zfs":     {Nodes: map[string]pve.StorageNodeState{"pve1": full, "pve2": roomy, "pve3": {Total: 1000 * g}}},
		"nas-templates": {Shared: true, Nodes: map[string]pve.StorageNodeState{"pve1": roomy, "pve2": roomy, "pve3": roomy}},
		"ceph":          {Shared: true, Nodes: map[string]pve.StorageNodeState{"pve1": full, "pve2": roomy, "pve3": roomy}},
	}
	nodes := []pve.Node{
		{Node: "pve1", Status: "online", MaxCPU: 16, MaxMem: 128 << 30},
		{Node: "pve2", Status: "online", MaxCPU: 16, MaxMem: 64 << 30},
		{Node: "pve3", Status: "online", MaxCPU: 16, MaxMem: 32 << 30},
	}
	profiles := map[string]externalservice.PVEStorageProfile{
		"std":   {Slug: "std", Storages: map[string]string{"*": "local-zfs"}},
		"ceph":  {Slug: "ceph", Storages: map[string]string{"*": "ceph"}},
		"ghost": {Slug: "ghost", Storages: map[string]string{"*": "gone"}},
		"capacity": {Slug: "capacity", Label: "Capacity HDD (NFS)", Class: pve.ClassCapacity,
			Storages: map[string]string{"*": "nas-templates"}},
		"noboot": {Slug: "noboot", NoBootDisk: true, Storages: map[string]string{"*": "local-zfs"}},
	}
	sharedCfg := pve.VMConfig{"scsi0": "nas-templates:9000/base-9000-disk-0.raw,size=10G", "ide2": "nas-templates:9000/vm-9000-cloudinit.qcow2,media=cdrom"}
	localCfg := pve.VMConfig{"scsi0": "local-zfs:base-9000-disk-0,size=10G"}
	tests := []struct {
		name     string
		tplNode  string
		cfg      pve.VMConfig
		profile  string
		wantNode string // "" = no node fits
		wantErr  string // placement 409 substring
	}{
		{"shared template + shared profile: full pool on pve1 skipped", "pve1", sharedCfg, "ceph", "pve2", ""},
		// PVE refuses a cross-node clone onto non-shared storage ("can't clone to non-shared storage").
		{"shared template + local profile: pinned to the template node", "pve2", sharedCfg, "std", "pve2", ""},
		{"shared template + local profile, full pool on its node: no capacity", "pve1", sharedCfg, "std", "", ""},
		{"shared template, no profile: any node", "pve3", sharedCfg, "", "pve1", ""},
		{"local template pins to its node", "pve2", localCfg, "std", "pve2", ""},
		{"local template + shared profile: still its node", "pve3", localCfg, "ceph", "pve3", ""},
		{"local template on a node with a full pool: no capacity", "pve1", localCfg, "std", "", ""},
		{"local template, no profile: its node only", "pve3", localCfg, "", "pve3", ""},
		{"local template where the profile is inactive: clean 409", "pve3", localCfg, "std", "", "can only be cloned on node pve3"},
		{"profile active nowhere", "pve1", sharedCfg, "ghost", "", "no active storage on any node"},
		{"capacity profile holds no boot disk", "pve1", sharedCfg, "capacity", "", `"capacity" (Capacity HDD (NFS)) is HDD capacity storage and cannot hold a boot disk`},
		{"profile downgraded bootDisk:false", "pve1", sharedCfg, "noboot", "", `"noboot" (noboot) does not allow boot disks`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tpl := &externalservice.PVETemplate{Slug: "u24", Name: "Ubuntu 24.04", VMID: 9000, Node: tt.tplNode}
			pl, herr := pvePlacement(tpl, pve.TemplateShared(tt.cfg, caps), tt.profile, profiles, caps)
			if tt.wantErr != "" {
				if herr == nil || herr.Status != http.StatusConflict || !strings.Contains(herr.Error(), tt.wantErr) {
					t.Fatalf("herr = %v, want 409 containing %q", herr, tt.wantErr)
				}
				return
			}
			if herr != nil {
				t.Fatalf("unexpected placement error %v", herr)
			}
			got, err := pve.PickNode(nodes, nil, pve.SchedReq{
				VCPUs: 2, RAMMb: 2048, AllowedNodes: pl.allowed,
				Storage: pl.storage, DiskBytes: 20 * g, HeadroomPct: 10,
			})
			if tt.wantNode == "" {
				if err == nil {
					t.Fatalf("picked %q, want no capacity", got)
				}
				return
			}
			if err != nil || got != tt.wantNode {
				t.Fatalf("picked %q err %v, want %q", got, err, tt.wantNode)
			}
			if tt.profile == "" && pl.storage != nil {
				t.Fatalf("no profile must not filter on storage, got %v", pl.storage)
			}
		})
	}
}

func TestVMNameErr(t *testing.T) {
	if herr := vmNameErr("web-1.example.org"); herr != nil {
		t.Fatal(herr)
	}
	if herr := vmNameErr("rebuild-123"); herr != nil {
		t.Fatal(herr)
	}
	// The last three would put the VM where the stale build sweep destroys it (a server, or an image while it is made).
	for _, name := range []string{"", "my server", "my_server", "-web", "pc-build-1764554400-0123456789ab", "pc-img-build-web", "pc-img-build-rebuild-1764554400-101", "rebuild-1764554400-web"} {
		if herr := vmNameErr(name); herr == nil || herr.Status != http.StatusBadRequest {
			t.Errorf("%q: %v", name, herr)
		}
	}
}

// A sizeGiB of 0 or below was sent, so "is required" alone misled: the answer says what it has to be.
func TestPVECreateVolumeSaysWhatSizeGiBHasToBe(t *testing.T) {
	for _, data := range []map[string]any{{"sizeGiB": float64(0)}, {"sizeGiB": float64(-1)}, {}} {
		w := httptest.NewRecorder()
		(&Handler{}).pveCreateVolume(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, &Project{ID: "p1"}, &externalservice.ExternalService{ID: "svc"}, data)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "sizeGiB is required: a whole number of at least 1") {
			t.Errorf("%v: %d %s", data, w.Code, w.Body.String())
		}
	}
}

func TestPVEVolumePostWriteRefreshReportsUnreadableInventory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected provider write: %s %s", r.Method, r.URL.Path)
		}
		http.Error(w, "inventory read failed", http.StatusBadGateway)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "test", Secret: "test"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	// No row store: a failed inventory read must never reach a row write.
	h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
	h.pveSyncVolumes(context.Background(), &externalservice.ExternalService{ID: "svc"}, &Project{ID: "p1"})
	for _, want := range []string{"read inventory for post-write refresh", "service=svc", "project=p1", "502"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("post-write refresh log did not include %q: %s", want, logs.String())
		}
	}
}

func TestPVEVolumeErr(t *testing.T) {
	if he := pveVolumeErr(&pve.ConflictError{Msg: "Detach the volume before deleting it"}); he.Status != http.StatusConflict || he.Msg != "Detach the volume before deleting it" {
		t.Fatalf("conflict mapped to %d %q", he.Status, he.Msg)
	}
	if he := pveVolumeErr(&pve.NotFoundError{Msg: "Server web has no snapshot named s1"}); he.Status != http.StatusNotFound || he.Msg != "Server web has no snapshot named s1" {
		t.Fatalf("a missing snapshot must be 404 with its message, got %d %q", he.Status, he.Msg)
	}
	if he := pveVolumeErr(errors.New("pve: task failed")); he.Status != http.StatusBadGateway {
		t.Fatalf("PVE failure mapped to %d", he.Status)
	}
	// Attaching to another project's server: a refusal, not a failing backend.
	if he := pveVolumeErr(fmt.Errorf("%w: vm 100 is not in project pool pc-x", pve.ErrNotInProject)); he.Status != http.StatusNotFound {
		t.Fatalf("foreign server mapped to %d %q", he.Status, he.Msg)
	}
	// A server whose create has not finished, as a delete wraps it: it will exist, so the caller is told to retry.
	building := fmt.Errorf("disable protection: %w", fmt.Errorf("%w (vm 100)", pve.ErrBuilding))
	if he := pveVolumeErr(building); he.Status != http.StatusConflict || he.Msg != "The server is still being created. Try again in a moment" {
		t.Fatalf("server still being built mapped to %d %q", he.Status, he.Msg)
	}
}

// Two refusals that name what was wrong. A server id the tenant sent is in the message of ErrNotInProject: one that reads
// like a Proxmox lock message is still the missing server, not a busy one. A rollback or a delete without a snapshot
// name is refused before Proxmox is asked.
func TestRefusalsNameWhatWasSent(t *testing.T) {
	for _, id := range []string{"VM is locked", "can't lock file"} {
		_, err := (&pve.Service{}).ResolveVM(context.Background(), "p1", id)
		if he := pveVolumeErr(err); he.Status != http.StatusNotFound || he.Msg != "Server not found" {
			t.Errorf("server id %q: %d %q, want 404 Server not found", id, he.Status, he.Msg)
		}
	}
	for _, tt := range []struct {
		action string
		data   map[string]any
	}{
		{"DELETE_SNAPSHOT", map[string]any{}},
		{"DELETE_SNAPSHOT", map[string]any{"name": ""}},
		{"ROLLBACK_SNAPSHOT", map[string]any{"name": ""}},
		{"ROLLBACK_SNAPSHOT", map[string]any{"name": 7}},
	} {
		w := httptest.NewRecorder()
		handled := (&Handler{}).pveSnapshotAction(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, &Project{ID: "p1"},
			&externalservice.ExternalService{ID: "svc"}, &cloud.CloudResource{Type: cloud.TypeServer, ExternalID: "100"}, tt.action, tt.data)
		if !handled || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "name is required") {
			t.Errorf("%s %v: handled %v, %d %s", tt.action, tt.data, handled, w.Code, w.Body.String())
		}
	}
}

// The description of a snapshot is one line of at most 255 characters. Another one is refused before Proxmox is asked.
func TestSnapshotDescriptionIsOneShortLine(t *testing.T) {
	var asked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Store(true)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
	for _, tt := range []struct {
		description string
		refused     bool
	}{
		{strings.Repeat("x", 4096), true}, {"before\nupgrade", true}, {strings.Repeat("é", sgDescriptionMax), false}, {"", false},
	} {
		asked.Store(false)
		w := httptest.NewRecorder()
		handled := h.pveSnapshotAction(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, &Project{ID: "p1"},
			&externalservice.ExternalService{ID: "svc"}, &cloud.CloudResource{Type: cloud.TypeServer, ExternalID: "100"}, "CREATE_SNAPSHOT",
			map[string]any{"name": "before", "description": tt.description})
		if refused := w.Code == http.StatusBadRequest && strings.Contains(w.Body.String(), "description must be one line"); !handled || refused != tt.refused || asked.Load() == refused {
			t.Errorf("description of %d bytes: handled %v, %d %s, Proxmox asked %v", len(tt.description), handled, w.Code, w.Body, asked.Load())
		}
	}
}

// A handler that looks the server up itself: a server still being built is told to retry, one that is gone (no error) or
// in another project's pool is missing. An error that proves neither keeps its own answer.
func TestServerLookupErr(t *testing.T) {
	if he := serverLookupErr(fmt.Errorf("%w (vm 100)", pve.ErrBuilding)); he.Status != http.StatusConflict || he.Msg != "The server is still being created. Try again in a moment" {
		t.Fatalf("server still being built mapped to %d %q", he.Status, he.Msg)
	}
	for _, err := range []error{nil, fmt.Errorf("%w: vm 100 is not in project pool pc-x", pve.ErrNotInProject)} {
		if he := serverLookupErr(err); he.Status != http.StatusNotFound || he.Msg != "Server not found" {
			t.Errorf("%v mapped to %d %q", err, he.Status, he.Msg)
		}
	}
	if he := serverLookupErr(&pve.VMUnseenError{VMID: 100}); he.Status != http.StatusConflict || !strings.Contains(he.Msg, "cannot see the VM with number 100") {
		t.Errorf("a VM the token cannot see mapped to %d %q", he.Status, he.Msg)
	}
	if he := serverLookupErr(errors.New("pve: no answer")); he.Status < 500 || he.Msg == "Server not found" {
		t.Errorf("a Proxmox that does not answer mapped to %d %q", he.Status, he.Msg)
	}
}

// The Retry-After of "still being created" goes with the answer, however the error reaches fail: as the mapping gives
// it, wrapped by a caller, or as a copy (WithCause). So does the one of a network change that met the site's lock and
// of a security group create that met a busy firewall: all three were refused before anything changed. A rule add,
// edit or delete gets it when the provider's firewall lock stayed taken, and for a busy firewall only when the refused
// write is the first one (sgBusyRetry). No other refusal gets it: not a busy firewall after another write of the same
// change, and not network changes paused for a repair.
func TestStillBeingCreatedAnswersRetryAfter(t *testing.T) {
	building := pveVolumeErr(fmt.Errorf("%w (vm 100)", pve.ErrBuilding))
	byRange, byGroup := pve.FirewallRule{Type: "in", Source: "192.0.2.0/24"}, pve.FirewallRule{Type: "out", Dest: pve.RemoteGroupRef("g1")}
	rule := func(err error, r *pve.FirewallRule) error {
		return sgBusyRetry(sgRuleErr(err), err, !sgRemoteIsGroup(r))
	}
	for name, tt := range map[string]struct {
		err   error
		retry string
	}{
		"as mapped":      {building, "10"},
		"wrapped":        {fmt.Errorf("retire the server: %w", building), "10"},
		"a copy":         {building.WithCause(errors.New("pve: vm 100")), "10"},
		"another 409":    {pveVolumeErr(&pve.ConflictError{Msg: "Detach the volume before deleting it"}), ""},
		"network lock":   {errNetworkBusy, "5"},
		"group create":   {sgCreateErr(fmt.Errorf("create group: %w", pve.ErrFirewallBusy)), "5"},
		"busy firewall":  {pveVolumeErr(pve.ErrFirewallBusy), ""},
		"rule by range":  {rule(pve.ErrFirewallBusy, &byRange), "5"},
		"rule by group":  {rule(pve.ErrFirewallBusy, &byGroup), ""},
		"rule, lock":     {rule(fmt.Errorf("add: %w", pve.ErrFirewallLockBusy), &byGroup), "5"},
		"rule, other":    {rule(&pve.ConflictError{Msg: "The rules of this security group have changed"}, &byRange), ""},
		"group delete":   {sgBusyRetry(pveVolumeErr(pve.ErrFirewallLockBusy), pve.ErrFirewallLockBusy, false), "5"},
		"its rules busy": {sgBusyRetry(pveVolumeErr(pve.ErrFirewallBusy), pve.ErrFirewallBusy, false), ""},
		"lock elsewhere": {pveVolumeErr(pve.ErrFirewallLockBusy), ""},
		"network paused": {pveVolumeErr(&pve.ApplyRefused{}), ""},
		"missing server": {serverLookupErr(nil), ""},
	} {
		w := httptest.NewRecorder()
		(&Handler{}).fail(w, tt.err)
		if got := w.Header().Get("Retry-After"); got != tt.retry {
			t.Errorf("%s: %d with Retry-After %q, want %q", name, w.Code, got, tt.retry)
		}
	}
}

func TestPVECapacityDisk(t *testing.T) {
	classes := map[string]string{"local-zfs": pve.ClassPerformance, "nas-capacity": pve.ClassCapacity}
	classOf := func(s string) string { return classes[s] }
	tests := []struct {
		name     string
		cfg      pve.VMConfig
		wantSlot string // "" = none
	}{
		{"all local", pve.VMConfig{"scsi0": "local-zfs:vm-1-disk-0,size=32G"}, ""},
		{"attached capacity data disk", pve.VMConfig{"scsi0": "local-zfs:vm-1-disk-0,size=32G", "scsi1": "nas-capacity:1/vm-1-disk-1.raw,size=500G"}, "scsi1"},
		{"detached capacity disk ignored", pve.VMConfig{"scsi0": "local-zfs:vm-1-disk-0,size=32G", "unused0": "nas-capacity:1/vm-1-disk-1.raw"}, ""},
		{"cdrom on capacity storage ignored", pve.VMConfig{"scsi0": "local-zfs:vm-1-disk-0,size=32G", "ide2": "nas-capacity:iso/x.iso,media=cdrom"}, ""},
		{"unknown class passes", pve.VMConfig{"scsi0": "other:vm-1-disk-0,size=32G"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := pveCapacityDisk(tt.cfg, classOf)
			switch {
			case tt.wantSlot == "" && d != nil:
				t.Fatalf("got %+v, want none", d)
			case tt.wantSlot != "" && (d == nil || d.Slot != tt.wantSlot || d.Storage != "nas-capacity"):
				t.Fatalf("got %+v, want %s", d, tt.wantSlot)
			}
		})
	}
}

func TestDbaasProfileRefusal(t *testing.T) {
	profiles := map[string]externalservice.PVEStorageProfile{
		"std":      {Slug: "std", Class: pve.ClassPerformance},
		"capacity": {Slug: "capacity", Label: "Capacity HDD (NFS)", Class: pve.ClassCapacity},
		"nodb":     {Slug: "nodb", NoDBaaS: true},
	}
	tests := []struct{ class, want string }{
		{"std", ""},
		{"local-path", ""}, // not a profile
		{"capacity", "HDD capacity storage — not for databases"},
		{"nodb", "does not allow databases"},
	}
	for _, tt := range tests {
		got := dbaasProfileRefusal(profiles, tt.class)
		if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.class, got, tt.want)
		}
	}
}

func TestPveVolumeErrDeadNode(t *testing.T) {
	he := pveVolumeErr(fmt.Errorf("disable protection: %w", &pve.APIError{Status: 595, Message: "No route to host"}))
	if he.Status != http.StatusConflict || strings.Contains(he.Msg, "595") {
		t.Fatalf("got %d %q", he.Status, he.Msg)
	}
}

// A tenant must not learn the backend's address from a failure: transport errors name the API, proxied ones a node.
func TestPVEErrorsHideTheBackend(t *testing.T) {
	const addr = "10.0.0.5"
	raw := []error{
		errors.New(`Get "https://` + addr + `:8006/api2/json/cluster/resources": dial tcp ` + addr + `:8006: connect: refused`),
		&pve.APIError{Status: http.StatusInternalServerError, Message: "proxy handler failed: ssh: connect to host " + addr + " port 22: No route to host"},
		&pve.APIError{Status: http.StatusBadRequest, Message: "bad", Errors: map[string]string{"x": addr}}, // only the rule path reads a 400
	}
	for _, err := range raw {
		if he := pveVolumeErr(err); he.Status != http.StatusBadGateway || strings.Contains(he.Msg, addr) {
			t.Errorf("%v: %d %q", err, he.Status, he.Msg)
		}
	}
	// A refusal the tenant can act on keeps its text.
	if he := pveVolumeErr(fmt.Errorf("keep the server's volumes: %w", &pve.ConflictError{Msg: "Another volume change is running"})); he.Status != http.StatusConflict || he.Msg != "Another volume change is running" {
		t.Errorf("conflict: %d %q", he.Status, he.Msg)
	}
	if he := pveVolumeErr(fmt.Errorf("%w: nas on node pve1", pve.ErrStorageFull)); he.Status != http.StatusConflict || strings.Contains(he.Msg, "pve1") {
		t.Errorf("storage full: %d %q", he.Status, he.Msg)
	}
	if he := sgRuleErr(&pve.APIError{Status: http.StatusBadRequest, Message: "Parameter verification failed.", Errors: map[string]string{"dport": "invalid format\n"}}); he.Status != http.StatusBadRequest || !strings.Contains(he.Msg, "dport: invalid format") {
		t.Errorf("bad rule: %d %q", he.Status, he.Msg)
	}
	if he := sgRuleErr(raw[0]); he.Status != http.StatusBadGateway || strings.Contains(he.Msg, addr) {
		t.Errorf("rule, backend down: %d %q", he.Status, he.Msg)
	}
}

// Every 502 of this package goes through upstreamErr. A new site that hands err.Error() to a tenant fails here.
func TestNoRawUpstreamErrorOn502(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	raw := regexp.MustCompile(`StatusBadGateway, http\.StatusBadGateway, [^\n]*\.Error\(\)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := raw.Find(b); m != nil {
			t.Errorf("%s: %s", f, m)
		}
	}
}
