package metal_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const bmcPassword = "fixture-write-only"

// fakeEngine is one machine behind the engine's API. A request that takes time ends at the next look but one.
type fakeEngine struct {
	t        *testing.T
	node     map[string]any
	ports    map[string]map[string]any
	disks    []ironic.Disk
	serial   string
	mac      string
	power    string // of the machine itself
	clock    int
	creates  int
	soon     []func() // what a request that was accepted does, one per look
	history  []map[string]any
	calls    []string
	fail     map[string]string // request -> the state it ends in
	media    bool              // a virtual medium is inserted
	image    string            // its URL
	refuses  bool              // the BMC takes no ISO
	boot     string            // what the machine starts from next; "" = its disk
	boots    int               // of the installer of an ISO
	isoIP    string            // the address in its answer file
	finished func()            // what that installer does at its end
	deploy   map[string]any    // the request that wrote the disk; nil = empty
	db       *pgdoc.DB         // of the portal: the machines of other tests are known to this engine
	forgets  bool              // keeps no history
	silent   bool              // the installed system does not use its network
	named    string            // an operator's name for the nodes of other machines; "" = the portal's
	ordered  map[string]any    // the last request to install
	firmware string
	mark     string // of the portal
	away     bool   // does not answer
	old      bool   // its package does not know ironic.OffOnly
	login    string // the password that the BMC takes for its power; "" = any
	drop     int    // accept this many inspections and erases without doing them
	bios     fakeBIOS
	vendor   string // as the BMC names it
	loops    bool   // the machine starts from an entry that goes past its boot loader
	clean    string // the clean that was asked for last
	step     func() // before and after every request that changes something
}

func (e *fakeEngine) now() string {
	e.clock++
	return time.Date(2026, 12, 1, 0, 0, e.clock, 0, time.UTC).Format(time.RFC3339)
}

func (e *fakeEngine) event(kind, severity string) {
	at := e.now()
	if e.forgets {
		return
	}
	e.history = append([]map[string]any{{"uuid": fmt.Sprintf("event-%d", e.clock), "created_at": at, "event_type": kind, "severity": severity, "event": "login " + bmcPassword}}, e.history...)
}

func (e *fakeEngine) state(provision string, target any) {
	e.node["provision_state"], e.node["target_provision_state"] = provision, target
}

