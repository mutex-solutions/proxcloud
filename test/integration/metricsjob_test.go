//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metricsjob"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// jobFetcher is a metrics.MeasureFetcher that returns one network interface (tap<prefix>)
// with fixed incoming/outgoing MB — no live cloud.
type jobFetcher struct {
	ifaceName  string
	incomingMB string
	outgoingMB string
}

func (f jobFetcher) SearchInstanceInterfaces(_ context.Context, _ string) ([]metrics.Resource, error) {
	return []metrics.Resource{{
		ID: "iface-1", Name: f.ifaceName,
		Metrics: map[string]string{"network.incoming.bytes": "in-m", "network.outgoing.bytes": "out-m"},
	}}, nil
}

func (f jobFetcher) MeasuresMBForCurrentMonth(_ context.Context, metricID string, _ time.Time) (decimal.Decimal, error) {
	if metricID == "in-m" {
		return decimal.RequireFromString(f.incomingMB), nil
	}
	return decimal.RequireFromString(f.outgoingMB), nil
}

// TestMetricsJobDriver exercises the Track-1.4 metrics-job walk against real Postgres with the
// live cloud seams faked: ENABLED project → its SERVER + PORT cache → resolve the server's
// ExternalService → fetch+save UsageMetrics. The interface's tap-prefix matches the seeded
// PORT whose networkId is in the (faked) public-network set, so the traffic lands in the
// PUBLIC buckets.
func TestMetricsJobDriver(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	now := time.Now().UTC()
	cloudRepo := cloud.NewRepo(db)
	metricsRepo := metrics.NewRepo(db)
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))

	projectID := mustInsertID(t, db, "project", pgdoc.M{
		"name": "p1", "status": project.StatusEnabled, "memberships": []any{}, "services": []any{},
	})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-x", "type": externalservice.TypeCloud, "name": "dev",
		"config": pgdoc.M{"metrics": pgdoc.M{"source": externalservice.MetricsSourcePrometheus}}})

	srv, err := cloudRepo.Insert(ctx, &cloud.CloudResource{
		ExternalID: "vm-1", ServiceID: "svc-x", ProjectID: projectID, Type: cloud.TypeServer,
		Data: map[string]any{"server": map[string]any{"name": "vm"}}, CreatedAt: &now, UpdatedAt: &now,
	})
	if err != nil {
		t.Fatalf("seed server: %v", err)
	}
	// A PORT on a public network; the fetcher's tap-iface prefixes this port's externalId.
	if _, err := cloudRepo.Insert(ctx, &cloud.CloudResource{
		ExternalID: "port-abc-123", ServiceID: "svc-x", ProjectID: projectID, Type: cloud.TypePort,
		Data: map[string]any{"port": map[string]any{"networkId": "net-public"}}, CreatedAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("seed port: %v", err)
	}

	job := metricsjob.New(project.NewRepo(db), cloudRepo, esSvc, metrics.NewService(metricsRepo), nil).
		WithNow(func() time.Time { return now }).
		WithFetcherFactory(func(context.Context, *externalservice.ExternalService, string) (metrics.MeasureFetcher, error) {
			return jobFetcher{ifaceName: "tapport-abc", incomingMB: "10", outgoingMB: "5"}, nil
		}).
		WithPublicNetworks(func(context.Context, *externalservice.ExternalService, string) ([]cloud.CloudResource, error) {
			return []cloud.CloudResource{{Type: cloud.TypeNetwork, ExternalID: "net-public"}}, nil
		})

	if err := job.Run(ctx); err != nil {
		t.Fatalf("metrics job run: %v", err)
	}

	cycleStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	saved, err := metricsRepo.FindForCurrentMonth(ctx, srv.ID, cycleStart)
	if err != nil || saved == nil {
		t.Fatalf("expected a usageMetrics doc for the server: %v", err)
	}
	d := saved.Details
	if !d.IncomingPublicTrafficMb.Equal(decimal.RequireFromString("10")) ||
		!d.OutgoingPublicTrafficMb.Equal(decimal.RequireFromString("5")) ||
		!d.TotalPublicTrafficMb.Equal(decimal.RequireFromString("15")) ||
		!d.TotalTrafficMb.Equal(decimal.RequireFromString("15")) {
		t.Fatalf("public buckets wrong: in=%s out=%s totPub=%s tot=%s",
			d.IncomingPublicTrafficMb, d.OutgoingPublicTrafficMb, d.TotalPublicTrafficMb, d.TotalTrafficMb)
	}
	if !d.TotalPrivateTrafficMb.Equal(decimal.Zero) {
		t.Fatalf("expected zero private traffic, got %s", d.TotalPrivateTrafficMb)
	}
	t.Logf("metrics job: server %s → public traffic = %s MB", srv.ID, d.TotalTrafficMb)
}

