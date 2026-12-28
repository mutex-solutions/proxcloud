package pve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	esxiContentPath = "GET /api2/json/nodes/one/storage/source/content"
	esxiMetaPath    = "GET /api2/json/nodes/one/storage/source/import-metadata"
	esxiEFI         = "source:ha-datacenter/lab-vmfs/old/guest.vmx"
	esxiBIOS        = "source:ha-datacenter/lab-vmfs/other/other.vmx"
)

func esxiFixtures(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile("testdata/esxi/responses.json")
	if err != nil {
		t.Fatal(err)
	}
	var replies map[string]json.RawMessage
	if err := json.Unmarshal(b, &replies); err != nil {
		t.Fatal(err)
	}
	return replies
}

func esxiClient(t *testing.T, volume string, list, meta json.RawMessage) *Client {
	t.Helper()
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		esxiContentPath: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("content") != "import" {
				t.Error(r.URL)
			}
			w.Write(list)
		},
		esxiMetaPath: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("volume") != strings.TrimPrefix(volume, "source:") {
				t.Error(r.URL)
			}
			if meta == nil {
				w.WriteHeader(503)
			}
			w.Write(meta)
		},
	})
	return c
}

func TestESXiVM(t *testing.T) {
	f := esxiFixtures(t)
	ctx := t.Context()
	c := esxiClient(t, esxiEFI, f["content"], f["off"])
	for _, pair := range [][2]string{{"one/other", "source"}, {"one", "source/other"}} {
		if _, err := c.ListESXiVMs(ctx, pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "invalid ESXi node or store") {
			t.Fatalf("invalid request %v: %v", pair, err)
		}
	}
	entries, err := c.ListESXiVMs(ctx, "one", "source")
	if err != nil || !slices.Equal(entries, []ESXiEntry{{esxiEFI, "Example VM"}, {esxiBIOS, "Other VM"}}) {
		t.Fatalf("recorded inventory: %+v, %v", entries, err)
	}
	vm, err := c.ReadESXiVM(ctx, "one", esxiEFI)
	if err != nil {
		t.Fatal(err)
	}
	want := []ESXiDisk{
		{"source:ha-datacenter/lab-vmfs/old/system.vmdk", 16 << 30}, // SATA
		{"source:ha-datacenter/lab-vmfs/data + 1/data.vmdk", 8 << 30},
		{"source:ha-datacenter/lab-vmfs/old/fast.vmdk", 2 << 30}, // NVMe presented as scsi1
	}
	if vm.Name != "Example VM" || vm.Volume != esxiEFI || vm.UUID != "2b1a4d56-4d3c-6f5e-7081-92a3b4c5d6e7" ||
		vm.VCPUs != 6 || vm.MemoryMiB != 8192 || vm.Firmware != "uefi" || vm.OSType != "l26" || vm.SCSIHW != "pvscsi" ||
		!slices.Equal(vm.Disks, want) || len(vm.NICs) != 2 || vm.NICs["net0"] != (ESXiNIC{"vmxnet3", "00:50:56:2a:00:01"}) ||
		vm.NICs["net2"] != (ESXiNIC{"e1000", "00:50:56:2a:00:02"}) || len(vm.Warnings) != 3 ||
		vm.Warnings[2] != (ESXiWarning{"nvme-unsupported", "nvme0:0", "fast.vmdk"}) {
		t.Fatalf("wrong EFI metadata: %+v", vm)
	}
	if r, err := c.ReadESXiPower(ctx, "one", vm); err != nil || r.Power != ESXiOff {
		t.Fatalf("off with other warnings: %+v, %v", r, err)
	}
	c = esxiClient(t, esxiBIOS, f["content"], f["bios"])
	vm, err = c.ReadESXiVM(ctx, "one", esxiBIOS)
	if err != nil || vm.Name != "Other VM" || vm.UUID != "0fa54d56-e834-c871-bfcf-34ad80793290" ||
		vm.Firmware != "bios" || vm.VCPUs != 1 || vm.MemoryMiB != 2048 ||
		!slices.Equal(vm.Disks, []ESXiDisk{{"source:ha-datacenter/lab-vmfs/other/other.vmdk", 4 << 30}}) {
		t.Fatalf("BIOS metadata: %+v, %v", vm, err)
	}
	for _, state := range []string{"running", "suspended"} {
		c = esxiClient(t, esxiBIOS, f["content"], f[state])
		if r, err := c.ReadESXiPower(ctx, "one", vm); err != nil || r.Power != ESXiOn {
			t.Fatalf("%s: %+v, %v", state, r, err)
		}
	}
	c = esxiClient(t, esxiBIOS, f["content"], f["child"])
	if r, err := c.ReadESXiPower(ctx, "one", vm); r.Power != ESXiUnknown || err == nil || !strings.Contains(err.Error(), "consolidate") {
		t.Fatalf("snapshot child: %+v, %v", r, err)
	}
}