func (e *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	for k := range r.Header {
		if r.Header.Get(k) == ironic.Version { // the engine names the API version of its answer
			w.Header().Set(k, ironic.Version)
		}
	}
	b, _ := io.ReadAll(r.Body)
	answer := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if e.away {
		answer(503, nil)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/chassis") { // no change of a machine
		e.chassis(r.Method, b, answer)
		return
	}
	if r.Method != http.MethodGet {
		e.step()
		defer e.step()
	}
	var in map[string]any
	_ = json.Unmarshal(b, &in)
	id := ""
	if e.node != nil {
		id = "/v1/nodes/" + e.node["uuid"].(string)
	}
	if bytes.Contains(b, []byte("boot_iso")) || bytes.Contains(b, []byte("ramdisk")) {
		e.t.Errorf("the engine is asked to boot an ISO itself: %s", b)
	}
	switch path := r.Method + " " + r.URL.Path; {
	case path == "POST /v1/nodes" && e.old && in["inspect_interface"] == ironic.OffOnly:
		answer(400, nil)
	case path == "POST /v1/nodes":
		if e.node != nil {
			answer(409, nil)
			return
		}
		e.creates++
		e.node = in
		for _, k := range []string{"target_provision_state", "power_state", "target_power_state", "fault", "reservation", "instance_uuid", "inspection_finished_at"} {
			e.node[k] = nil
		}
		e.node["maintenance"], e.node["boot_mode"], e.node["secure_boot"] = false, "uefi", false
		e.state("enroll", nil)
		answer(201, e.node)
	case path == "POST /v1/ports":
		e.ports[in["uuid"].(string)] = in
		answer(201, in)
	case strings.HasPrefix(path, "GET /v1/ports/"):
		if p := e.ports[strings.TrimPrefix(r.URL.Path, "/v1/ports/")]; p != nil {
			answer(200, p)
			return
		}
		answer(404, nil)
	case path == "GET /v1/nodes":
		answer(200, map[string]any{"nodes": e.list(r.Context())})
	case id == "" || !strings.HasPrefix(r.URL.Path, id):
		answer(404, nil)
	case path == "PUT "+id+"/states/power" && slices.Contains([]string{"clean wait", "cleaning"}, e.node["provision_state"].(string)):
		answer(400, nil)
	case r.Method != http.MethodGet && !strings.HasSuffix(path, "/maintenance") && e.busy():
		answer(409, nil)
	case path == "GET "+id && !strings.Contains(r.URL.RawQuery, "provision_state"):
		answer(200, e.node)
	case path == "GET "+id+"/firmware":
		answer(200, map[string]any{"firmware": []any{map[string]any{"component": "bios", "current_version": e.firmware}}})
	case path == "GET "+id+"/vmedia":
		answer(200, []any{map[string]any{"media_types": []string{"CD"}, "inserted": e.media}})
	case path == "DELETE "+id+"/vmedia":
		e.calls = append(e.calls, "eject")
		e.media = false
		answer(204, nil)
	case path == "GET "+id+"/management/boot_device":
		answer(200, map[string]any{"boot_device": cmp.Or(e.boot, "disk"), "persistent": true})
	case path == "PUT "+id+"/management/boot_device":
		e.boot = in["boot_device"].(string)
		if in["persistent"] != (e.boot == "disk") {
			e.t.Errorf("boot device %v", in)
		}
		e.loops = e.vendor == "Lenovo" && e.boot == "disk"
		e.calls = append(e.calls, "boot "+e.boot)
		answer(204, nil)
	case path == "POST "+id+"/vmedia":
		if in["device_type"] != "cdrom" || in["image_download_source"] != "http" {
			e.t.Errorf("attached %v", in)
		}
		e.calls = append(e.calls, "insert")
		e.node["reservation"] = "conductor"
		e.soon = []func(){func() {}, func() {
			e.media, e.image, e.node["reservation"] = !e.refuses, in["image_url"].(string), nil
		}}
		answer(204, nil)
	case path == "GET "+id:
		if len(e.soon) > 0 {
			e.soon[0]()
			e.soon = e.soon[1:]
		}
		answer(200, e.node)
	case path == "PATCH "+id:
		var ops []struct {
			Op, Path string
			Value    any
		}
		_ = json.Unmarshal(b, &ops)
		call := "patch"
		for _, o := range ops {
			if o.Path == "/instance_uuid" {
				call = map[string]string{"add": "assign", "remove": "unassign"}[o.Op]
			}
			if key := strings.TrimPrefix(o.Path, "/"); !strings.Contains(key, "/") {
				e.node[key] = o.Value // nil for a removal
			} else if key, ok := strings.CutPrefix(key, "driver_info/"); ok {
				e.node["driver_info"].(map[string]any)[key] = o.Value
			}
		}
		e.calls = append(e.calls, call)
		answer(200, e.node)
	case path == "GET "+id+"/inventory":
		answer(200, map[string]any{"plugin_data": map[string]any{"pci_devices": e.bios.pci}, "inventory": map[string]any{"system_vendor": e.bios.vendor(e.serial), "cpu": map[string]any{"model_name": "Test CPU @ 2 GHz", "socket_count": 2},
			"interfaces": []any{map[string]any{"mac_address": strings.ToUpper(e.mac)}}, "disks": e.disks}})
	case path == "GET "+id+"/history":
		answer(200, map[string]any{"history": e.history})
	case path == "GET "+id+"/bios":
		answer(200, map[string]any{"bios": e.bios.list()})
	case path == "PUT "+id+"/maintenance":
		e.node["maintenance"] = true
		answer(202, nil)
	case path == "DELETE "+id:
		if e.node["maintenance"] != true {
			e.t.Error("deleted a node that is not in maintenance")
		}
		e.calls = append(e.calls, "delete")
		e.node, e.soon, e.ports = nil, nil, map[string]map[string]any{}
		answer(204, nil)
	case path == "DELETE "+id+"/maintenance":
		e.calls = append(e.calls, "end maintenance")
		e.node["maintenance"], e.node["fault"] = false, nil
		answer(202, nil)
	case path == "PUT "+id+"/states/power":
		target := in["target"].(string)
		e.calls = append(e.calls, target)
		// The node is held until the BMC has answered; its record is as old as before. An agent that was running is gone.
		e.node["reservation"] = "conductor"
		e.soon = []func(){func() {}, func() {
			if e.login != "" && e.node["driver_info"].(map[string]any)["redfish_password"] != e.login {
				e.node["reservation"] = nil
				e.event("power", "ERROR")
				return
			}
			e.power, e.node["reservation"] = strings.TrimPrefix(target, "soft "), nil
			e.node["power_state"] = e.power
			if e.power == "power on" && e.media && e.boot == "cdrom" { // once: the installer writes the disk
				e.boot, e.deploy = "", map[string]any{"configdrive": "ip_address:" + e.isoIP + " "}
				if e.boots++; e.finished != nil {
					e.finished()
				}
			}
		}}
		answer(202, nil)
	case path == "PUT "+id+"/states/provision":
		target := in["target"].(string)
		if target == "clean" && fmt.Sprint(in["clean_steps"]) != "[map[interface:deploy step:erase_devices]]" {
			if target = e.bios.request(in["clean_steps"]); target == "" {
				e.t.Errorf("clean steps %v", in["clean_steps"])
			}
		}
		e.calls = append(e.calls, target)
		if e.drop > 0 && target != "manage" {
			e.drop--
			answer(202, nil)
			return
		}
		if target == "active" {
			if s := fmt.Sprint(in["deploy_steps"]); s != "[map[args:map[] interface:deploy priority:0 step:boot_instance]]" {
				e.t.Errorf("deploy steps %s", s)
			}
			e.ordered = in
		}
		e.request(target)
		answer(202, nil)
	default:
		e.t.Errorf("unexpected %s", path)
		answer(500, nil)
	}
}

