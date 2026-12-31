package project

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// warmCalls counts the calls of a warming; every one fails.
type warmCalls struct {
	sandbox.K8sAPI
	n int
}

func (a *warmCalls) GetCore(context.Context, string, string, string) (map[string]any, error) {
	a.n++
	return nil, errors.New("no cluster")
}
func (a *warmCalls) CreateCore(context.Context, string, map[string]any) error {
	a.n++
	return errors.New("no cluster")
}
func (a *warmCalls) ReplaceCore(context.Context, string, map[string]any) error {
	a.n++
	return errors.New("no cluster")
}

// A build that ends warms its image only where the project may start something.
func TestWarmTemplatePassesTheUsageGate(t *testing.T) {
	const project, id = "0123456789abcdef01234567", "0123456789abcdef0123"
	h := &Handler{sandboxGates: func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}}
	cfg := sandbox.Config{TemplateRegistry: "registry.example.org/t", Warming: sandbox.WarmConfig{Enabled: true}}
	for _, c := range []struct {
		name, project, provider string
		warms                   bool
	}{
		{"active", StatusEnabled, "", true},
		{"suspended project", StatusDisabled, "", false},
		{"location switched off", StatusEnabled, externalservice.StatusDisabled, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := &warmCalls{}
			e := &e2bCaller{proj: &Project{ID: project, Status: c.project}, es: &externalservice.ExternalService{ID: "svc", Status: c.provider},
				ss: sandbox.NewWithAPI(api, cfg, "svc")}
			h.warmTemplate(context.Background(), e, &sandboxTemplateDoc{ID: id, ProjectID: project},
				&templateBuild{Status: sandbox.BuildReady, Image: "registry.example.org/t/" + project + "/" + id + "@sha256:" + strings.Repeat("a", 64)})
			if (api.n > 0) != c.warms {
				t.Fatalf("%d calls to the cluster, warms = %v", api.n, c.warms)
			}
		})
	}
}