func TestESXiSameNameAcrossDatacenters(t *testing.T) {
	f := esxiFixtures(t)
	// Made up: the standalone host has only ha-datacenter. Change copies of
	// the replies to give the BIOS VM the EFI VM's name in another datacenter.
	const dc = "Another + DC"
	other := strings.Replace(esxiBIOS, "ha-datacenter", dc, 1)
	list := strings.NewReplacer(esxiBIOS, other, `"Other VM"`, `"Example VM"`).Replace(string(f["content"]))
	meta := strings.ReplaceAll(string(f["bios"]), "ha-datacenter", dc)
	c := esxiClient(t, other, []byte(list), []byte(meta))
	entries, err := c.ListESXiVMs(t.Context(), "one", "source")
	if err != nil || !slices.Equal(entries, []ESXiEntry{{esxiEFI, "Example VM"}, {other, "Example VM"}}) {
		t.Fatalf("same name across datacenters: %+v, %v", entries, err)
	}
	if vm, err := c.ReadESXiVM(t.Context(), "one", other); err != nil || vm.ESXiEntry != entries[1] {
		t.Fatalf("select by VMX path: %+v, %v", vm, err)
	}
}

func TestESXiRecordedRefusals(t *testing.T) {
	f := esxiFixtures(t)
	for _, tc := range []struct{ list, meta, volume, previously, reason string }{
		{"missing", "missing-meta", esxiEFI, "off", "not listed"},
		// The visible VM has the hidden BIOS VM's name, but a different VMX.
		// No separate hidden-VM metadata was saved; even a stale off reply must not count.
		{"same-name", "bios", esxiBIOS, "bios", "not listed"},
		{"content", "off-never-started", esxiEFI, "off", "start it once in VMware"},
		{"content", "bios-never-started", esxiBIOS, "bios", "start it once in VMware"},
	} {
		t.Run(tc.list+"/"+tc.meta, func(t *testing.T) {
			ctx := t.Context()
			vm, err := esxiClient(t, tc.volume, f["content"], f[tc.previously]).ReadESXiVM(ctx, "one", tc.volume)
			if err != nil {
				t.Fatal(err)
			}
			c := esxiClient(t, tc.volume, f[tc.list], f[tc.meta])
			if _, err := c.ReadESXiVM(ctx, "one", tc.volume); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("initial selection: want %q error, got %v", tc.reason, err)
			}
			if r, err := c.ReadESXiPower(ctx, "one", vm); r.Power != ESXiUnknown || err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("power recheck: %+v, %v", r, err)
			}
		})
	}
}

func TestESXiUnknown(t *testing.T) {
	f := esxiFixtures(t)
	ctx := t.Context()
	vm, err := esxiClient(t, esxiEFI, f["content"], f["off"]).ReadESXiVM(ctx, "one", esxiEFI)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := strings.Replace(string(f["off"]), `"warnings":`, `"warnings":[{"type":"guest-is-running"}],"warnings":`, 1)
	for _, tc := range []struct {
		name       string
		list, meta json.RawMessage
	}{
		{"conflicting warnings", f["content"], []byte(duplicate)},
		{"ambiguous VMX", []byte(strings.Replace(string(f["content"]), esxiBIOS, esxiEFI, 1)), f["off"]},
		{"not VMX", []byte(strings.Replace(string(f["content"]), `"vmx"`, `"raw"`, 1)), f["off"]},
		{"skipped VM with stale off metadata", []byte(`{"data":[]}`), f["off"]},
		{"no list", []byte(`{"data":null}`), f["off"]},
		{"metadata unavailable", f["content"], nil},
		{"null metadata", f["content"], []byte(`{"data":null}`)},
		{"replacement is running", f["content"], f["running"]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := esxiClient(t, esxiEFI, tc.list, tc.meta)
			if r, err := c.ReadESXiPower(ctx, "one", vm); r.Power != ESXiUnknown || err == nil {
				t.Fatalf("got %+v, %v", r, err)
			}
		})
	}
}