// chassis keeps the mark of the portal, as the engine does it.
func (e *fakeEngine) chassis(method string, body []byte, answer func(int, any)) {
	record := map[string]any{"uuid": "5d3c0f6e-7f0b-4c43-9a35-6f1f6a0f2f61", "extra": map[string]any{"proxcloud_mark": e.mark}}
	switch {
	case method == http.MethodPost && e.mark == "":
		var in struct {
			Extra map[string]string `json:"extra"`
		}
		_ = json.Unmarshal(body, &in)
		e.mark = in.Extra["proxcloud_mark"]
		answer(201, record)
	case e.mark == "":
		answer(404, nil)
	case method == http.MethodPatch:
		var ops []struct{ Value string }
		_ = json.Unmarshal(body, &ops)
		e.mark = ops[0].Value
		answer(200, record)
	default:
		answer(200, record)
	}
}

// sync is the engine's own look at the power, every two minutes. By its configuration the record follows the machine, or
// the machine is switched back to its record.
func (e *fakeEngine) sync() {
	e.t.Helper()
	conf, err := os.ReadFile("../../../deploy/charts/proxcloud-ironic/files/conductor.conf")
	if err != nil {
		e.t.Fatal(err)
	}
	if e.node["reservation"] != nil || e.node["maintenance"] == true || slices.Contains([]string{"wait call-back", "clean wait", "enroll", "adopt failed"}, e.node["provision_state"].(string)) {
		return
	}
	e.cacheVendor()
	if e.node["power_state"] == nil || strings.Contains(string(conf), "\nforce_power_state_during_sync = false\n") {
		e.node["power_state"] = e.power
	}
	e.power = e.node["power_state"].(string)
}

// cacheVendor keeps the vendor with the properties, which the portal writes whole: the next look brings it back.
func (e *fakeEngine) cacheVendor() {
	if e.vendor != "" {
		e.node["properties"].(map[string]any)["vendor"] = e.vendor
	}
}

// busy is a node that the engine itself works on: it refuses every change.
func (e *fakeEngine) busy() bool {
	return e.node["reservation"] != nil || slices.Contains([]string{"verifying", "inspecting", "cleaning", "deploying", "deleting", "adopting"}, e.node["provision_state"].(string))
}

func (e *fakeEngine) list(ctx context.Context) []any {
	out := []any{}
	own := ""
	if e.node != nil {
		out = append(out, e.node)
		own = e.node["uuid"].(string)
	}
	rows, err := e.db.Pool.Query(ctx, `SELECT id,node_uuid FROM metal_machines WHERE node_uuid<>'' AND node_uuid<>$1 AND identity->>'serial'<>$2`, own, e.serial)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, node string
		if err := rows.Scan(&id, &node); err != nil {
			e.t.Error(err)
		}
		out = append(out, map[string]any{"uuid": node, "name": cmp.Or(e.named, "metal-"+id), "provision_state": "manageable", "instance_uuid": nil})
	}
	return out
}

