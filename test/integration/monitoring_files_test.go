//go:build integration

package integration

import (
	"encoding/json"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
)

// monitoringNames are the series of the portal, its process and its runtime in a text, and the labels asked of each one.
// Labels that no series stands before (by, on, group_left, legends, annotations) are under "".
func monitoringNames(text string) map[string]map[string]bool {
	out := map[string]map[string]bool{"": {}}
	for _, m := range regexp.MustCompile(`\b((?:proxcloud|process|go)_[a-z0-9_]+)(?:\{([^}]*)\})?`).FindAllStringSubmatch(text, -1) {
		if out[m[1]] == nil {
			out[m[1]] = map[string]bool{}
		}
		for _, l := range regexp.MustCompile(`([a-z_]+)(?:=~|!~|!=|=)"`).FindAllStringSubmatch(m[2], -1) {
			out[m[1]][l[1]] = true
		}
	}
	for _, m := range regexp.MustCompile(`\b(?:by|on|ignoring|group_left) \(([a-z_, ]*)\)|\{\{ ?(?:\$labels\.)?([a-z_]+)\b`).FindAllStringSubmatch(text, -1) {
		for _, l := range strings.Split(m[1]+m[2], ",") {
			if l = strings.TrimSpace(l); l != "" {
				out[""][l] = true
			}
		}
	}
	return out
}

// Every series and label in the files for the operator's Prometheus and Grafana is one the code reports. The registry is
// filled by the code of the API, so a renamed metric fails here and not in front of an operator.
func TestMonitoringFiles(t *testing.T) {
	ctx := t.Context()
	waits, fine := &meterVM{id: 101, node: "n1", status: "running"}, &meterVM{id: 102, node: "n1", status: "running"}
	s := newMeterSite(t, oct(10, 10, 0), waits, fine)
	q := durablejobs.New(s.db)
	if err := q.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,next_at) VALUES(gen_random_uuid(),$1,'k','{"profileId":"p"}','pending',3,clock_timestamp())`, durablejobs.Billing); err != nil {
		t.Fatal(err)
	}
	s.sample(oct(10, 10, 0))
	waits.lock, s.tasks = "migrate", []any{}
	s.sample(oct(10, 10, 10))
	s.sample(oct(10, 10, 15))

	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	if err := observability.InitTracing(ctx, "test", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	defer observability.Shutdown(ctx)
	m.ObserveHTTP("GET", "/", 200, "http", time.Second, false)
	m.ObserveTask("minutelyCharge", "returned", time.Second)
	m.ChargeDispatchFailed("minute", 0)
	_, done := observability.Upstream(ctx, "pve", "GET")
	done(200, nil)
	c := pgmetrics.New(s.db.Pool, slices.Concat(durablejobs.Readings(s.db.Pool, true), s.job.Readings(true))...)
	m.Registry().MustRegister(c)
	c.Refresh(ctx)
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	// What Prometheus and the scrape job add to each series, and the severity of a rule.
	target := []string{"job", "instance", "site"}
	known, all := map[string][]string{}, slices.Concat(target, []string{"le"})
	for _, f := range families {
		labels := slices.Clone(target)
		for _, l := range f.GetMetric()[0].GetLabel() {
			labels = append(labels, l.GetName())
		}
		all = append(all, labels...)
		if f.GetMetric()[0].GetHistogram() == nil {
			known[f.GetName()] = labels
			continue
		}
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			known[f.GetName()+suffix] = append(slices.Clone(labels), "le")
		}
	}

	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile("../../deploy/" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var board struct {
		Panels []struct {
			Targets []struct{ Expr, LegendFormat string }
		}
		Templating struct{ List []struct{ Definition string } }
	}
	if err := json.Unmarshal([]byte(read("monitoring/dashboard.json")), &board); err != nil {
		t.Fatal(err)
	}
	var panels strings.Builder
	for _, v := range board.Templating.List {
		panels.WriteString(v.Definition + "\n")
	}
	for _, p := range board.Panels {
		for _, q := range p.Targets {
			panels.WriteString(q.Expr + "\n" + q.LegendFormat + "\n")
		}
	}
	alerts := read("charts/proxcloud/files/monitoring/alerts.yaml")
	for file, text := range map[string]string{"alerts.yaml": alerts, "dashboard.json": panels.String(), "scrape.yaml": read("monitoring/scrape.yaml")} {
		names := monitoringNames(text)
		if n := len(names); file != "scrape.yaml" && n < 10 {
			t.Errorf("%s: only %d series were found in it", file, n)
		}
		for name, labels := range names {
			have, ok := known[name]
			if name == "" {
				have, ok = all, true
			}
			if !ok {
				t.Errorf("%s: the API has no %s", file, name)
			}
			for _, l := range slices.Sorted(maps.Keys(labels)) {
				if ok && !slices.Contains(have, l) {
					t.Errorf("%s: %q has no label %s", file, name, l)
				}
			}
		}
		// Series of the customer scrape have the names and ids of what customers run.
		if regexp.MustCompile(`proxcloud_(resource|server|database|cluster|sample)_|project_id`).MatchString(text) {
			t.Errorf("%s has a series of the customers", file)
		}
	}
	// The dashboard shows everything the API reports of itself, so a new series gets its panel.
	shown := monitoringNames(panels.String())
	for _, f := range families {
		base := f.GetName()
		if strings.HasPrefix(base, "proxcloud_") && shown[base] == nil && shown[base+"_bucket"] == nil {
			t.Errorf("dashboard.json does not show %s", base)
		}
	}
}
