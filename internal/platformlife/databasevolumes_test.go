package platformlife

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// The volumes are read from the kubelets of the database machines alone, with reads alone. A machine that refuses, or that
// hangs, takes nothing from the others, and a figure that its kubelet stopped renewing is none.
func TestDatabaseVolumes(t *testing.T) {
	asked := make(chan string, 20)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.URL.Path
		node := func(name, group string) map[string]any {
			return map[string]any{"metadata": map[string]any{"name": name, "labels": map[string]any{GroupLabel: group}}}
		}
		switch r.URL.Path {
		case "/api/v1/nodes":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{node("db-1", GroupDBaaS), node("db-2", GroupDBaaS), node("db-3", GroupDBaaS), node("k-1", groupKamaji)}})
		case "/api/v1/nodes/db-1/proxy/stats/summary":
			claim := func(name string, ago time.Duration) string {
				return fmt.Sprintf(`{"time":%q,"usedBytes":90,"availableBytes":10,"pvcRef":{"name":%q,"namespace":"pc-db-p1"}}`, time.Now().Add(-ago).UTC().Format(time.RFC3339), name)
			}
			_, _ = fmt.Fprintf(w, `{"pods":[{"volume":[%s,%s]}]}`, claim("pc-d-1-1", time.Minute), claim("pc-d-2-1", time.Hour))
		case "/api/v1/nodes/db-3/proxy/stats/summary":
			<-r.Context().Done() // as long as the caller waits
		default:
			http.Error(w, `{"message":"the kubelet does not answer"}`, http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	kc, err := kamajik8s.BuildKubeconfig("wl", srv.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), "fixture-only")
	if err != nil {
		t.Fatal(err)
	}
	c, err := kamajik8s.New(kc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got, err := databaseVolumes(ctx, c, time.Second)
	if err == nil || !strings.Contains(err.Error(), "machine db-2") || !strings.Contains(err.Error(), "machine db-3") || ctx.Err() != nil {
		t.Errorf("the machines that do not answer are not named, or were waited for: %v (%v)", err, ctx.Err())
	}
	if len(got) != 1 || got["pc-db-p1/pc-d-1-1"] != (dbaas.VolumeUse{Used: 90, Free: 10}) {
		t.Errorf("volumes: %v", got)
	}
	close(asked)
	for a := range asked {
		if !strings.HasPrefix(a, "GET ") || strings.Contains(a, "k-1") {
			t.Errorf("asked %s", a)
		}
	}
}