func (e *fakeEngine) request(target string) {
	end := func(ok func()) func() {
		return func() {
			if state := e.fail[target]; state != "" {
				e.event("cleaning", "ERROR")
				e.state(state, "manageable") // a failed state keeps its target
				if state == "enroll" {
					e.state(state, nil)
				}
				if strings.HasPrefix(target, "clean") {
					e.node["maintenance"], e.node["fault"] = true, "clean failure"
				}
				return // the machine stays on
			}
			if target != "manage" {
				e.power = "power off"
			}
			e.node["power_state"] = e.power
			e.state("manageable", nil)
			ok()
		}
	}
	if strings.HasPrefix(target, "clean") {
		e.clean = target
	}
	busy := func(state string) func() {
		return func() { e.state(state, "manageable"); e.power, e.node["power_state"] = "power on", "power on" }
	}
	switch target {
	case "abort":
		if e.node["provision_state"] == "clean wait" && e.clean == "clean: write BIOS" { // noted for the end of this step
			return
		}
		e.state(strings.Replace(e.node["provision_state"].(string), " wait", " failed", 1), "manageable")
	case "manage":
		if e.node["provision_state"] != "enroll" { // only a new record is verified
			e.state("manageable", nil)
			return
		}
		e.state("verifying", "manageable")
		e.soon = []func(){end(e.cacheVendor)}
	case "inspect":
		e.state("inspecting", "manageable")
		if e.node["inspect_interface"] == ironic.OffOnly && e.power != "power off" {
			e.soon = []func(){func() { e.event("inspection", "ERROR"); e.state("inspect failed", "manageable") }}
			return
		}
		e.node["inspection_finished_at"] = nil
		e.soon = []func(){busy("inspect wait"), end(func() { e.node["inspection_finished_at"] = e.now() })}
	case "clean":
		e.state("cleaning", "manageable")
		e.soon = []func(){busy("clean wait"), end(func() { e.event("manual_cleaning_end", "INFO"); e.deploy = nil })}
	case "clean: read BIOS": // without the agent, so the machine stays off
		e.state("cleaning", "manageable")
		e.soon = []func(){end(func() { e.event("manual_cleaning_end", "INFO") })}
	case "clean: write BIOS":
		e.state("cleaning", "manageable")
		e.soon = []func(){busy("clean wait"), end(func() { e.bios.write(); e.event("manual_cleaning_end", "INFO") })}
	case "provide":
		e.state("cleaning", "available")
		e.soon = []func(){func() { e.state("available", nil) }}
	case "active":
		if e.node["provision_state"] != "available" || e.node["instance_uuid"] == nil {
			e.t.Errorf("deployed a node in state %v", e.node["provision_state"])
		}
		e.state("deploying", "active")
		e.soon = []func(){
			func() { busy("wait call-back")(); e.node["target_provision_state"] = "active" },
			func() { e.state("deploying", "active"); e.deploy = e.ordered },
			func() {
				e.power = "power off"
				if state := e.fail["active"]; state != "" { // stopped before it recorded the power-off
					e.event("deploying", "ERROR")
					e.state(state, "active")
					return
				}
				e.node["power_state"] = "power off"
				e.state("active", nil)
			},
		}
	case "deleted":
		e.state("deleting", "available")
		e.soon = []func(){func() {
			e.power, e.node["power_state"], e.node["instance_uuid"] = "power off", "power off", nil
			e.state("available", nil)
		}}
	case "adopt":
		e.state("adopting", "active")
		e.soon = []func(){func() {
			if state := e.fail[target]; state != "" {
				e.event("adopting", "ERROR")
				e.state(state, "active")
				return
			}
			e.state("active", nil)
		}}
	default:
		e.t.Errorf("unexpected target %q", target)
	}
}

// fakePort stands in for the port VM. Its rules are tested in the provider package.
type fakePort struct {
	engine  *fakeEngine
	journal pve.MetalPortJournal
	spec    pve.MetalPortSpec
	stage   *string
	open    string // what the port opens to
	broken  *bool
	off     func(context.Context) error
}

func (p fakePort) EnsurePort(ctx context.Context) error {
	p.engine.step()
	defer p.engine.step()
	if id, err := p.journal.PortIdentity(ctx, p.spec.LeaseID); err != nil || id != nil {
		return err
	}
	p.engine.calls = append(p.engine.calls, "clone")
	return p.journal.SavePortIdentity(context.WithoutCancel(ctx), pve.MetalPortIdentity{MetalPortSpec: p.spec, Pool: pve.MetalPortPool, VMID: 210, UUID: "u", Stamp: "1", Disks: map[string]string{"scsi0": "d"}})
}

