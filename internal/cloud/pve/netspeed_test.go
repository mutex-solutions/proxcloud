package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const speedCard = "virtio=02:00:00:00:00:01,queues=4,tag=32,bridge=v1,firewall=1,mtu=1400,link_down=1"

func TestNetworkSpeedUnits(t *testing.T) {
	for n, want := range map[int]string{1: "0.119209", 100: "11.920929", 1000: "119.20929", 32768: "3906.25"} {
		if got := rateOf(n); got != want {
			t.Errorf("%d Mbps: %s, want %s", n, got, want)
		}
	}
	for n := 1; n <= 100000; n++ {
		if got := observedSpeed(VMConfig{"net0": nicWithRate(speedCard, rateOf(n))}); got != strconv.Itoa(n) {
			t.Fatalf("%d Mbps: %s reads back as %s", n, rateOf(n), got)
		}
	}
	for _, tt := range []struct {
		want  string
		rates []string
	}{
		{"none", nil}, {"0", []string{"", "0", "0.0"}}, {"100", []string{"11.920929", "11.920928"}},
		{"mixed", []string{"0.17"}}, {"mixed", []string{"0.05"}}, {"mixed", []string{"abc"}},
		{"mixed", []string{"NaN"}}, {"mixed", []string{"11.920929", ""}}, {"mixed", []string{"11.920929", rateOf(50)}},
	} {
		cfg := VMConfig{"ipconfig0": "ip=dhcp"}
		for i, rate := range tt.rates {
			cfg["net"+strconv.Itoa(i)] = nicWithRate(speedCard, rate)
		}
		if got := observedSpeed(cfg); got != tt.want {
			t.Errorf("rates %v: %s, want %s", tt.rates, got, tt.want)
		}
	}
}

func TestNetworkSpeedCardOptions(t *testing.T) {
	with := strings.Replace(speedCard, "tag=32", "rate=5,tag=32", 1)
	if nicWithRate(speedCard, "5") != speedCard+",rate=5" || nicWithRate(with, "") != speedCard ||
		nicWithRate(with, "100") != strings.Replace(with, "rate=5", "rate=100", 1) {
		t.Fatal("rate change lost or reordered card options")
	}
	for _, other := range []string{"virtio,bridge=v1", "virtio=02:00:00:00:00:01"} {
		cfg := VMConfig{"net0": speedCard, "net1": other}
		if params, err := speedParams(cfg, 100); !errors.Is(err, errCardUnsupported) || len(params) != 0 {
			t.Errorf("partial change: %v, %v", params, err)
		}
		cfg["net1"] = other + ",rate=11.920929"
		if params, err := speedParams(cfg, 100); err != nil || len(params) != 1 || params["net0"] != speedCard+",rate=11.920929" {
			t.Errorf("compliant card needs no change: %v, %v", params, err)
		}
	}
}

func testSpeeds(context.Context) (SpeedLookup, error) {
	return func(project string, id int, uuid, tags string) *int {
		if project == "p1" {
			if n, ok := map[string]int{"s": 100, "large": 1000, "free": 0}[FlavorOfTags(tags)]; ok {
				return &n
			}
		}
		return nil
	}, nil
}

func TestNetworkSpeedCreate(t *testing.T) {
	const vm = "GET /api2/json/nodes/pve1/qemu/500/config"
	for _, image := range []string{"template", "project-image", "appliance"} {
		for _, managed := range []bool{false, true} {
			t.Run(fmt.Sprint(image, "/", managed), func(t *testing.T) {
				b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
				req := buildReq
				req.ImageSlug, req.Bridge = image, "v1"
				if image == "appliance" {
					req.LoadBalancerID = "lb1"
				}
				current := 0
				routes := b.routes()
				ordinary := routes[vm]
				if image == "project-image" {
					routes["GET /api2/json/cluster/resources"] = say(`{"data":[{"type":"qemu","vmid":9000,"pool":"tp-p1"}]}`)
					ordinary = func(w http.ResponseWriter, _ *http.Request) {
						fmt.Fprintf(w, `{"data":{"name":%q,"scsi0":"local-zfs:vm-500-disk-0,size=20G","sshkeys":"old","net0":"virtio,bridge=old,firewall=1,rate=8"}}`, b.name)
					}
				}
				routes[vm] = func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("current") != "1" {
						ordinary(w, r)
						return
					}
					current++
					fmt.Fprint(w, `{"data":{"tags":"fl-s","net0":"virtio,bridge=v1,rate=119.20929"}}`)
				}
				s := b.service(t, routes)
				want := "virtio,bridge=v1,firewall=1"
				s.NetworkSpeeds = func(context.Context) (SpeedLookup, error) { return nil, nil }
				if managed {
					s.NetworkSpeeds = testSpeeds
					want += ",rate=11.920929"
				}
				row, err := s.CreateServer(t.Context(), req)
				if err != nil || len(b.configs) == 0 || b.configs[0].Get("net0") != want {
					t.Fatalf("config: %v, %v", b.configs, err)
				}
				if managed {
					if current != 1 || row.Data["pveNetworkSpeed"] != "1000" || row.Data["server"].(map[string]any)["networkMbps"] != 1000 {
						t.Fatal("readback must show the actual rate", current, row.Data)
					}
				} else if current != 0 || row.Data["pveNetworkSpeed"] != nil {
					t.Fatal("unexpected speed read", current, row.Data)
				}
			})
		}
	}
	b := &buildCluster{}
	cfg, published, err := runMediaInstall(t, b, false, testSpeeds)
	if !published || b.started != 1 || cfg.Str("net0") != "virtio,bridge=private,firewall=1,rate=11.920929" {
		t.Fatalf("ISO: %s, %v", cfg.Str("net0"), err)
	}
}

