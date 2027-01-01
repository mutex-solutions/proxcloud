package project

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/time/rate"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const projectMetricLimit = 2000

type projectMetrics struct {
	rates requestRates
	slots chan struct{}
}

// SetProjectMetrics configures project scrapes and issuance of scrape-only tokens at startup.
func (h *Handler) SetProjectMetrics(enabled bool) {
	h.metrics = nil
	if enabled {
		h.metrics = &projectMetrics{slots: make(chan struct{}, 8)}
	}
}

func (h *Handler) scrapeMetrics(w http.ResponseWriter, r *http.Request) {
	m := h.metrics
	if m == nil {
		httpx.NotFoundHandler()(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), auth.ProjectMetricsTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	if p.Deleting() {
		h.fail(w, errNoProject(p.ID))
		return
	}
	key := "subject:" + u.Sub
	if u.Credential != "" {
		key = "token:" + u.Credential
	}
	if !m.rates.take(key, time.Now(), rate.Every(6*time.Second), 5, 50000) {
		h.fail(w, httpx.NewError(429, 429, "Too many project scrapes. Try again in 6 seconds.").WithRetryAfter(6))
		return
	}
	body, err := m.collect(ctx, h.cloud, p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	ctl := http.NewResponseController(w)
	_ = ctl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(w, body)
	_ = ctl.SetWriteDeadline(time.Time{})
}

// Slots bound database reads and rendering, never the time a client takes to read the response.
func (m *projectMetrics) collect(ctx context.Context, repo *cloud.Repo, projectID string) (string, error) {
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	default:
		return "", httpx.NewError(503, 503, "All project scrape slots are busy.").WithRetryAfter(5)
	}
	rows, err := repo.ProjectMetricRows(ctx, projectID, projectMetricLimit+1)
	if err != nil || ctx.Err() != nil {
		return "", httpx.NewError(503, 503, "Project metrics are unavailable.")
	}
	// Their own short wait: figures that cannot be read leave out their series, not the states.
	useCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	use, err := repo.ServerUseOf(useCtx, projectID, rows[:min(len(rows), projectMetricLimit)])
	if err != nil {
		slog.Warn("project metrics: the CPU and memory figures of the servers cannot be read", "err", err)
		use = nil
	}
	return renderProjectMetrics(rows, use, time.Now()), nil
}

var metricEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func metricName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		n++
		if n == 128 {
			break
		}
	}
	return metricEscape.Replace(b.String())
}

func metricState(status string) string {
	switch status {
	case "ACTIVE", "READY":
		return "running"
	case "SHUTOFF", "PAUSED", "SUSPENDED", "DOWN":
		return "stopped"
	case "ERROR", "DEGRADED":
		return "error"
	default:
		return "other"
	}
}

// Stored JSON numbers are float64. Don't turn a missing or fractional count into an integer.
func metricCount(v any) (int, bool) {
	n := intAny(v)
	return n, n >= 0 && n <= math.MaxInt32 && (v == n || v == float64(n))
}

func clusterNodes(groups []any, field string) (int, bool) {
	total := 0
	for _, group := range groups {
		g, _ := group.(map[string]any)
		if field == "count" && g["autoscale"] == true {
			return 0, false // The stored count is the minimum, not the autoscaler's target.
		}
		n, ok := metricCount(g[field])
		if !ok || n > math.MaxInt-total {
			return 0, false
		}
		total += n
	}
	return total, groups != nil
}

func metricDisk(db, reading map[string]any, now time.Time) (float64, time.Time, bool) {
	if !dbaas.MeasuresDisk(strAny(db["engine"])) || reading == nil {
		return 0, time.Time{}, false
	}
	// Project onto a fresh copy of just the dimensions ShowDatabaseDisk compares. Never
	// trust a disk left in the resource payload or compare malformed maps as numbers.
	copyDB := map[string]any{}
	for _, field := range []string{"storage_gib", "replicas"} {
		if n, ok := metricCount(db[field]); !ok || n == 0 {
			return 0, time.Time{}, false
		}
		copyDB[field] = db[field]
	}
	cloud.ShowDatabaseDisk(map[string]any{"database": copyDB}, reading, now)
	disk, _ := copyDB["disk"].(map[string]any)
	switch strAny(disk["state"]) {
	case "ok", "almost_full", "full":
		at, err := time.Parse(time.RFC3339, strAny(disk["read_at"]))
		used, ok := metricCount(disk["used_percent"])
		if err == nil && !at.After(now) && ok && used <= 100 {
			return float64(used) / 100, at, true
		}
	}
	return 0, time.Time{}, false
}

// Prometheus text format groups all samples of a family under one HELP and TYPE.
type projectGauge struct {
	name, help string
	samples    strings.Builder
}

func (g *projectGauge) add(labels string, value float64) {
	fmt.Fprintf(&g.samples, "proxcloud_%s%s %s\n", g.name, labels, strconv.FormatFloat(value, 'f', -1, 64))
}