func (p fakePort) SetStage(ctx context.Context, stage string) error {
	p.engine.step()
	defer p.engine.step()
	if stage != pve.PortClosed {
		if err := p.off(ctx); err != nil {
			return err
		}
		if p.engine.power != "power off" {
			p.engine.t.Error("the port opened with the machine on")
		}
	} else if *p.broken {
		return errors.New("no answer")
	}
	p.engine.calls = append(p.engine.calls, "port "+stage)
	*p.stage = stage
	return nil
}

func (p fakePort) Observe(context.Context) (pve.MetalPortObservation, error) {
	open := *p.stage == p.open
	return pve.MetalPortObservation{Stage: *p.stage, Running: true, Forwarding: open}, nil
}

// Seen hears the installed system on the project's network, by the address of its config drive.
func (p fakePort) Seen(context.Context) (bool, bool, error) {
	e := p.engine
	if e.power != "power on" || e.deploy == nil || e.media || e.loops || *p.stage != pve.PortCustomer || e.silent {
		return false, false, nil
	}
	up := strings.Contains(fmt.Sprint(e.deploy["configdrive"]), "ip_address:"+p.spec.IP+" ")
	return up, up, nil
}

func (p fakePort) Delete(ctx context.Context) error {
	p.engine.step()
	defer p.engine.step()
	id, err := p.journal.PortIdentity(ctx, p.spec.LeaseID)
	if err != nil {
		return err
	}
	if id == nil {
		return p.gone(ctx)
	}
	if *p.stage != pve.PortClosed {
		p.engine.t.Error("deleted an open port")
	}
	if err := p.journal.ForgetPortIdentity(context.WithoutCancel(ctx), *id); err != nil {
		return err
	}
	return p.gone(ctx)
}

// gone tells the port controller, which watches the port of a delivered rental.
func (p fakePort) gone(ctx context.Context) error {
	s, ok := p.journal.(*metal.Store)
	if !ok {
		return nil
	}
	if _, err := s.Port(ctx, p.spec.LeaseID); err != nil {
		if errors.Is(err, metal.ErrNotFound) {
			return nil
		}
		return err
	}
	return s.MarkPortDeleted(ctx, p.spec.LeaseID)
}

type bench struct {
	t      *testing.T
	ctx    context.Context
	db     *pgdoc.DB
	store  *metal.Store
	es     *externalservice.Service
	engine *fakeEngine
	runner *metal.Maintainer
	m      metal.Machine
	stage  string // of the port VM on the service network
	rental string // of the one on the project's network
	broken bool   // Proxmox does not answer
}