func TestNetworkSpeedResize(t *testing.T) {
	for _, tt := range []struct{ from, to, before, after string }{
		{"s", "large", "11.920929", "119.20929"}, {"large", "free", "119.20929", ""},
		{"large", "plain", "119.20929", ""}, {"plain", "other", "12", "12"},
		{"plain", "s", "", "11.920929"},
	} {
		t.Run(tt.from+"-"+tt.to, func(t *testing.T) {
			v, ctx := newOffOn(t)
			v.s.NetworkSpeeds = testSpeeds
			v.cfg = fmt.Sprintf(`{"cores":"1","memory":"512","tags":"fl-%s;other","net0":%q,"net1":%q}`, tt.from, nicWithRate(speedCard, tt.before), nicWithRate(speedCard, tt.before))
			if err := v.s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: tt.to, VCPUs: 2, RAMMb: 512}, 10, nil); err != nil {
				t.Fatal(err)
			}
			var cfg VMConfig
			if err := json.Unmarshal([]byte(v.cfg), &cfg); err != nil || cfg.Str("net0") != nicWithRate(speedCard, tt.after) || cfg.Str("net1") != cfg.Str("net0") ||
				!SameTags(cfg.Str("tags"), "fl-"+tt.to+";other") || strings.Join(v.calls, " ") != "keep shutdown config start served" {
				t.Fatal(v.cfg, v.calls, err)
			}
		})
	}
	v, ctx := newOffOn(t)
	v.s.NetworkSpeeds = testSpeeds
	v.cfg = fmt.Sprintf(`{"cores":"1","memory":"512","tags":"fl-s","net0":%q,"net1":%q,"net2":%q}`, speedCard+",rate=11.920929", speedCard, speedCard+",rate=11.920929")
	v.refuse = "first start"
	v.onRefusal = func() {
		var edited VMConfig
		if json.Unmarshal([]byte(v.cfg), &edited) != nil || observedSpeed(edited) != "1000" {
			t.Error("missing resized rates", v.cfg)
			return
		}
		edited["net0"] = strings.Replace(edited.Str("net0"), "mtu=1400", "mtu=1350", 1)
		edited["net2"] = speedCard + ",rate=9"
		raw, _ := json.Marshal(edited)
		v.cfg = string(raw)
	}
	err := v.s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: "large", VCPUs: 2, RAMMb: 512}, 10, nil)
	var cfg VMConfig
	if !errors.As(err, new(*ConflictError)) || v.status != "running" || json.Unmarshal([]byte(v.cfg), &cfg) != nil ||
		cfg.Str("net0") != strings.Replace(speedCard, "1400", "1350", 1)+",rate=11.920929" || cfg.Str("net1") != speedCard || cfg.Str("net2") != speedCard+",rate=9" {
		t.Fatalf("rollback: %s, %v", v.cfg, err)
	}
}