func renderProjectMetrics(rows []cloud.CloudResource, use []cloud.ServerUse, now time.Time) string {
	useOf := make(map[[2]string]*cloud.ServerUse, len(use))
	for i := range use {
		useOf[[2]string{use[i].ServiceID, use[i].ExternalID}] = &use[i]
	}
	info := projectGauge{name: "resource_info", help: "Resource display name."}
	state := projectGauge{name: "resource_state", help: "Last known resource state."}
	disk := projectGauge{name: "database_disk_used_ratio", help: "Fraction of database disk space used."}
	desired := projectGauge{name: "cluster_nodes_desired", help: "Desired worker nodes in the cluster."}
	ready := projectGauge{name: "cluster_nodes_ready", help: "Ready worker nodes in the cluster."}
	cpu := projectGauge{name: "server_cpu_usage_ratio", help: "Fraction of all vCPUs of the server in use."}
	vcpus := projectGauge{name: "server_vcpus", help: "vCPUs of the server."}
	memUsed := projectGauge{name: "server_memory_used_bytes", help: "Memory of the server in use as the hypervisor reports it."}
	memTotal := projectGauge{name: "server_memory_total_bytes", help: "Memory of the server."}
	uptime := projectGauge{name: "server_uptime_seconds", help: "Time since the server started."}
	stamp := projectGauge{name: "sample_timestamp_seconds", help: "Unix time of the resource reading."}
	truncated := projectGauge{name: "truncated", help: "Whether the project exceeded the scrape row limit."}
	if len(rows) > projectMetricLimit {
		rows = rows[:projectMetricLimit]
		truncated.add("", 1)
	} else {
		truncated.add("", 0)
	}
	for i := range rows {
		r := &rows[i]
		if r.PendingCreate() || r.PendingMigration != "" || r.Moving(now) {
			continue
		}
		var typ, field string
		switch r.Type {
		case cloud.TypeServer:
			typ, field = "server", "server"
		case cloud.TypeDatabaseCluster:
			typ, field = "database", "database"
		case cloud.TypeKubernetesCluster:
			typ, field = "cluster", "cluster"
		case cloud.TypeLoadBalancer:
			typ, field = "load_balancer", lbDataKey
		default:
			continue
		}
		data, _ := r.Data[field].(map[string]any)
		if data == nil || r.Type == cloud.TypeServer && data["loadBalancerId"] != nil {
			continue
		}
		base := fmt.Sprintf(`{project_id="%s",resource_id="%s",region="%s"`, metricEscape.Replace(r.ProjectID), metricEscape.Replace(r.ID), metricEscape.Replace(r.Region))
		labels := base + `,type="` + typ + `"`
		if name, ok := data["name"].(string); ok {
			info.add(labels+`,name="`+metricName(name)+`"}`, 1)
		}
		if status := strAny(data["status"]); status != "" {
			state.add(labels+`,state="`+metricState(status)+`"}`, 1)
		}
		switch r.Type {
		case cloud.TypeServer:
			// The VM's own id too: Proxmox gives a number that is free again to another VM, maybe of another customer.
			u := useOf[[2]string{r.ServiceID, r.ExternalID}]
			if u == nil || u.ProjectID != r.ProjectID || u.UUID != strAny(r.Data["pveUUID"]) || metricState(strAny(data["status"])) != "running" {
				continue
			}
			cpu.add(base+"}", u.CPU)
			vcpus.add(base+"}", u.VCPUs)
			memUsed.add(base+"}", float64(u.Mem))
			memTotal.add(base+"}", float64(u.MaxMem))
			uptime.add(base+"}", float64(u.Uptime))
			stamp.add(base+`,source="server"}`, float64(u.At.Unix()))
		case cloud.TypeDatabaseCluster:
			if ratio, at, ok := metricDisk(data, r.DatabaseDisk, now); ok {
				disk.add(labels+"}", ratio)
				stamp.add(base+`,source="database"}`, float64(at.Unix()))
			}
		case cloud.TypeKubernetesCluster:
			groups, _ := data["node_groups"].([]any)
			if n, ok := clusterNodes(groups, "count"); ok {
				desired.add(labels+"}", float64(n))
			}
			if n, ok := clusterNodes(groups, "ready_replicas"); ok {
				ready.add(labels+"}", float64(n))
			}
		}
	}
	var out strings.Builder
	for _, g := range []*projectGauge{&info, &state, &disk, &desired, &ready, &cpu, &vcpus, &memUsed, &memTotal, &uptime, &stamp, &truncated} {
		if g.samples.Len() > 0 {
			fmt.Fprintf(&out, "# HELP proxcloud_%s %s\n# TYPE proxcloud_%s gauge\n", g.name, g.help, g.name)
			out.WriteString(g.samples.String())
		}
	}
	return out.String()
}
