//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// syncLimitSite is a healthy Proxmox provider "s" with three empty projects and three nodes, each with an import store of
// its own. On n3 is an old file of a cut import of p2. asked counts the requests by method and path.
type syncLimitSite struct {
	db    *pgdoc.DB
	job   *syncjob.Job
	mu    sync.Mutex
	asked map[string]int
}

func (s *syncLimitSite) take() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := s.asked
	s.asked = map[string]int{}
	return asked
}

func newSyncLimitSite(t *testing.T) *syncLimitSite {
	t.Helper()
	s := &syncLimitSite{db: freshPG(t), asked: map[string]int{}}
	nodes := []string{"n1", "n2", "n3"}
	rows := func(of func(node string) map[string]any) []any {
		var out []any
		for _, n := range nodes {
			out = append(out, of(n))
		}
		return out
	}
	const deleted = "UPID:n3:0:0:0:imgdel:x:u:"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		s.mu.Lock()
		s.asked[r.Method+" "+path]++
		s.mu.Unlock()
		write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		pool, isPool := strings.CutPrefix(path, "/pools/")
		switch kind := r.URL.Query().Get("type"); {
		case r.Method == http.MethodDelete && path == "/nodes/n3/storage/imp/content/import/pc-import-p2-abc.qcow2":
			write(deleted)
		case r.Method != http.MethodGet:
			t.Errorf("unexpected write: %s %s", r.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		case path == "/nodes/n3/tasks/"+deleted+"/status":
			write(map[string]any{"status": "stopped", "exitstatus": "OK"})
		case path == "/nodes" || path == "/cluster/resources" && kind == "node":
			write(rows(func(n string) map[string]any { return map[string]any{"type": "node", "node": n, "status": "online"} }))
		case path == "/cluster/resources" && kind == "storage":
			write(rows(func(n string) map[string]any {
				return map[string]any{"type": "storage", "storage": "imp", "node": n, "status": "available"}
			}))
		case path == "/storage":
			write([]any{map[string]any{"storage": "imp", "type": "dir", "content": "import"}})
		case path == "/nodes/n3/storage/imp/content":
			write([]any{map[string]any{"volid": "imp:import/pc-import-p2-abc.qcow2", "content": "import", "size": 1, "ctime": time.Now().Add(-24 * time.Hour).Unix()}})
		case isPool:
			write(map[string]any{"poolid": pool, "members": []any{}})
		case path == "/access/permissions" && r.URL.Query().Get("path") == "/access":
			write(map[string]any{"/access": map[string]int{"Sys.Audit": 0}})
		case path == "/access/permissions":
			write(map[string]any{r.URL.Query().Get("path"): map[string]int{"SDN.Audit": 1}})
		default:
			write([]any{})
		}
	}))
	t.Cleanup(srv.Close)
	mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL, "region": "r", "importStorage": "imp"}})
	for i := range 3 {
		mustInsert(t, s.db, "project", pgdoc.M{"_id": fmt.Sprintf("p%d", i+1), "status": project.StatusEnabled, "services": []any{pgdoc.M{"serviceId": "s"}}})
	}
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "p@pve!t", Secret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	seeds := pve.NewSeedArtifactRepo(s.db)
	s.job = syncjob.New(project.NewRepo(s.db), externalservice.NewService(externalservice.NewRepo(s.db), textcrypt.New("k")), cloud.NewRepo(s.db), nil).
		WithProxmoxFactory(func(es *externalservice.ExternalService) (*pve.Service, error) {
			return &pve.Service{C: c, ServiceID: es.ID, PoolPrefix: "pc-", SeedArtifacts: seeds}, nil
		})
	return s
}

// A run asks each node once for the files of cut imports, however many projects the provider has, and still removes the
// file of every project.
func TestSyncListsTheImportStoreOnce(t *testing.T) {
	s := newSyncLimitSite(t)
	if _, err := s.job.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	asked := s.take()
	for _, node := range []string{"n1", "n2", "n3"} {
		if n := asked["GET /nodes/"+node+"/storage/imp/content"]; n != 1 {
			t.Errorf("the import store of %s was listed %d times, want once", node, n)
		}
	}
	if n := asked["DELETE /nodes/n3/storage/imp/content/import/pc-import-p2-abc.qcow2"]; n != 1 {
		t.Errorf("the file of p2 was deleted %d times, want once", n)
	}
}

// The projects of a site need more time than a run has. The passes over the provider run all the same: the firewall check,
// the end of a dead seed claim, the load balancers. What deletes on the word of a list waits for a run that saw every
// project, and the run says that it was cut.
func TestSyncRunsTheProviderPassesAfterACutWalk(t *testing.T) {
	s := newSyncLimitSite(t)
	slow, balancers, stale := true, 0, 0
	s.job.WithStoppedServers(func(ctx context.Context, _ *pve.Service, _ *externalservice.ExternalService, _ string) error {
		if slow {
			<-ctx.Done()
		}
		return ctx.Err()
	}).
		WithLoadBalancers(func(ctx context.Context, _ *pve.Service, _ *externalservice.ExternalService) error {
			balancers++
			return ctx.Err()
		}).
		WithStaleSeeds(func(context.Context, *pve.Service, *externalservice.ExternalService) error { stale++; return nil })
	mustInsert(t, s.db, "pveSeedOperation", pgdoc.M{"_id": "s", "claim": "left", "serviceId": "s", "owner": "", "startedAt": time.Now().UTC().Add(-time.Hour)})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := s.job.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "after 0 of 3") {
		t.Errorf("the cut run answered %v", err)
	}
	if ctx.Err() != nil {
		t.Error("the walk took the whole time of the run")
	}
	if n := s.take()["GET /cluster/firewall/options"]; n == 0 {
		t.Error("the firewall was not checked")
	}
	var claim pgdoc.M
	if found, err := s.db.C("pveSeedOperation").Get(t.Context(), "s", &claim); err != nil || found {
		t.Errorf("the dead seed claim is still there: %v %v", found, err)
	}
	if balancers != 1 || stale != 0 {
		t.Errorf("after a cut walk: load balancer passes %d, want 1; seed sweeps %d, want none", balancers, stale)
	}

	slow = false
	if _, err := s.job.Run(t.Context()); err != nil || balancers != 2 || stale != 1 {
		t.Errorf("a whole run: %v, load balancer passes %d, seed sweeps %d", err, balancers, stale)
	}
}