func TestNetworkSpeedReadFailureBeforeMutation(t *testing.T) {
	failure := errors.New("catalog unavailable")
	fail := func(context.Context) (SpeedLookup, error) { return nil, failure }
	b := &buildCluster{}
	s := b.service(t, nil)
	s.NetworkSpeeds = fail
	if _, err := s.CreateServer(t.Context(), buildReq); !errors.Is(err, failure) || b.clone != nil {
		t.Fatal(err, b.clone)
	}
	v, ctx := newOffOn(t)
	v.s.NetworkSpeeds = fail
	if err := v.s.ResizeServer(ctx, "p1", "101", ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, 10, nil); !errors.Is(err, failure) || len(v.calls) != 0 {
		t.Fatal(err, v.calls)
	}
	if _, err := s.NewNIC(ctx, "p1", "n1", 101, "virtio"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	s = &Service{NetworkSpeeds: func(context.Context) (SpeedLookup, error) { return nil, nil }} // no client: no read
	if got, err := s.NewNIC(ctx, "p1", "n1", 101, speedCard); err != nil || got != speedCard {
		t.Fatal(got, err)
	}
}

func TestNetworkSpeedInventory(t *testing.T) {
	cards := VMConfig{"net0": speedCard + ",rate=119.20929"}
	s, page := fakeVMInventoryService(t, []ClusterResource{
		{Type: "qemu", VMID: 101, Pool: "pc-p1", Node: "n1", Name: "one", Tags: "fl-s", Status: "stopped"},
		{Type: "qemu", VMID: 102, Pool: "pc-p1", Node: "n1", Name: "two", Tags: "proxcloud;fl-plain", Status: "stopped"},
	}, map[int]VMConfig{101: cards, 102: {"net0": speedCard + ",rate=11.920929"}})
	reads := 0
	s.NetworkSpeeds = func(ctx context.Context) (SpeedLookup, error) { reads++; return testSpeeds(ctx) }
	list := func(p *ServerSyncProvider) map[string]any {
		t.Helper()
		rows, err := p.List(t.Context())
		if err != nil || len(rows) != 2 {
			t.Fatalf("rows: %v, %v", rows, err)
		}
		var managed map[string]any
		for _, row := range rows {
			if row.ExternalID == "101" {
				managed = row.Data
			} else if row.Data["pveNetworkSpeed"] != nil || row.Data["server"].(map[string]any)["networkMbps"] != nil {
				t.Fatal("unmanaged card exposed", row.Data)
			}
		}
		return managed
	}
	full := s.ServerSyncProvider("r", "p1", nil)
	stored := list(full)
	minute := s.SampledServerProvider("r", "p1", page, map[string]*cloud.CloudResource{"101": {Data: stored}})
	if stored["pveNetworkSpeed"] != "1000" || stored["server"].(map[string]any)["networkMbps"] != 1000 ||
		!reflect.DeepEqual(stored, list(minute)) || !reflect.DeepEqual(stored, list(full)) || reads != 3 {
		t.Fatal(stored, reads)
	}
	s.NetworkSpeeds = func(context.Context) (SpeedLookup, error) { return nil, errors.New("read failed") }
	for _, p := range []*ServerSyncProvider{full, minute} {
		fresh := list(p)
		p.MergeCached(stored, fresh)
		if !reflect.DeepEqual(stored, fresh) {
			t.Fatal("failed lookup lost speed", fresh)
		}
	}
	s.NetworkSpeeds = nil
	fresh := list(full)
	full.MergeCached(stored, fresh)
	if fresh["pveNetworkSpeed"] != nil {
		t.Fatal("speed without policy", fresh)
	}
}

func TestNetworkSpeedRefresh(t *testing.T) {
	r := ClusterResource{VMID: 101, Node: "n1", Pool: "pc-p1", Status: "stopped", Tags: "fl-s"}
	fail := false
	_, c := fakePVE(t, fakeRoutes{"GET /api2/json/nodes/n1/qemu/101/config": func(w http.ResponseWriter, req *http.Request) {
		if fail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rate := "11.920929"
		if req.URL.Query().Get("current") == "1" {
			rate = "119.20929"
		}
		fmt.Fprintf(w, `{"data":{"tags":"fl-s","smbios1":"uuid=u","net0":"virtio,rate=%s"}}`, rate)
	}})
	s := &Service{C: c, PoolPrefix: "pc-", NetworkSpeeds: testSpeeds}
	stored := s.ReadServerData(t.Context(), r)
	stored[vmUUIDKey] = "u"
	s.StampNetworkSpeed(t.Context(), r, nil, stored)
	if stored["pveNetworkSpeed"] != "1000" || stored["server"].(map[string]any)["networkMbps"] != 1000 {
		t.Fatal("showed pending speed", stored)
	}
	fail = true
	for _, id := range []string{"u", "another"} {
		fresh := ServerData(r, nil, nil)
		fresh[vmUUIDKey] = id
		s.StampNetworkSpeed(t.Context(), r, stored, fresh)
		if (fresh["pveNetworkSpeed"] == "1000") != (id == "u") || (fresh["server"].(map[string]any)["networkMbps"] == 1000) != (id == "u") {
			t.Fatal(fresh)
		}
	}
}

// The minute pass reads the speeds once for all its projects. A failed read is tried again, and other lists read for themselves.
func TestNetworkSpeedsReadOncePerPass(t *testing.T) {
	s, page := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 101, Pool: "pc-p1", Node: "n1", Name: "one", Tags: "fl-s", Status: "stopped"}},
		map[int]VMConfig{101: {"net0": speedCard + ",rate=119.20929"}})
	reads := 0
	s.NetworkSpeeds = func(ctx context.Context) (SpeedLookup, error) {
		if reads++; reads == 1 {
			return nil, errors.New("read failed")
		}
		return testSpeeds(ctx)
	}
	list := func(ctx context.Context) any {
		t.Helper()
		rows, err := s.SampledServerProvider("r", "p1", page, nil).List(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows: %v, %v", rows, err)
		}
		return rows[0].Data["pveNetworkSpeed"]
	}
	pass := WithPassReads(t.Context())
	list(pass)
	for range 3 {
		if got := list(pass); got != "1000" {
			t.Fatalf("speed %v", got)
		}
	}
	if reads != 2 {
		t.Errorf("%d reads in a pass whose first one failed", reads)
	}
	list(t.Context())
	list(WithPassReads(t.Context()))
	if reads != 4 {
		t.Errorf("%d reads, a list of its own or the next pass took the old answer", reads)
	}
}
