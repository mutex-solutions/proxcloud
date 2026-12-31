//go:build integration

package project

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Two clusters have a storage profile of one name, on disks of another class. A database is held to the profile of the
// cluster its provider belongs to; a provider that belongs to none known is held to both, as before.
func TestDatabaseStorageClassOfItsOwnLocation(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, nil)
	profile := func(closed bool) pgdoc.M {
		p := pgdoc.M{"storages": pgdoc.M{"*": "store"}}
		if closed {
			p["dbaas"] = false
		}
		return pgdoc.M{"provider": "proxmox", "storageProfiles": pgdoc.M{"std": p}}
	}
	for id, cfg := range map[string]pgdoc.M{"loc-a": profile(false), "loc-b": profile(true)} {
		if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": id, "name": id, "type": externalservice.TypeCloud, "config": cfg}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.C("platformInstallation").InsertOne(ctx, pgdoc.M{"_id": "pi-a", "serviceId": "loc-a"}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))}
	for _, tc := range []struct {
		name    string
		cfg     map[string]any
		refused bool
	}{
		{"names A", map[string]any{"proxmoxServiceId": "loc-a"}, false},
		{"names B", map[string]any{"proxmoxServiceId": "loc-b"}, true},
		{"made by A's installation, whatever it names", map[string]any{"platformInstallationId": "pi-a", "proxmoxServiceId": "loc-b"}, false},
		// A's installation registered it, and a Remove left it to the operator, on the cluster it names since.
		{"let go by A's installation, names B", map[string]any{"platformInstallationId": "pi-a", "platformReplaced": true, "proxmoxServiceId": "loc-b"}, true},
		{"let go by A's installation, names A", map[string]any{"platformInstallationId": "pi-a", "platformReplaced": true, "proxmoxServiceId": "loc-a"}, false},
		{"let go by A's installation, names none", map[string]any{"platformInstallationId": "pi-a", "platformReplaced": true}, true},
		{"names none", map[string]any{}, true},
		{"names one that is gone", map[string]any{"proxmoxServiceId": "gone"}, true},
	} {
		tc.cfg["provider"] = "dbaas"
		msg := h.dbaasStorageRefusal(ctx, &externalservice.ExternalService{ID: "db", Config: tc.cfg}, "std")
		if (msg != "") != tc.refused || tc.refused && !strings.Contains(msg, "does not allow databases") {
			t.Errorf("%s: %q, refused %v", tc.name, msg, tc.refused)
		}
	}
}

