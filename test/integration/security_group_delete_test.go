//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// groupUsersPVE fakes group gaaa of project p1 and two servers of the project, web and db, whose firewalls may name
// it. It records every write.
type groupUsersPVE struct {
	mu     sync.Mutex
	refs   map[int]bool // vmid -> its firewall names gaaa
	writes []string
}

func (f *groupUsersPVE) service(t *testing.T) *pve.Service {
	t.Helper()
	write := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api2/json/cluster/resources", func(w http.ResponseWriter, _ *http.Request) {
		write(w, []any{
			map[string]any{"type": "qemu", "vmid": 101, "node": "pve1", "name": "web", "pool": "pc-p1", "status": "running"},
			map[string]any{"type": "qemu", "vmid": 102, "node": "pve1", "name": "db", "pool": "pc-p1", "status": "running"},
		})
	})
	mux.HandleFunc("GET /api2/json/cluster/firewall/groups", func(w http.ResponseWriter, _ *http.Request) {
		write(w, []any{map[string]any{"group": "gaaa", "comment": "st:p1:web"}})
	})
	mux.HandleFunc("GET /api2/json/cluster/firewall/groups/gaaa", func(w http.ResponseWriter, _ *http.Request) {
		write(w, []any{})
	})
	mux.HandleFunc("GET /api2/json/nodes/pve1/tasks", func(w http.ResponseWriter, _ *http.Request) { write(w, []any{}) }) // no clone runs
	// A delete then drops the member sets no rule names any more: none here.
	mux.HandleFunc("GET /api2/json/cluster/firewall/ipset", func(w http.ResponseWriter, _ *http.Request) {
		write(w, []any{})
	})
	mux.HandleFunc("GET /api2/json/nodes/pve1/qemu/{vmid}/firewall/rules", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []any{}
		if f.refs[map[string]int{"101": 101, "102": 102}[r.PathValue("vmid")]] {
			out = append(out, map[string]any{"pos": 0, "type": "group", "action": "gaaa", "enable": 1})
		}
		write(w, out)
	})
	mux.HandleFunc("DELETE /api2/json/cluster/firewall/groups/gaaa", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		write(w, nil)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			t.Errorf("unexpected PVE call %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// A group a server still names is not deleted: Proxmox would take the delete, and the node of that server would stop
// applying firewall changes (spike V9). The tenant gets 409 naming every server that uses it, and nothing is written.
func TestSecurityGroupDeleteNamesEveryServerThatUsesIt(t *testing.T) {
	fake := &groupUsersPVE{refs: map[int]bool{101: true, 102: true}}
	g, _ := newSGRigOn(t, fake.service(t))
	del := func() (int, string) {
		req := httptest.NewRequest(http.MethodDelete, "/project/p1/cloud/"+g.rowID, nil)
		req = req.WithContext(httpx.WithRC(context.Background(), &httpx.RequestContext{Sub: "owner-sub"}))
		w := httptest.NewRecorder()
		g.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	code, body := del()
	if code != http.StatusConflict || !strings.Contains(body, "in use by servers ") || !strings.Contains(body, "web") || !strings.Contains(body, "db") {
		t.Fatalf("delete of a group two servers name: %d %s, want 409 naming web and db", code, body)
	}
	if len(fake.writes) != 0 {
		t.Fatalf("a refused delete wrote %v", fake.writes)
	}

	fake.mu.Lock()
	fake.refs = map[int]bool{}
	fake.mu.Unlock()
	if code, body := del(); code != http.StatusAccepted || !slices.Equal(fake.writes, []string{"DELETE /api2/json/cluster/firewall/groups/gaaa"}) {
		t.Fatalf("delete of a group no server names: %d %s, wrote %v", code, body, fake.writes)
	}
}
