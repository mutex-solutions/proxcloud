//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The plan uses the row shape, not the chart's keys or the write shape. The
// console can change the live Application without first refreshing the cache.
func TestNodeGroupPlanKeepsInterveningEdit(t *testing.T) {
	r := newScaleRig(t, pgdoc.M{"servers": 12})
	const original = `{"name":"workers","flavorId":"s2-medium","count":1,"rootVolumeGiB":30}`
	const second = `{"name":"batch","flavorId":"s2-medium","count":1,"rootVolumeGiB":30}`
	row, id, code, body := r.make("plan", original)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	path := "/project/p1/cloud/" + row
	read := func() []map[string]any {
		t.Helper()
		code, body := r.call(http.MethodGet, path, "")
		var got httpx.Response[cloud.CloudResource]
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK || got.Data == nil {
			t.Fatalf("read: %v %d %s", err, code, body)
		}
		cluster := got.Data.Data["cluster"].(map[string]any)
		var groups []map[string]any
		for _, raw := range cluster["node_groups"].([]any) {
			groups = append(groups, raw.(map[string]any))
		}
		return groups
	}
	apply := func(expected string, size int) (int, string) {
		return r.call(http.MethodPost, path+"/action", fmt.Sprintf(`{"action":"SET_NODE_GROUPS","data":{"expected":%s,"nodeGroups":[{"name":"workers","flavorId":"s2-medium","count":%d,"rootVolumeGiB":30}]}}`, expected, size))
	}
	plan := func(groups []map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"nodeGroups": groups})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	old := plan(read())
	if code, body := r.edit(row, original+","+second); code != http.StatusOK {
		t.Fatalf("console edit without expected: %d %s", code, body)
	}
	if code, body := apply(old, 2); code != http.StatusConflict || !strings.Contains(body, "changed since") {
		t.Errorf("stale plan: %d %s, want 409", code, body)
	}
	for _, invalid := range []string{
		`null`, `[]`, `{}`, `{"nodeGroups":null}`, `{"nodeGroups":[]}`, `{"nodeGroups":[null]}`,
		`{"nodeGroups":[{"name":"workers"}]}`, strings.Replace(old, `"workers"`, `"!"`, 1),
	} {
		if code, body := apply(invalid, 2); code != http.StatusBadRequest || !strings.Contains(body, "expected") {
			t.Errorf("invalid baseline %s: %d %s, want 400", invalid, code, body)
		}
	}
	if groups := r.values(id)["nodeGroups"].([]any); len(groups) != 2 || groups[1].(map[string]any)["name"] != "batch" {
		t.Fatalf("plan overwrote the console edit: %v", groups)
	}
	fresh := read()
	fresh[0]["ready_replicas"], fresh[0]["replicas"], fresh[0]["phase"] = 0, 3, "ScalingUp"
	fresh[0]["progress"] = map[string]any{"code": "starting"}
	fresh[0], fresh[1] = fresh[1], fresh[0]
	if code, body := apply(plan(fresh), 2); code != http.StatusOK {
		t.Fatalf("fresh plan with reordered groups and stale observations: %d %s", code, body)
	}
	if groups := r.values(id)["nodeGroups"].([]any); len(groups) != 1 || groups[0].(map[string]any)["machineCount"] != float64(2) {
		t.Fatalf("wanted two workers after fresh plan: %v", groups)
	}
	// Two clients read the same desired state. Exactly one may commit a change.
	baseline := plan(read())
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range statuses {
		wg.Go(func() { statuses[i], _ = apply(baseline, 3+i) })
	}
	wg.Wait()
	if !(statuses[0] == 200 && statuses[1] == 409 || statuses[0] == 409 && statuses[1] == 200) {
		t.Fatalf("two plans from one read: %v, want one commit and one conflict", statuses)
	}
}

func TestNodeGroupPlanKeepsLiveDiskWithStaleCache(t *testing.T) {
	r := newScaleRig(t, pgdoc.M{"servers": 10})
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.rootVolumeGiB": 30})
	row, id, code, body := r.make("plan", `{"name":"workers","flavorId":"s2-medium","count":1,"rootVolumeGiB":60}`)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	groups := kamaji.NodeGroupsFromValues(r.values(id))
	baseline, err := json.Marshal(groups)
	if err != nil {
		t.Fatal(err)
	}
	groups[0]["root_volume_gib"] = 30
	r.set("cloudResource", row, pgdoc.M{"data.cluster.node_groups": groups})
	code, body = r.call(http.MethodPost, "/project/p1/cloud/"+row+"/action", fmt.Sprintf(
		`{"action":"SET_NODE_GROUPS","data":{"nodeGroups":[{"name":"workers","flavorId":"s2-medium","count":2}],"expected":{"nodeGroups":%s}}}`, baseline))
	if code != http.StatusOK {
		t.Fatalf("edit without a root disk size: %d %s", code, body)
	}
	if got := kamaji.NodeGroupsFromValues(r.values(id))[0]["root_volume_gib"]; got != float64(60) {
		t.Fatalf("stale cache changed disk: got %v, want 60 GiB", got)
	}
}

func TestNodeGroupPlanRechecksUnderApplicationLock(t *testing.T) {
	r := newScaleRig(t, pgdoc.M{"servers": 10})
	row, id, code, body := r.make("plan", scaled("s2-medium", 1, 3))
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	groups := kamaji.NodeGroupsFromValues(r.values(id))
	baseline, err := json.Marshal(groups)
	if err != nil {
		t.Fatal(err)
	}
	// A different writer committed a label change between the quota check
	// and the live read under the Application lock.
	var changed, applied bool
	r.h.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		ks := kamaji.NewWithAPI(r.kube, es.KamajiConfig(), es.ID)
		ks.AppLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
			if !changed {
				changed = true
				r.kube.mu.Lock()
				app := r.kube.apps[id]
				values := app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)
				values["nodeGroups"].([]any)[0].(map[string]any)["nodeLabels"] = map[string]any{"tier": "console"}
				r.kube.mu.Unlock()
			}
			return ctx, func() {}, true, nil
		}
		return ks, nil
	})
	r.kube.before = func() { applied = true }
	code, body = r.call(http.MethodPost, "/project/p1/cloud/"+row+"/action", fmt.Sprintf(
		`{"action":"SET_NODE_GROUPS","data":{"nodeGroups":[%s],"expected":{"nodeGroups":%s}}}`, scaled("s2-medium", 1, 4), baseline))
	if !changed || applied || code != http.StatusConflict || !strings.Contains(body, "changed since") {
		t.Fatalf("changed=%v applied=%v, want 409 before write: %d %s", changed, applied, code, body)
	}
}
