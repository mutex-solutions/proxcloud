package dbaas

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const clientIP = "192.0.2.10/32"
const portalIP = "192.0.2.20/32"

func TestDatabasePlatformAccess(t *testing.T) {
	cfg := testConfig()
	for engine, offer := range cfg.Engines {
		spec := testSpec(engine, offer.Default)
		spec.AllowedCIDRs, spec.PlatformCIDRs = []string{clientIP}, []string{clientIP, portalIP}
		n := BuildValues(cfg, spec)["network"].(map[string]any)
		if !reflect.DeepEqual(n["allowedCidrs"], []any{clientIP, portalIP}) || !reflect.DeepEqual(ClientAllowedCIDRs(n), []any{clientIP}) {
			t.Fatalf("%s: %v", engine, n)
		}
		spec.AllowedCIDRs = nil
		n = BuildValues(cfg, spec)["network"].(map[string]any)
		if !reflect.DeepEqual(n["allowedCidrs"], []any{}) || !reflect.DeepEqual(ClientAllowedCIDRs(n), []any{}) {
			t.Fatalf("%s restricted an open service: %v", engine, n)
		}
	}
}

func TestPlatformAccessSyncAndSystemImage(t *testing.T) {
	s, api, app, spec := oldDatabase(t)
	ctx := t.Context()
	network := appValues(app)["network"].(map[string]any)
	delete(network, "clientAllowedCidrs") // legacy database
	network["allowedCidrs"] = []any{clientIP}
	provider := s.SyncProvider("r", spec.ProjectID)
	provider.PlatformCIDRs = []string{portalIP}
	read := func() map[string]any {
		t.Helper()
		rows, err := provider.List(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("list: %d rows, %v", len(rows), err)
		}
		return rows[0].Data["database"].(map[string]any)
	}
	applied := func() {
		markApplied(api, spec.ID)
		app["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"}
	}
	read() // compared source is still the previous one
	applied()
	app["operation"] = map[string]any{"sync": map[string]any{}}
	read()
	delete(app, "operation")
	app["status"].(map[string]any)["operationState"] = map[string]any{"phase": "Running"}
	read()
	if len(api.ops) != 0 || network["clientAllowedCidrs"] != nil {
		t.Fatalf("changed a busy application: %v, %v", api.ops, network)
	}
	applied()
	row := read()
	if reason := digStr(row, "platform_access", "reason"); !strings.Contains(reason, "Configured") || strings.Contains(reason, "Always allowed") {
		t.Fatalf("the Service may not have applied the configured list yet: %q", reason)
	}
	if !reflect.DeepEqual(row["allowed_cidrs"], []any{clientIP}) || !reflect.DeepEqual(dig(row, "platform_access", "cidrs"), []string{portalIP}) ||
		!reflect.DeepEqual(network["allowedCidrs"], []any{clientIP, portalIP}) {
		t.Fatalf("network %v, database %v", network, row)
	}
	applied()
	read()
	if !slices.Equal(api.ops, []string{"ranges:" + spec.ID}) || digStr(app, "spec", "source", "targetRevision") != "0.5.3" {
		t.Fatalf("unexpected write or pin change: %v", api.ops)
	}
	// The check still needs the writer and its credentials. Model the source filter at the dial boundary.
	check := s.textOrder
	s.textOrder = func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, name, version string) ([]string, time.Time, error) {
		if !slices.Contains(network["allowedCidrs"].([]any), any(portalIP)) {
			return nil, time.Time{}, &net.OpError{Op: "dial", Err: errors.New("timed out")}
		}
		return check(ctx, conn, roots, name, version)
	}
	provider.PlatformCIDRs = []string{"192.0.2.21/32"}
	read()
	if !reflect.DeepEqual(network["allowedCidrs"], []any{clientIP, "192.0.2.21/32"}) {
		t.Fatalf("removed address stayed: %v", network)
	}
	applied()
	provider.PlatformCIDRs = []string{}
	read()
	if !reflect.DeepEqual(network["allowedCidrs"], []any{clientIP}) {
		t.Fatalf("off: %v", network)
	}
	applied()
	if err := s.UpdateSystemImage(ctx, spec.ProjectID, spec.ID); !isConflict(err) || !strings.Contains(err.Error(), unreachableDatabase) {
		t.Fatalf("missing portal: %v", err)
	}
	provider.PlatformCIDRs = []string{portalIP}
	read()
	applied()
	if err := s.UpdateSystemImage(ctx, spec.ProjectID, spec.ID); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformAccessOpenAndRestore(t *testing.T) {
	s, api, app, spec := oldDatabase(t)
	n := appValues(app)["network"].(map[string]any)
	SetAllowedCIDRs(n, []any{}, nil)
	markApplied(api, spec.ID)
	p := s.SyncProvider("r", spec.ProjectID)
	p.PlatformCIDRs = []string{portalIP}
	if _, err := p.List(t.Context()); err != nil || len(api.ops) != 0 || !reflect.DeepEqual(n["allowedCidrs"], []any{}) {
		t.Fatalf("open: %v, %v, %v", n, api.ops, err)
	}
	SetAllowedCIDRs(n, []any{clientIP}, []string{"192.0.2.21/32"})
	target := testSpec(EnginePostgreSQL, "17")
	target.ID, target.RestoreFrom = "pc-d-00000002", &RestoreSource{SourceID: spec.ID}
	target.AllowedCIDRs, target.PlatformCIDRs = []string{clientIP}, []string{portalIP}
	data, err := s.CreateDatabase(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	copy := api.apps[key("argocd", target.ID)]
	if !reflect.DeepEqual(dig(data, "database", "allowed_cidrs"), []any{clientIP}) ||
		!reflect.DeepEqual(dig(appValues(copy), "network", "allowedCidrs"), []any{clientIP, portalIP}) {
		t.Fatalf("restored database: %v", data)
	}
}

func TestRestoreChecksReviewedCustomerCIDRs(t *testing.T) {
	cfg, target, app := postgresSourceFixture("pc-d-00000001", "17")
	svc := NewWithAPI(&restoreReadAPI{app: app}, cfg, "svc")
	network := appValues(app)["network"].(map[string]any)
	check := func(want error) {
		t.Helper()
		ok, err := svc.CheckRestoreSource(t.Context(), "svc", target, "")
		if ok != (want == nil) || !errors.Is(err, want) {
			t.Fatalf("restore %v from %v: ok=%t err=%v, want %v", target.AllowedCIDRs, network, ok, err, want)
		}
	}
	target.RestoreFrom.MatchAllowedCIDRs = true
	target.AllowedCIDRs = []string{clientIP}
	SetAllowedCIDRs(network, []any{clientIP}, []string{portalIP})
	check(nil) // ignore the extra maintenance address
	SetAllowedCIDRs(network, []any{"192.0.2.11/32"}, []string{portalIP})
	check(ErrRestoreCIDRsChanged)
	target.RestoreFrom.MatchAllowedCIDRs = false
	check(nil) // explicit replacement
	target.RestoreFrom.MatchAllowedCIDRs = true
	target.AllowedCIDRs = nil
	check(ErrRestoreCIDRsChanged) // the reviewed list was open
	delete(network, "clientAllowedCidrs")
	network["allowedCidrs"] = []any{}
	check(nil) // legacy open source
}

func TestPlatformAccessChangesOnlyServices(t *testing.T) {
	spec := testSpec(EnginePostgreSQL, "17")
	spec.Replicas, spec.ReadEndpoint, spec.AllowedCIDRs = 3, true, []string{clientIP}
	before := renderChart(t, BuildValues(testConfig(), spec))
	spec.PlatformCIDRs = []string{portalIP}
	after := renderChart(t, BuildValues(testConfig(), spec))
	changed := 0
	for _, obj := range after {
		if obj["kind"] != "Service" || digStr(obj, "spec", "type") != "LoadBalancer" {
			continue
		}
		if got := dig(obj, "spec", "loadBalancerSourceRanges"); !reflect.DeepEqual(got, []any{clientIP, portalIP}) {
			t.Fatalf("service ranges: %v", got)
		}
		obj["spec"].(map[string]any)["loadBalancerSourceRanges"] = []any{clientIP}
		changed++
	}
	if changed != 2 || !reflect.DeepEqual(before, after) {
		t.Fatalf("expected only the writer and reader source ranges to change, got %d services", changed)
	}
}
