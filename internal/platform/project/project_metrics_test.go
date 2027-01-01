package project

import (
	"maps"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestProjectMetricsText(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	const empty = `# HELP proxcloud_truncated Whether the project exceeded the scrape row limit.
# TYPE proxcloud_truncated gauge
proxcloud_truncated 0
`
	if got := renderProjectMetrics(nil, nil, now); got != empty {
		t.Fatalf("empty project: %q", got)
	}
	db := map[string]any{"name": "db", "status": "DEGRADED", "engine": "postgresql", "storage_gib": 20.0, "replicas": 1.0, "host": "db.invalid"}
	rows := []cloud.CloudResource{
		{ProjectID: "p", ID: "a", Region: "r", Type: cloud.TypeServer, ExternalID: "73529", UID: "00000000-0000-0000-0000-000000000001",
			Data: map[string]any{"server": map[string]any{"name": "web\"\\\n\t\x7f" + strings.Repeat("界", 300), "status": "ACTIVE", "host": "planted-node", "addresses": []any{"192.0.2.1"}, "k8sCluster": "c"}}},
		{ProjectID: "p", ID: "b", Region: "r", Type: cloud.TypeDatabaseCluster, Data: map[string]any{"database": db},
			DatabaseDisk: map[string]any{"storage_gib": 20.0, "replicas": 1.0, "state": "ok", "used_percent": 36.0, "read_at": now.Format(time.RFC3339), "message": "planted-message"}},
		{ProjectID: "p", ID: "c", Region: "r", Type: cloud.TypeKubernetesCluster, Data: map[string]any{"cluster": map[string]any{
			"name": "workers", "status": "PENDING", "endpoint": "cluster.invalid", "desired_replicas": 5.0, "node_groups": []any{
				map[string]any{"count": 1.0, "replicas": 1.0, "ready_replicas": 0.0}, map[string]any{"autoscale": true, "count": 2.0, "replicas": 2.0, "ready_replicas": 2.0}}}}},
		{ProjectID: "p", ID: "d", Region: "r", Type: cloud.TypeLoadBalancer, Data: map[string]any{"loadbalancer": map[string]any{"name": "edge", "status": "DOWN", "statusMessage": "planted-message"}}},
	}
	want := `# HELP proxcloud_resource_info Resource display name.
# TYPE proxcloud_resource_info gauge
proxcloud_resource_info{project_id="p",resource_id="a",region="r",type="server",name="web\"\\` + strings.Repeat("界", 123) + `"} 1
proxcloud_resource_info{project_id="p",resource_id="b",region="r",type="database",name="db"} 1
proxcloud_resource_info{project_id="p",resource_id="c",region="r",type="cluster",name="workers"} 1
proxcloud_resource_info{project_id="p",resource_id="d",region="r",type="load_balancer",name="edge"} 1
# HELP proxcloud_resource_state Last known resource state.
# TYPE proxcloud_resource_state gauge
proxcloud_resource_state{project_id="p",resource_id="a",region="r",type="server",state="running"} 1
proxcloud_resource_state{project_id="p",resource_id="b",region="r",type="database",state="error"} 1
proxcloud_resource_state{project_id="p",resource_id="c",region="r",type="cluster",state="other"} 1
proxcloud_resource_state{project_id="p",resource_id="d",region="r",type="load_balancer",state="stopped"} 1
# HELP proxcloud_database_disk_used_ratio Fraction of database disk space used.
# TYPE proxcloud_database_disk_used_ratio gauge
proxcloud_database_disk_used_ratio{project_id="p",resource_id="b",region="r",type="database"} 0.36
# HELP proxcloud_cluster_nodes_desired Desired worker nodes in the cluster.
# TYPE proxcloud_cluster_nodes_desired gauge
proxcloud_cluster_nodes_desired{project_id="p",resource_id="c",region="r",type="cluster"} 5
# HELP proxcloud_cluster_nodes_ready Ready worker nodes in the cluster.
# TYPE proxcloud_cluster_nodes_ready gauge
proxcloud_cluster_nodes_ready{project_id="p",resource_id="c",region="r",type="cluster"} 2
# HELP proxcloud_sample_timestamp_seconds Unix time of the resource reading.
# TYPE proxcloud_sample_timestamp_seconds gauge
proxcloud_sample_timestamp_seconds{project_id="p",resource_id="b",region="r",source="database"} 1700000000
` + empty
	got := renderProjectMetrics(rows, nil, now)
	for _, private := range []string{rows[0].ExternalID, rows[0].UID, "planted-node", "192.0.2.1", "planted-message", ".invalid"} {
		if strings.Contains(got, private) {
			t.Fatal("provider field escaped into scrape")
		}
	}
	if got != want {
		t.Errorf("scrape:\n%s\nwant:\n%s", got, want)
	}
	if db["disk"] != nil || rows[1].DatabaseDisk == nil {
		t.Error("scrape modified the stored reading")
	}
	for status, want := range map[string]string{"READY": "running", "SHUTOFF": "stopped", "PAUSED": "stopped", "SUSPENDED": "stopped", "ERROR": "error", "PROGRESSING": "other"} {
		if got := metricState(status); got != want {
			t.Errorf("%s mapped to %s, want %s", status, got, want)
		}
	}
}

func TestProjectMetricsOmissions(t *testing.T) {
	now := time.Now().UTC()
	server := map[string]any{"server": map[string]any{"name": "hidden", "status": "ACTIVE"}}
	rows := []cloud.CloudResource{
		{Type: cloud.TypeServer, ExternalID: cloud.BuildNamePrefix + "x", Data: server},
		{Type: cloud.TypeServer, PendingMigration: "x", Data: server},
		{Type: cloud.TypeServer, MovingSince: &now, Data: server},
		{Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"loadBalancerId": "x", "name": "hidden", "status": "ACTIVE"}}},
		{Type: cloud.TypeVolume, Data: server},
		{Type: cloud.TypeServer, Data: map[string]any{"server": "malformed"}},
		{Type: cloud.TypeDatabaseCluster, Data: map[string]any{"database": map[string]any{"name": true, "status": 4}}},
	}
	if renderProjectMetrics(rows, nil, now) != renderProjectMetrics(nil, nil, now) {
		t.Error("published a hidden or malformed row")
	}
	group := map[string]any{"count": 0.0}
	cluster := map[string]any{"desired_replicas": 0, "node_groups": []any{map[string]any{"count": 0, "ready_replicas": 1}, group}}
	row := cloud.CloudResource{ID: "c", ProjectID: "p", Region: "r\n\"\\", Type: cloud.TypeKubernetesCluster, Data: map[string]any{"cluster": cluster}}
	got := renderProjectMetrics([]cloud.CloudResource{row}, nil, now)
	if !strings.Contains(got, `proxcloud_cluster_nodes_desired{project_id="p",resource_id="c",region="r\n\"\\",type="cluster"} 0`) || strings.Contains(got, "nodes_ready") {
		t.Errorf("partial groups: %s", got)
	}
	for _, invalid := range []any{nil, -1, 1.5, "2", true, 1e50, []any{}} {
		cluster["desired_replicas"] = invalid
		if strings.Contains(renderProjectMetrics([]cloud.CloudResource{row}, nil, now), "nodes_") {
			t.Errorf("accepted count %v", invalid)
		}
	}
	delete(cluster, "desired_replicas") // an older cached row: neither configured nor observed counts stand in
	group["count"], group["replicas"], group["ready_replicas"] = 2.0, 3.0, 2.0
	got = renderProjectMetrics([]cloud.CloudResource{row}, nil, now)
	if strings.Contains(got, "nodes_desired") || !strings.Contains(got, `proxcloud_cluster_nodes_ready{project_id="p",resource_id="c",region="r\n\"\\",type="cluster"} 3`) {
		t.Errorf("older cached row: %s", got)
	}
}