func TestESXiMetadataChanges(t *testing.T) {
	f := esxiFixtures(t)
	ctx := t.Context()
	vm, err := esxiClient(t, esxiEFI, f["content"], f["off"]).ReadESXiVM(ctx, "one", esxiEFI)
	if err != nil {
		t.Fatal(err)
	}
	var m, cfg, disks, disk map[string]any
	check := func(name string, valid bool, want ESXiPower, change func()) {
		t.Run(name, func(t *testing.T) {
			var env struct {
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(f["off"], &env); err != nil {
				t.Fatal(err)
			}
			m = env.Data
			cfg, disks = m["create-args"].(map[string]any), m["disks"].(map[string]any)
			disk = disks["scsi0"].(map[string]any)
			change()
			meta, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			c := esxiClient(t, esxiEFI, f["content"], meta)
			if got, err := c.ReadESXiVM(ctx, "one", esxiEFI); (err == nil) != valid {
				t.Fatalf("initial selection: %+v, %v", got, err)
			}
			r, err := c.ReadESXiPower(ctx, "one", vm)
			if r.Power != want || (err != nil) != (want == ESXiUnknown) {
				t.Fatalf("recheck: %+v, %v", r, err)
			}
		})
	}
	check("extra keys", true, ESXiOff, func() { m["new"], cfg["new"], disk["new"] = true, 42, "extra" })
	check("running after other warnings", true, ESXiOn, func() {
		m["warnings"] = append(m["warnings"].([]any), map[string]string{"type": "guest-is-running"})
	})
	check("other UUID", true, ESXiUnknown, func() { cfg["smbios1"] = "uuid=11234567-89ab-cdef-0123-456789abcdef" })
	check("disk order", true, ESXiUnknown, func() { cfg["boot"] = "order=ide0;scsi0;sata0;scsi1" })
	check("disk path", true, ESXiUnknown, func() { disk["volid"] = "source:ha-datacenter/lab-vmfs/data + 1/moved.vmdk" })
	check("size", true, ESXiUnknown, func() { disk["size"] = 8<<30 + 1 })
	check("skipped disk", true, ESXiUnknown, func() {
		delete(disks, "sata0")
		cfg["boot"] = "order=ide0;scsi0;scsi1"
	})
	check("extra disk", true, ESXiUnknown, func() {
		disks["sata1"] = map[string]any{"volid": "source:ha-datacenter/lab-vmfs/data + 1/new.vmdk", "size": 1 << 30}
		cfg["boot"] = "order=ide0;sata0;sata1;scsi0;scsi1"
	})
	check("no UUID", false, ESXiUnknown, func() { delete(cfg, "smbios1") })
	check("zero UUID", false, ESXiUnknown, func() { cfg["smbios1"] = "uuid=00000000-0000-0000-0000-000000000000" })
	check("missing size", false, ESXiUnknown, func() { delete(disk, "size") })
	check("zero size", false, ESXiUnknown, func() { disk["size"] = 0 })
	check("negative size", false, ESXiUnknown, func() { disk["size"] = -1 })
	check("missing disk", false, ESXiUnknown, func() { delete(disks, "scsi0") })
	check("missing order", false, ESXiUnknown, func() { delete(cfg, "boot") })
	check("disk outside order", false, ESXiUnknown, func() { cfg["boot"] = "order=ide0;sata0;scsi1" })
	check("duplicate slot", false, ESXiUnknown, func() { cfg["boot"] = "order=ide0;sata0;scsi0;scsi0;scsi1" })
	check("duplicate disk", false, ESXiUnknown, func() { disks["sata0"] = disk })
	check("other store", false, ESXiUnknown, func() { disk["volid"] = "foreign:ha-datacenter/lab-vmfs/data + 1/data.vmdk" })
	check("invalid path", false, ESXiUnknown, func() { disk["volid"] = "source:ha-datacenter/lab-vmfs/../other/data.vmdk" })
	check("wrong source", false, ESXiUnknown, func() { m["source"] = "dir" })
	check("wrong type", false, ESXiUnknown, func() { m["type"] = "other" })
	check("EFI volume", false, ESXiUnknown, func() { disks["efidisk0"] = disk })
	check("missing firmware", false, ESXiUnknown, func() { delete(cfg, "bios") })
	check("missing warnings", false, ESXiUnknown, func() { delete(m, "warnings") })
	check("bad warning", false, ESXiUnknown, func() { m["warnings"] = []any{nil} })
	check("unrecognized warning", false, ESXiUnknown, func() { m["warnings"] = []any{map[string]string{"type": "guest-is-suspended"}} })
	check("unresolved NVMe", false, ESXiUnknown, func() {
		delete(disks, "scsi1")
		cfg["boot"] = "order=ide0;sata0;scsi0"
	})
	check("unresolved NVMe with same filename on another datastore", false, ESXiUnknown, func() {
		delete(disks, "scsi1")
		cfg["boot"] = "order=ide0;sata0;scsi0"
		m["warnings"].([]any)[2].(map[string]any)["value"] = "/vmfs/volumes/missing/other/data.vmdk"
	})
	check("NVMe in a different VMX subdirectory", false, ESXiUnknown, func() {
		m["warnings"].([]any)[2].(map[string]any)["value"] = "other/fast.vmdk"
	})
}

func TestESXiDiskCount(t *testing.T) {
	for _, n := range []int{0, 16, 17, 1000} {
		disks := make(map[string]json.RawMessage)
		var order []string
		for i := range n {
			slot := fmt.Sprintf("scsi%d", i)
			order = append(order, slot)
			disks[slot] = json.RawMessage(fmt.Sprintf(`{"volid":"source:dc/data/%s.vmdk","size":1024}`, slot))
		}
		got, err := esxiDisks("source", VMConfig{"boot": "order=" + strings.Join(order, ";")}, disks)
		if n == 16 {
			if err != nil || len(got) != 16 || got[10].Volume != "source:dc/data/scsi10.vmdk" {
				t.Fatalf("16 disks: %+v, %v", got, err)
			}
		} else if err == nil || len(got) != 0 {
			t.Fatalf("accepted %d disks out of %d", len(got), n)
		}
	}
}

func TestESXiStoreError(t *testing.T) {
	for _, reason := range []string{"Failed to verify certificate", "failed to login due to an incorrect username or password", ""} {
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			esxiContentPath: func(w http.ResponseWriter, _ *http.Request) {
				if reason != "" {
					w.WriteHeader(500)
					fmt.Fprintf(w, `{"data":null,"errors":{"storage":%q}}`, reason)
					return
				}
				reply(w, []ESXiEntry{})
			},
		})
		entries, err := c.ListESXiVMs(t.Context(), "one", "source")
		var ae *APIError
		if reason == "" {
			if err != nil || len(entries) != 0 {
				t.Fatalf("empty list: %+v, %v", entries, err)
			}
		} else if !errors.As(err, &ae) || !strings.Contains(err.Error(), reason) {
			t.Fatalf("lost store error %q: %v", reason, err)
		}
	}
}

