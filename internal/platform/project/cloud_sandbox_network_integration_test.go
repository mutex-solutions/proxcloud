//go:build integration

package project

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// networkAPI is the sandbox cluster as SET_NETWORK needs it: custom resources by namespace and name. applies counts
// the writes, so a refusal can be shown to have reached nothing.
type networkAPI struct {
	sandbox.K8sAPI
	mu      sync.Mutex
	crs     map[string]map[string]any
	applies int
}

func (a *networkAPI) GetCR(_ context.Context, _, _, _, ns, name string) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.crs[ns+"/"+name], nil
}
func (a *networkAPI) ApplyCR(_ context.Context, _, _, _ string, obj map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applies++
	meta := obj["metadata"].(map[string]any)
	a.crs[meta["namespace"].(string)+"/"+meta["name"].(string)] = obj
	return nil
}
func (a *networkAPI) MergePatchCR(_ context.Context, _, _, _, ns, name string, patch map[string]any) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applies++
	ann := a.crs[ns+"/"+name]["metadata"].(map[string]any)["annotations"].(map[string]any)
	for k, v := range patch["metadata"].(map[string]any)["annotations"].(map[string]any) {
		if v == nil {
			delete(ann, k)
		} else {
			ann[k] = v
		}
	}
	return a.crs[ns+"/"+name], nil
}

// SET_NETWORK through the project's cloud action route: who may call it, what it refuses before the cluster is
// asked anything, and that an accepted call replaces the policy and shows the rules on the row.
func TestSandboxSetNetworkAction(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h.audit = audit.NewService(audit.NewRepo(db), slog.Default())
	const id = "sbx-0000000a"
	ns := sandbox.NamespaceFor("p")
	api := &networkAPI{crs: map[string]map[string]any{ns + "/" + id: {
		"metadata": map[string]any{"name": id, "namespace": ns, "uid": "uid-a", "annotations": map[string]any{sandbox.AnnotationRunningSince: "2026-11-30T01:00:00Z"},
			"labels": map[string]any{sandbox.LabelProject: "p", sandbox.LabelManagedBy: sandbox.ManagedByValue, sandbox.LabelService: "svc"}},
		"spec":   map[string]any{},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}}}
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(api, sandbox.Config{Templates: map[string]sandbox.Template{"base": {Image: "alpine:3"}}}, "svc"), nil
	}
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeSandbox, ExternalID: id, Data: map[string]any{"status": sandbox.StatusRunning}})
	if err != nil {
		t.Fatal(err)
	}
	path := "/project/p/cloud/" + row.ID + "/action"
	policy := func() string {
		api.mu.Lock()
		defer api.mu.Unlock()
		b, _ := json.Marshal(api.crs[ns+"/"+id+"-egress"])
		return string(b)
	}
	set := func(network string) string { return `{"action":"SET_NETWORK","data":{"network":` + network + `}}` }

	// Refused, and the cluster is not written to.
	for _, tc := range []struct {
		name, sub, path, body string
		status                int
	}{
		{"not a member", "outsider", path, set(`{"allowInternet":false}`), 404},
		{"a member without the manage permission", "reader", path, set(`{"allowInternet":false}`), 403},
		{"another project's owner by this row", "owner-foreign", "/project/foreign/cloud/" + row.ID + "/action", set(`{}`), 404},
		{"no network named", "owner-p", path, `{"action":"SET_NETWORK","data":{}}`, 400},
		{"network null", "owner-p", path, set(`null`), 400},
		{"network not an object", "owner-p", path, set(`"open"`), 400},
		{"a misspelt field", "owner-p", path, set(`{"allowInternt":false}`), 400},
		{"a deny by domain", "owner-p", path, set(`{"denyOut":["example.com"]}`), 400},
		{"an IPv6 address", "owner-p", path, set(`{"allowInternet":false,"allowOut":["2001:db8::1"]}`), 400},
		{"both switches", "owner-p", path, set(`{"allowInternet":true,"denyOut":["0.0.0.0/0"]}`), 400},
		{"a deny beside an allow list", "owner-p", path, set(`{"allowInternet":false,"allowOut":["8.0.0.0/8"],"denyOut":["8.8.8.8"]}`), 400},
		{"a domain as the exception to a deny", "owner-p", path, set(`{"allowOut":["example.com"],"denyOut":["1.0.0.0/8"]}`), 400},
		{"over the cap", "owner-p", path, set(`{"allowInternet":false,"allowOut":["` + strings.Repeat(`1.1.1.1","`, 63) + `1.1.1.1"]}`), 400},
	} {
		w := consoleSessionRequest(router, ctx, tc.sub, "POST", tc.path, tc.body)
		if w.Code != tc.status {
			t.Errorf("%s: %d %s, want %d", tc.name, w.Code, w.Body, tc.status)
		}
	}
	if api.applies != 0 {
		t.Fatalf("a refused SET_NETWORK wrote to the cluster %d times", api.applies)
	}

	// Accepted: an allow list. The policy is the allow-list one and the row shows the rules.
	w := consoleSessionRequest(router, ctx, "owner-p", "POST", path, set(`{"allowInternet":false,"allowOut":["1.2.3.4","example.com"]}`))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if p := policy(); strings.Contains(p, `"cidr":"0.0.0.0/0"`) || !strings.Contains(p, `"cidr":"1.2.3.4/32"`) || !strings.Contains(p, `"matchName":"example.com"`) ||
		!strings.Contains(p, `{"toCIDRSet":[{"cidr":"8.8.8.8/32"}],"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}]}]}`) {
		t.Errorf("policy after an allow list: %s", p)
	}
	saved, _ := h.cloud.FindByID(ctx, row.ID)
	if n, _ := saved.Data["network"].(map[string]any); n == nil || n["allowInternet"] != false || len(n["allowOut"].([]any)) != 2 {
		t.Errorf("the row must show the rules: %v", saved.Data["network"])
	}
	if !strings.Contains(w.Body.String(), `"allowInternet":false`) {
		t.Errorf("the answer must carry the rules: %s", w.Body)
	}

	// Accepted: {} is the open internet, said in so many words.
	if w := consoleSessionRequest(router, ctx, "owner-p", "POST", path, set(`{}`)); w.Code != 200 || !strings.Contains(policy(), `"cidr":"0.0.0.0/0"`) {
		t.Errorf("open: %d %s %s", w.Code, w.Body, policy())
	}

	// A DISABLED project changes no rules (not a read, lowers no usage).
	before, writes := policy(), api.applies
	var proj Project
	if found, err := db.C("project").Get(ctx, "p", &proj); err != nil || !found {
		t.Fatal(found, err)
	}
	proj.Status = StatusDisabled
	if err := db.C("project").Upsert(ctx, "p", &proj); err != nil {
		t.Fatal(err)
	}
	if w := consoleSessionRequest(router, ctx, "owner-p", "POST", path, set(`{"allowInternet":false}`)); w.Code != 409 || policy() != before || api.applies != writes {
		t.Errorf("a disabled project: %d %s", w.Code, w.Body)
	}
}