// newBench is one enrolled machine with engine settings, its engine and its port VM.
func newBench(t *testing.T, ctx context.Context, db *pgdoc.DB, store *metal.Store, n int) *bench {
	t.Helper()
	enc := textcrypt.New("test-key")
	b := &bench{t: t, ctx: ctx, db: db, store: store, es: externalservice.NewService(externalservice.NewRepo(db), enc), stage: pve.PortClosed, rental: pve.PortClosed}
	b.m = metalEnroll(t, ctx, store, n)
	id := b.m.Identity
	e := &fakeEngine{t: t, db: db, firmware: "1.0", ports: map[string]map[string]any{}, history: []map[string]any{}, serial: id.Serial, mac: id.DataMAC, power: "power off", fail: map[string]string{}, step: func() {}}
	for i, s := range id.DiskSerials {
		e.disks = append(e.disks, ironic.Disk{Name: fmt.Sprintf("/dev/sd%c", 'a'+i), Serial: s, Size: 1 << 40})
	}
	_ = db.Pool.QueryRow(ctx, `SELECT next FROM metal_fence`).Scan(&e.mark) // a new engine of an old test is no loss
	b.engine = e
	b.settings("https://bmc.example")
	srv := httptest.NewTLSServer(http.HandlerFunc(e.serve))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca, pass := filepath.Join(dir, "ca"), filepath.Join(dir, "pass")
	if err := errors.Join(os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600), os.WriteFile(pass, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	client, err := ironic.NewDirect(srv.URL, ca, "portal", pass)
	if err != nil {
		t.Fatal(err)
	}
	jobs := durablejobs.New(db)
	b.runner = &metal.Maintainer{Store: store, Jobs: jobs, Engine: client, Wiring: metal.Wiring{Site: "site", ServiceID: "pve"}, Decrypt: enc.Decrypt, Lease: time.Minute, Log: slog.New(slog.DiscardHandler),
		Network:   metal.ServiceNetwork{Bridge: "vmbr8", CIDR: netip.MustParsePrefix("192.0.2.0/24"), Gateway: netip.MustParseAddr("192.0.2.1"), First: netip.MustParseAddr("192.0.2.20"), Last: netip.MustParseAddr("192.0.2.21")},
		Qualified: func(context.Context, metal.Machine) error { return nil },
		Port: func(_ context.Context, m metal.Machine, h metal.Maintenance, off func(context.Context) error) (metal.ServicePort, error) {
			return fakePort{engine: e, journal: store.MaintenanceJournal(h), stage: &b.stage, open: pve.PortService, broken: &b.broken, off: off, spec: pve.MetalPortSpec{LeaseID: m.ID, Generation: h.Generation,
				ServiceID: b.runner.Wiring.ServiceID, Node: m.Identity.ProxmoxNode, ClusterCA: "ca", MAC: m.Identity.DataMAC, WireVLAN: m.Identity.WireVLAN, IP: h.Address}}, nil
		}}
	return b
}

func (b *bench) settings(bmc string) {
	b.t.Helper()
	if err := b.configure(bmc, bmcPassword, func(*metal.EngineSettings) {}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) configure(bmc, password string, change func(*metal.EngineSettings)) error {
	in := metal.EngineSettings{Class: "standard", BMCAddress: bmc, BMCUsername: "operator", BMCPassword: password, RootDisk: b.m.Identity.DiskSerials[0]}
	change(&in)
	_, err := b.store.ConfigureEngine(b.ctx, "site", b.m.ID, in, b.es)
	return err
}

func (b *bench) begin(evidence string) {
	b.t.Helper()
	if _, _, err := b.runner.Begin(b.ctx, b.m.ID, evidence, "operator"); err != nil {
		b.t.Fatal(err)
	}
}

// drain runs the job to its end. A run may lose its job (the test takes the lease away); the next one goes on.
func (b *bench) drain() (metal.Machine, metal.Maintenance) {
	b.t.Helper()
	for range 200 {
		did, err := b.runner.RunOnce(b.ctx)
		if err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) && !errors.Is(err, context.Canceled) {
			b.t.Fatal(err)
		}
		if !did {
			return b.read()
		}
	}
	m, h := b.read()
	b.t.Fatalf("the job does not end: %+v %+v %v", m, h, b.engine.calls)
	return m, h
}

func (b *bench) read() (metal.Machine, metal.Maintenance) {
	b.t.Helper()
	m, err := b.store.Machine(b.ctx, b.m.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	h, err := b.store.Maintenance(b.ctx, b.m.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	return m, h
}

func (b *bench) stock(m metal.Machine, h metal.Maintenance) {
	b.t.Helper()
	proved := 0
	for _, serial := range b.m.Identity.DiskSerials {
		if d := h.Disks[serial]; d.EraseRef != "" && d.ErasedAt != "" && d.ConfirmedAt != nil && d.Device != "" {
			proved++
		}
	}
	id, err := b.store.MaintenanceJournal(h).PortIdentity(b.ctx, b.m.ID)
	if m.StockState != metal.StockAvailable || h.Step != "available" || h.EndedAt == nil || proved != 2 || b.stage != pve.PortClosed || !errors.Is(err, metal.ErrNotFound) || id != nil ||
		b.engine.power != "power off" || b.engine.creates != 1 || b.engine.node["uuid"] != m.NodeUUID || len(b.engine.ports) != 1 {
		b.t.Fatalf("not stock: %+v\n%+v\nport %s, power %s, %d nodes, calls %v", m, h, b.stage, b.engine.power, b.engine.creates, b.engine.calls)
	}
}

func jobBench(t *testing.T, n int) *bench {
	t.Helper()
	ctx, db, s, _, _ := metalFixture(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	return newBench(t, ctx, db, s, n)
}

func TestMachineBecomesStock(t *testing.T) {
	b := jobBench(t, 1)
	b.begin("")
	b.begin("") // a repeat is the same work
	if m, _ := b.read(); m.StockState != metal.StockPreparing || m.NodeUUID == "" {
		t.Fatalf("not held: %+v", m)
	}
	if id, err := b.store.BlockingProvider(b.ctx, "pve"); err != nil || id != b.m.ID {
		t.Fatalf("the provider is free while a machine uses it: %q %v", id, err)
	}
	b.stock(b.drain())
	want := []string{"manage", "port closed", "clone", "port service", "inspect", "clean", "inspect", "port closed"}
	if !slices.Equal(b.engine.calls, want) {
		t.Fatalf("calls %v, want %v", b.engine.calls, want)
	}
	info := b.engine.node["driver_info"].(map[string]any)
	if info["redfish_system_id"] != "/redfish/v1/Systems/System.Embedded.1" || info["redfish_password"] != bmcPassword || !strings.Contains(fmt.Sprint(b.engine.node["network_data"]), "ip_address:192.0.2.20") {
		t.Fatalf("engine record %v", b.engine.node)
	}
	if id, err := b.store.BlockingProvider(b.ctx, "pve"); err != nil || id != "" {
		t.Fatalf("the provider stays held: %q %v", id, err)
	}
	if _, _, err := b.runner.Begin(b.ctx, b.m.ID, "", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("prepared stock again: %v", err)
	}
	var saved string
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT string_agg(h::text,' ')||(SELECT string_agg(j::text,' ') FROM durable_job j) FROM metal_maintenance h`).Scan(&saved); err != nil || strings.Contains(saved, bmcPassword) {
		t.Fatal("the BMC password is in the job's records", err)
	}
}

// The process stops before or after every single effect: its job goes to another run, which ends the same way.
func TestMachineJobStoppedAnywhere(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for n := 1; ; n++ {
		b := newBench(t, ctx, db, s, n)
		at, stopped := 0, false
		b.engine.step = func() {
			if at++; at == n {
				stopped = true
				if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`); err != nil {
					t.Error(err)
				}
			}
		}
		b.begin("")
		b.stock(b.drain())
		if !stopped {
			if n < 20 {
				t.Fatalf("only %d places", n)
			}
			return
		}
	}
}