// Use the live job factory so each pass builds its own Proxmox fetcher.
func pveTrafficJob(t *testing.T, db *pgdoc.DB, outMiB func(string) int64, vmids ...int) *metricsjob.Job {
	t.Helper()
	var vms []pve.ClusterResource
	for _, vmid := range vmids {
		id := strconv.Itoa(vmid)
		vms = append(vms, pve.ClusterResource{VMID: vmid, Node: "n1", Type: "qemu", Status: "running"})
		mustInsert(t, db, "cloudResource", cloud.CloudResource{ID: "srv-" + id, ProjectID: "p", ServiceID: "s", ExternalID: id, Type: cloud.TypeServer})
		mustInsert(t, db, "cloudResource", cloud.CloudResource{ProjectID: "p", ServiceID: "s", ExternalID: "ip-" + id, Type: cloud.TypeFloatingIP,
			Data: map[string]any{"floatingIp": map[string]any{"server_id": id, "nic": "net1"}}})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("type") == "node" {
			fmt.Fprint(w, `{"data":[{"type":"node","node":"n1","status":"online"}]}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vms})
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/{vmid}/status/current", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("vmid")
		fmt.Fprintf(w, `{"data":{"status":"running","nics":{"tap%si1":{"netout":%d}}}}`, id, outMiB(id)<<20)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	enc := textcrypt.New("k")
	mustInsert(t, db, "project", pgdoc.M{"_id": "p", "status": project.StatusEnabled})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "tokenId": "portal@pve!t"}, "secret": pgdoc.M{"tokenSecret": enc.Encrypt("key")}})
	es := externalservice.NewService(externalservice.NewRepo(db), enc)
	return metricsjob.New(project.NewRepo(db), cloud.NewRepo(db), es, metrics.NewService(metrics.NewRepo(db)), nil).WithDB(db)
}

func TestMetricsJobCrossesMonthBetweenServers(t *testing.T) {
	db := freshPG(t)
	for _, id := range []string{"201", "202"} {
		seedTraffic(t, db, "srv-"+id, lockCycleStart, 100)
		mustInsert(t, db, "nicCounter", metrics.NICCounter{ID: "srv-" + id + "/ip-" + id, ResourceID: "srv-" + id,
			Month: "2025-10", PrevOut: 100 << 20, OutBytes: 100 << 20})
	}
	// Record the scan order rather than relying on PostgreSQL row order.
	seen := make(chan string, 2)
	job := pveTrafficJob(t, db, func(id string) int64 {
		seen <- "srv-" + id
		return 103
	}, 201, 202).WithNow(func() time.Time {
		if len(seen) == 0 {
			return lockCycleEnd.Add(-15 * time.Second)
		}
		return lockCycleEnd.Add(time.Second)
	})
	if err := job.RunPVE(t.Context()); err != nil || len(seen) != 2 {
		t.Fatalf("sampled %d servers, want 2: %v", len(seen), err)
	}
	first, second := <-seen, <-seen
	check := func(id string, start time.Time, want int64) {
		t.Helper()
		m, err := metrics.NewRepo(db).FindForCurrentMonth(t.Context(), id, start)
		if err != nil || m == nil {
			t.Errorf("%s %s: missing usage: %v", id, start, err)
		} else if got := m.Details.TotalTrafficMb; !got.Equal(decimal.NewFromInt(want)) {
			t.Errorf("%s %s: got %s MiB, want %d", id, start, got, want)
		}
	}
	check(first, lockCycleStart, 103)
	check(second, lockCycleStart, 100)
	check(second, lockCycleEnd, 3)
}