func TestESXiNodeCache(t *testing.T) {
	f := esxiFixtures(t)
	var lists, reads atomic.Int32
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		esxiContentPath: func(w http.ResponseWriter, _ *http.Request) { lists.Add(1); w.Write(f["content"]) },
		esxiMetaPath:    func(w http.ResponseWriter, _ *http.Request) { reads.Add(1); w.Write(f["bios"]) },
		"GET /api2/json/nodes/two/storage/source/content":         func(w http.ResponseWriter, _ *http.Request) { w.Write(f["content"]) },
		"GET /api2/json/nodes/two/storage/source/import-metadata": func(w http.ResponseWriter, _ *http.Request) { w.Write(f["running"]) },
	})
	ctx := WithPassReads(t.Context())
	vm, err := c.ReadESXiVM(ctx, "one", esxiBIOS)
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.ReadESXiPower(ctx, "one", vm)
	if err != nil || first.Power != ESXiOff || first.Node != "one" || first.StartedAt.IsZero() || first.FinishedAt.Before(first.StartedAt) {
		t.Fatalf("first: %+v, %v", first, err)
	}
	other, err := c.ReadESXiPower(ctx, "two", vm)
	if err != nil || other.Power != ESXiOn || other.Node != "two" {
		t.Fatalf("other node: %+v, %v", other, err)
	}
	second, err := c.ReadESXiPower(ctx, "one", vm)
	if err != nil || second.Power != ESXiOff || lists.Load() != 3 || reads.Load() != 3 {
		t.Fatalf("second: %+v, %v, requests %d/%d", second, err, lists.Load(), reads.Load())
	}
	// The lab still reported off six seconds after powering on. The required
	// gap must exclude time spent inside either request.
	first.StartedAt = first.FinishedAt.Add(-5 * time.Second)
	for _, gap := range []time.Duration{0, 6 * time.Second, 31 * time.Second, 60*time.Second - time.Nanosecond} {
		second.StartedAt = first.FinishedAt.Add(gap)
		second.FinishedAt = second.StartedAt.Add(2 * time.Second)
		if second.ConfirmsOff(first) {
			t.Fatalf("confirmed off with only %v between reads", gap)
		}
	}
	second.StartedAt = first.FinishedAt.Add(60 * time.Second)
	second.FinishedAt = second.StartedAt.Add(2 * time.Second)
	if !second.ConfirmsOff(first) {
		t.Fatal("rejected matching off readings outside the cache")
	}
	for key, change := range map[string]func(*ESXiReading){
		"node":          func(r *ESXiReading) { r.Node = "two" },
		"seen":          func(r *ESXiReading) { r.Seen = "changed" },
		"on":            func(r *ESXiReading) { r.Power = ESXiOn },
		"unknown":       func(r *ESXiReading) { r.Power = ESXiUnknown },
		"missing start": func(r *ESXiReading) { r.StartedAt = time.Time{} },
		"missing end":   func(r *ESXiReading) { r.FinishedAt = time.Time{} },
	} {
		a, b := first, second
		change(&a)
		change(&b)
		if second.ConfirmsOff(a) || b.ConfirmsOff(first) {
			t.Errorf("accepted changed %s", key)
		}
	}
}