func TestMachineGoesToQuarantine(t *testing.T) {
	erased := func(b *bench) bool { return slices.Contains(b.engine.calls, "clean") }
	poweredOff := func(b *bench) bool { return slices.Contains(b.engine.calls, "power off") }
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
		off     bool // a power request belongs to it
		erase   bool
	}{
		"extra disk": {func(b *bench) {
			b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdc", Serial: "other"})
		}, `disk "other" is not enrolled`, false, false},
		"missing disk":      {func(b *bench) { b.engine.disks = b.engine.disks[:1] }, "is missing", false, false},
		"other chassis":     {func(b *bench) { b.engine.serial = "other" }, `the chassis has serial "other"`, false, false},
		"other data card":   {func(b *bench) { b.engine.mac = "02:00:00:00:ff:ff" }, "the data MAC is missing", false, false},
		"inspection failed": {func(b *bench) { b.engine.fail["inspect"] = "inspect failed" }, "the inspection failed. Entry event-", false, false},
		"wrong login":       {func(b *bench) { b.engine.fail["manage"] = "enroll" }, "could not log in to the BMC", false, false},
		"erase failed":      {func(b *bench) { b.engine.fail["clean"] = "clean failed" }, "the erase failed. Entry event-", true, true},
		"disk lost in the erase": {func(b *bench) {
			b.engine.step = func() {
				if erased(b) {
					b.engine.disks = b.engine.disks[:1]
				}
			}
		}, "is missing", true, true},
		"erase never confirmed": {func(b *bench) {
			b.engine.forgets = true
		}, "does not confirm that the disks were erased", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := jobBench(t, 1)
			tc.prepare(b)
			b.begin("")
			m, h := b.drain()
			if m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, tc.reason) || m.StockReason != h.Reason || h.EndedAt != nil || b.stage != pve.PortClosed {
				t.Fatalf("%+v\n%+v\nport %s, calls %v", m, h, b.stage, b.engine.calls)
			}
			if erased(b) != tc.erase || poweredOff(b) != tc.off || strings.Contains(m.StockReason, bmcPassword) {
				t.Fatalf("calls %v, reason %s", b.engine.calls, m.StockReason)
			}
			if tc.off {
				off, last := slices.Index(b.engine.calls, "power off"), len(b.engine.calls)-1
				if b.engine.power != "power off" || b.engine.calls[last] != "port closed" || off != last-1 {
					t.Fatalf("the power off is not the first act: %v", b.engine.calls)
				}
			}
			if _, _, err := b.runner.Begin(b.ctx, b.m.ID, "", "operator"); !errors.Is(err, metal.ErrConflict) {
				t.Fatalf("prepared without a release: %v", err)
			}
		})
	}
}