func TestProjectMetricsDisk(t *testing.T) {
	now := time.Now().UTC()
	db := map[string]any{"engine": "mariadb", "storage_gib": 10, "replicas": 2, "disk": map[string]any{"used_percent": 99}}
	reading := map[string]any{"read_at": now.Format(time.RFC3339), "state": "ok", "storage_gib": 10, "replicas": 2, "used_percent": 0}
	if used, _, ok := metricDisk(db, reading, now); !ok || used != 0 {
		t.Fatal("lost real zero")
	}
	for _, patch := range []map[string]any{
		{"storage_gib": 11}, {"replicas": 1}, {"read_at": now.Add(-time.Hour).Format(time.RFC3339)}, {"read_at": "bad"},
		{"used_percent": nil}, {"used_percent": 101}, {"used_percent": -1}, {"used_percent": "0"}, {"state": "unknown"},
	} {
		bad := maps.Clone(reading)
		maps.Copy(bad, patch)
		if _, _, ok := metricDisk(db, bad, now); ok {
			t.Errorf("accepted invalid reading: %v", patch)
		}
	}
	db["engine"] = "unsupported"
	if _, _, ok := metricDisk(db, reading, now); ok {
		t.Error("published disk for unsupported engine")
	}
	db["engine"], db["replicas"], reading["replicas"] = "postgresql", []any{}, []any{}
	if _, _, ok := metricDisk(db, reading, now); ok {
		t.Error("accepted malformed dimensions")
	}
}

