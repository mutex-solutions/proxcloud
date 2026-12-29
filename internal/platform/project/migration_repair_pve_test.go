package project

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	inspectOK = `{"version":1,"os":"linux","bootDisk":0,"clean":true,"cloudInit":true,"agentInstalled":false,"nics":[{"name":"ens33","addresses":["192.0.2.12"]}]}`
	repairOK  = `{"version":1,"os":"linux","agent":"firstBoot"}`
)

func TestMigrationRepairPlan(t *testing.T) {
	m := Migration{ServiceID: "svc"}
	cfg := map[string]any{}
	es := &externalservice.ExternalService{Config: map[string]any{"migration": cfg}}
	if err := m.planRepair(es, nil); err != nil || m.Repair.Status != "skipped" {
		t.Fatal(m.Repair, err)
	}
	n := MigrationNetwork{Address: "192.0.2.9", Prefix: 24, Gateway: "192.0.2.1"}
	cfg["toolISO"] = "tools.iso"
	if m.planRepair(es, &n) == nil {
		t.Fatal("accepted unpinned repair")
	}
	cfg["toolISOSHA256"] = strings.Repeat("ff", 32)
	if m.planRepair(es, nil) == nil {
		t.Fatal("accepted missing network")
	}
	if err := m.planRepair(es, &n); err != nil || m.Repair.Network.MAC == "" || m.Repair.Network.DNS == nil || m.Repair.ISO != "local:iso/tools.iso" {
		t.Fatal(m.Repair, err)
	}
	n.DNS = []string{"192.0.2.53"}
	if err := m.planRepair(es, &n); err != nil {
		t.Fatal(err)
	}
	n.DNS[0] = "192.0.2.54"
	if m.Repair.Network.DNS[0] != "192.0.2.53" {
		t.Fatal("network plan changed with the request")
	}
	for _, edit := range []func(*MigrationNetwork){
		func(n *MigrationNetwork) { n.MAC = "01:00:00:00:00:01" },
		func(n *MigrationNetwork) { n.MAC = "00:00:00:00:00:00" },
		func(n *MigrationNetwork) { n.Address = "192.0.2.255" },
		func(n *MigrationNetwork) { n.Address = "192.0.2.0" },
		func(n *MigrationNetwork) { n.Gateway = n.Address },
		func(n *MigrationNetwork) { n.Gateway = "192.0.2.255" },
		func(n *MigrationNetwork) { n.Gateway = "192.0.3.1" },
		func(n *MigrationNetwork) { n.Prefix = 31 },
		func(n *MigrationNetwork) { n.DNS = []string{"bad"} },
		func(n *MigrationNetwork) { n.DNS = []string{"::1"} },
		func(n *MigrationNetwork) { n.DNS = []string{"192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"} },
	} {
		bad := n
		edit(&bad)
		if m.planRepair(es, &bad) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for _, name := range []string{"../foo.iso", "tools.raw", "foo,media=cdrom.iso", "other:iso/foo.iso"} {
		cfg["toolISO"] = name
		if m.planRepair(es, &n) == nil {
			t.Fatalf("accepted %q", name)
		}
	}
}

func TestMigrationMountedISO(t *testing.T) {
	root := t.TempDir()
	disk := []byte("test image")
	if err := os.WriteFile(filepath.Join(root, "tools.iso"), disk, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(disk)
	r := migrationRepair{SHA256: hex.EncodeToString(sum[:])}
	size := int64(len(disk))
	if err := r.verifyFile(t.Context(), root, "tools.iso", size); err != nil {
		t.Fatal(err)
	}
	if r.verifyFile(t.Context(), root, "tools.iso", size+1) == nil || r.verifyFile(t.Context(), root, "missing.iso", size) == nil {
		t.Fatal("accepted wrong file")
	}
	r.SHA256 = strings.Repeat("0", 64)
	if r.verifyFile(t.Context(), root, "tools.iso", size) == nil {
		t.Fatal("accepted wrong digest")
	}
}

func TestMigrationRepairRejectsMissingNetworkConfiguration(t *testing.T) {
	r := migrationRepair{Status: "inspect"}
	out := strings.Replace(inspectOK, `[{"name":"ens33","addresses":["192.0.2.12"]}]`, `[]`, 1)
	reason := r.answer(0, out)
	for _, want := range []string{"no network card configuration", "start it once with one network card", "import it as an image instead"} {
		if !strings.Contains(reason, want) {
			t.Errorf("missing %q in %q", want, reason)
		}
	}
	if r.Status != "inspect" {
		t.Fatalf("accepted a disk without network card configuration: %s", r.Status)
	}
}

func TestMigrationToolContract(t *testing.T) {
	for _, tc := range []struct{ old, bad string }{
		{`"version":1`, `"version":1,"version":1`},
		{`"version":1`, `"version":2`},
		{`"version":1`, `"Version":1`},
		{`"version":1`, `"version":1,"extra":false`},
		{`"cloudInit":true,`, ``},
		{`"clean":true`, `"clean":false`},
		{`"bootDisk":0`, `"bootDisk":null`},
		{`"bootDisk":0`, `"bootDisk":1`},
		{`"agentInstalled":false`, `"agentInstalled":null`},
		{`"ens33"`, `"bad name"`},
		{`"ens33"`, `"ens33","name":"ens33"`},
		{`"ens33"`, `"ens33","extra":0`},
		{`["192.0.2.12"]`, `null`},
		{`"192.0.2.12"`, `"::1"`},
		{`"192.0.2.12"`, strings.Repeat(`"192.0.2.12",`, 16) + `"192.0.2.12"`},
	} {
		r := migrationRepair{Status: "inspect"}
		out := strings.Replace(inspectOK, tc.old, tc.bad, 1)
		if r.answer(0, out) == "" || r.Status != "inspect" {
			t.Errorf("accepted %s", out)
		}
	}
	for _, out := range []string{repairOK + "{}", repairOK + strings.Repeat(" ", 65537-len(repairOK)), `{"version":1,"os":"windows","agent":"installed"}`, `{"version":1,"os":"linux","agent":"unknown"}`, `{"version":1,"os":"linux","agent":"installed","agent":"absent"}`} {
		r := migrationRepair{Status: "repair"}
		if r.answer(0, out) == "" || r.Status != "repair" {
			t.Errorf("accepted %q", out[:min(len(out), 90)])
		}
	}
	for _, agent := range []string{"firstBoot", "installed", "absent"} {
		r := migrationRepair{Status: "repair"}
		out := strings.Replace(repairOK, "firstBoot", agent, 1)
		if reason := r.answer(0, out+strings.Repeat(" ", 65536-len(out))); reason != "" || r.Agent != agent || r.Status != "repaired" {
			t.Fatal(reason, r)
		}
	}
	for _, code := range []string{
		"verify", "verify-os", "verify-boot", "verify-write", "verify-grub", "verify-default", "verify-menu",
		"verify-initrd", "verify-list", "verify-kernel", "verify-blk", "verify-net", "verify-pci",
	} {
		r := migrationRepair{Status: "repair"}
		out := `{"version":1,"error":"` + code + `"}`
		if got := r.answer(4, out); got != "The repair CD reported an error: "+code || r.Status != "repair" {
			t.Errorf("%s: %s", code, got)
		}
		if got := r.answer(3, out); got != "The repair CD returned an invalid answer" {
			t.Errorf("wrong exit for %s: %s", code, got)
		}
	}
	r := migrationRepair{Status: "repair"}
	if got := r.answer(4, `{"version":1,"error":"verify-private"}`); got != "The repair CD returned an invalid answer" {
		t.Fatal(got)
	}
	for _, code := range []int{0, 2, 3, 4, 5} {
		r := migrationRepair{Status: "repair"}
		if reason := r.answer(code, `{"version":1,"error":"dirty"}`); reason == "" || strings.Contains(reason, "dirty") != (code == 3) {
			t.Fatal(code, reason)
		}
	}
}