// Only the operator's release takes a machine out of quarantine, and every step runs again on the same engine record.
func TestMachineReleasedFromQuarantine(t *testing.T) {
	b := jobBench(t, 1)
	b.engine.fail["clean"] = "clean failed"
	b.begin("")
	for {
		if _, h := b.read(); h.Step == "erase" {
			break
		}
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	b.broken = true
	for {
		if m, _ := b.read(); m.StockState == metal.StockQuarantined {
			break
		}
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := b.runner.Begin(b.ctx, b.m.ID, "OPS-1", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("released before the port was gone: %v", err)
	}
	b.broken = false
	_, first := b.drain()

	b.engine.fail = map[string]string{}
	b.settings("https://bmc2.example")
	b.begin("OPS-1")
	b.begin("OPS-1")
	m, h := b.drain()
	b.stock(m, h)
	if h.Generation <= first.Generation || h.EvidenceRef != "OPS-1" || !slices.Contains(b.engine.calls, "end maintenance") || !slices.Contains(b.engine.calls, "patch") {
		t.Fatalf("release: %+v, calls %v", h, b.engine.calls)
	}
}

// The engine's record may rest in a failed inspection, or still wait for the agent of an old one.
func TestMachineReleasedAfterAnInspection(t *testing.T) {
	for _, state := range []string{"inspect failed", "inspect wait", "clean wait"} {
		t.Run(state, func(t *testing.T) {
			b := jobBench(t, 1)
			b.engine.fail["inspect"] = "inspect failed"
			b.begin("")
			if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
				t.Fatalf("%+v", m)
			}
			b.engine.fail = map[string]string{}
			b.engine.state(state, "manageable")
			b.engine.power, b.engine.node["power_state"] = "power off", "power off" // by the operator
			b.begin("OPS-1")
			b.stock(b.drain())
			if slices.Contains(b.engine.calls, "abort") != strings.HasSuffix(state, " wait") {
				t.Fatalf("calls %v", b.engine.calls)
			}
		})
	}
}

// A request that the engine took and forgot is sent again; what never starts is not waited for.
func TestMachineLostRequests(t *testing.T) {
	b := jobBench(t, 1)
	b.engine.drop = 1
	b.begin("")
	b.stock(b.drain())
	b = jobBench(t, 1)
	b.engine.drop = 99
	b.begin("")
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "does not start an inspection") {
		t.Fatalf("%+v", m)
	}
}

// An erase never starts on an old inspection: disks may have been moved since.
func TestMachineErasedOnlyAfterAFreshInspection(t *testing.T) {
	b := jobBench(t, 1)
	b.begin("")
	for {
		if _, h := b.read(); h.Step == "erase" {
			break
		}
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_maintenance SET work=work||'{"inspectedAt":"2026-01-01T00:00:00Z"}'`); err != nil {
		t.Fatal(err)
	}
	b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdc", Serial: "other"})
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || slices.Contains(b.engine.calls, "clean") {
		t.Fatalf("%+v, calls %v", m, b.engine.calls)
	}
}

// A machine that is on when nobody has identified it is waited for, never switched off.
func TestMachineThatIsOn(t *testing.T) {
	b := jobBench(t, 1)
	b.engine.power = "power on"
	b.begin("")
	for range 12 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "connect" || !strings.Contains(h.Waiting, "Switch it off") || !slices.Equal(b.engine.calls, []string{"manage"}) {
		t.Fatalf("%+v, calls %v", h, b.engine.calls)
	}
	b.engine.power = "power off" // by the operator, at the machine
	b.engine.sync()
	b.stock(b.drain())
}

func TestMachineAgentAddresses(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for n := 1; n <= 3; n++ {
		b := newBench(t, ctx, db, s, n)
		h, _, err := b.runner.Begin(ctx, b.m.ID, "", "operator")
		if n == 3 {
			if m, _ := s.Machine(ctx, b.m.ID); !errors.Is(err, metal.ErrConflict) || m.StockState != metal.StockEnrolled {
				t.Fatalf("a third machine on two addresses: %+v %v", h, err)
			}
			return
		}
		if err != nil || seen[h.Address] {
			t.Fatalf("address %q: %v", h.Address, err)
		}
		seen[h.Address] = true
	}
}

// The job outlives more stops than it has attempts.
func TestMachineJobStartsOver(t *testing.T) {
	b := jobBench(t, 1)
	b.begin("")
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE durable_job SET state='dead',attempts=max_attempts,last_error='lease_expired'`); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(b.ctx)
	done := make(chan struct{})
	b.runner.Poll = 5 * time.Millisecond
	go func() { defer close(done); b.runner.Run(ctx) }()
	for {
		if m, _ := b.read(); m.StockState == metal.StockAvailable || b.ctx.Err() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	b.stock(b.read())
}