func TestDatabasePlatformAddressesByLocation(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, nil)
	services := db.C("externalService")
	s := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	for _, id := range []string{"east", "west"} {
		if _, err := services.InsertOne(ctx, pgdoc.M{"_id": id, "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
			t.Fatal(err)
		}
		spec := pgdoc.M{"seed": pgdoc.M{"apiSources": []string{"192.0.2.30/32"}}, "network": pgdoc.M{"gateway": "192.0.2.1"}, "clusters": []pgdoc.M{{"metallbRange": "192.0.2.160-192.0.2.190"}}}
		if id == "east" {
			spec["objectStore"] = pgdoc.M{"enabled": true, "adminSources": []string{"192.0.2.20/32"}}
		}
		if _, err := db.C("platformInstallation").InsertOne(ctx, pgdoc.M{"_id": "pi-" + id, "serviceId": id, "spec": spec, "status": pgdoc.M{"phase": "ready"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := services.InsertOne(ctx, pgdoc.M{"_id": "shares", "config": pgdoc.M{"provider": "truenas", "proxmoxServiceId": "east", "snatSources": []string{"192.0.2.2"}}}); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.170"} {
		es := &externalservice.ExternalService{ID: "east", Config: pgdoc.M{"provider": "proxmox", "platformAccess": pgdoc.M{"cidrs": []any{address}}}}
		if err := s.NormalizePlatformAccess(ctx, es); err == nil {
			t.Fatalf("accepted %s", address)
		}
	}
	if err := s.FillPlatformAccess(ctx, func(context.Context, audit.AuditEvent) error { return errors.New("audit failed") }); err == nil {
		t.Fatal("import without audit")
	}
	var logged []string
	fill := func() {
		t.Helper()
		if err := s.FillPlatformAccess(ctx, func(_ context.Context, ev audit.AuditEvent) error {
			if ev.Changes[0].Field != "config.platformAccess" {
				t.Fatal(ev.Changes)
			}
			logged = append(logged, ev.ResourceID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	fill()
	h, a, project, provider, cr := readInvariantFixture("postgresql", 3, false)
	h.esSvc = s
	provider.Config["proxmoxServiceId"] = "west"
	check := func(want ...string) {
		t.Helper()
		if got, err := s.PlatformCIDRs(ctx, provider); err != nil || !slices.Equal(got, want) {
			t.Fatalf("addresses: %v, %v; want %v", got, err, want)
		}
	}
	check("192.0.2.30/32")
	provider.Config["platformInstallationId"] = "pi-east"
	check("192.0.2.20/32")
	for _, client := range []string{"192.0.2.10/32", "192.0.2.11/32"} {
		markDatabaseApplied(a.app)
		w := callReadInvariantAction(t, h, project, provider, cr, "SET_ALLOWED_CIDRS", map[string]any{"allowedCidrs": []any{client}})
		n := readInvariantValues(a.app)["network"].(map[string]any)
		if w.Code != 200 || !reflect.DeepEqual(n["clientAllowedCidrs"], []any{client}) || !reflect.DeepEqual(n["allowedCidrs"], []any{client, "192.0.2.20/32"}) {
			t.Fatalf("edit: %d %s, %v", w.Code, w.Body, n)
		}
	}
	// A Kubernetes provider that names no Proxmox goes by the one the cluster is on.
	kube := &externalservice.ExternalService{ID: "kube", Config: pgdoc.M{"provider": "kamaji", "cluster": map[string]any{}}}
	clusterAddresses := func(compute string, known bool, want ...string) {
		t.Helper()
		got, k, err := s.ClusterPlatformCIDRs(ctx, kube, compute)
		if err != nil || k != known || !slices.Equal(got, want) {
			t.Fatalf("cluster on %q: %v, %v, %v; want %v, %v", compute, got, k, err, want, known)
		}
	}
	clusterAddresses("", false)
	clusterAddresses("east", true, "192.0.2.20/32")
	clusterAddresses("west", true, "192.0.2.30/32")
	// A stored address that a later change made unusable is left out alone, and the provider's page says why.
	east := &externalservice.ExternalService{ID: "east", Config: pgdoc.M{"provider": "proxmox", "platformAccess": pgdoc.M{"enabled": true, "cidrs": []any{"192.0.2.20/32", "192.0.2.1/32"}}}}
	if _, err := services.SetByID(ctx, "east", pgdoc.M{"config.platformAccess": east.Config["platformAccess"]}, nil); err != nil {
		t.Fatal(err)
	}
	clusterAddresses("east", true, "192.0.2.20/32")
	if notes, err := s.PlatformAddressNotes(ctx, east); err != nil || len(notes) != 1 || !strings.Contains(notes[0], "192.0.2.1/32 overlaps") {
		t.Fatalf("notes: %v, %v", notes, err)
	}
	for _, block := range []pgdoc.M{{"enabled": false, "cidrs": []string{"192.0.2.20/32"}}, {"enabled": true, "cidrs": []string{}}} {
		if _, err := services.SetByID(ctx, "east", pgdoc.M{"config.platformAccess": block}, nil); err != nil {
			t.Fatal(err)
		}
		fill()
		check()
	}
	slices.Sort(logged)
	if !slices.Equal(logged, []string{"east", "west"}) {
		t.Fatalf("imports audited: %v", logged)
	}
	for _, id := range []string{"west", "svc"} { // svc: the provider serverJobDB seeds
		if _, err := services.DeleteByID(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	clusterAddresses("", true) // the only Proxmox is taken; its list was cleared above
	if _, err := services.SetByID(ctx, "east", pgdoc.M{"config.platformAccess": pgdoc.M{"enabled": true, "cidrs": []string{"192.0.2.20/32"}}}, nil); err != nil {
		t.Fatal(err)
	}
	clusterAddresses("", true, "192.0.2.20/32")
}