func TestProjectMetricsRateBuckets(t *testing.T) {
	now := time.Now()
	var buckets requestRates
	take := func(key string, after time.Duration) bool {
		return buckets.take(key, now.Add(after), rate.Every(6*time.Second), 5, 2)
	}
	for range 5 {
		if !take("first", 0) {
			t.Fatal("short burst")
		}
	}
	if take("first", 5*time.Second) || !take("first", 6*time.Second) || !take("second", 6*time.Second) || take("third", 6*time.Second) {
		t.Error("wrong refill or bucket cap")
	}
	if !take("third", time.Minute) || len(buckets.buckets) != 1 {
		t.Error("idle buckets not forgotten")
	}
}

// A sample shows only on the running row of the very VM it was read from.
func TestProjectMetricsServerUse(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	row := func(change func(*cloud.CloudResource)) cloud.CloudResource {
		r := cloud.CloudResource{ID: "a", ProjectID: "p", Region: "r", Type: cloud.TypeServer, ServiceID: "s", ExternalID: "101",
			Data: map[string]any{"pveUUID": "vm-a", "server": map[string]any{"status": "ACTIVE"}}}
		if change != nil {
			change(&r)
		}
		return r
	}
	use := []cloud.ServerUse{{ServiceID: "s", ExternalID: "101", UUID: "vm-a", ProjectID: "p", At: now.Add(-20 * time.Second), VCPUs: 2, Mem: 1 << 29, MaxMem: 1 << 30, Uptime: 3600}}
	got := renderProjectMetrics([]cloud.CloudResource{row(nil)}, use, now)
	for _, line := range []string{
		"# TYPE proxcloud_server_cpu_usage_ratio gauge\n" + `proxcloud_server_cpu_usage_ratio{project_id="p",resource_id="a",region="r"} 0`,
		`proxcloud_server_vcpus{project_id="p",resource_id="a",region="r"} 2`,
		`proxcloud_server_memory_used_bytes{project_id="p",resource_id="a",region="r"} 536870912`,
		`proxcloud_server_memory_total_bytes{project_id="p",resource_id="a",region="r"} 1073741824`,
		`proxcloud_server_uptime_seconds{project_id="p",resource_id="a",region="r"} 3600`,
		`proxcloud_sample_timestamp_seconds{project_id="p",resource_id="a",region="r",source="server"} 1699999980`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %s in\n%s", line, got)
		}
	}
	if strings.Contains(got, "vm-a") || strings.Contains(got, "101") {
		t.Error("the VM's number or uuid escaped into the scrape")
	}
	for name, change := range map[string]func(*cloud.CloudResource){
		"another VM has the number": func(r *cloud.CloudResource) { r.Data["pveUUID"] = "vm-b" },
		"the row has no uuid":       func(r *cloud.CloudResource) { delete(r.Data, "pveUUID") },
		"another provider":          func(r *cloud.CloudResource) { r.ServiceID = "t" },
		"moved to another project":  func(r *cloud.CloudResource) { r.ProjectID = "q" },
		"stopped":                   func(r *cloud.CloudResource) { r.Data["server"] = map[string]any{"status": "SHUTOFF"} },
		"paused":                    func(r *cloud.CloudResource) { r.Data["server"] = map[string]any{"status": "PAUSED"} },
	} {
		got := renderProjectMetrics([]cloud.CloudResource{row(change)}, use, now)
		if strings.Contains(got, "proxcloud_server_") || strings.Contains(got, "timestamp") || !strings.Contains(got, "proxcloud_resource_state{") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
