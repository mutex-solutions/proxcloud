package pve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestMediaNodesRequireExactQualification(t *testing.T) {
	var paths []string
	c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var data string
		switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "/nodes":
			data = `[{"node":"a","status":"online"},{"node":"b","status":"online"},{"node":"c","status":"offline"}]`
		case "/nodes/a/version":
			data = `{"version":"9.2.1","release":"9.2","repoid":"tested"}`
		case "/nodes/b/version":
			data = `{"version":"9.2.1","release":"9.2","repoid":"untested"}`
		case "/nodes/a/storage", "/nodes/b/storage":
			data = `[{"storage":"media","content":"iso","active":1,"enabled":1}]`
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	})
	got, err := c.MediaNodes(context.Background(), "media")
	if err != nil || len(got) != 3 || slices.ContainsFunc(got, func(n MediaNodeCheck) bool { return n.Problem == "" }) {
		t.Fatalf("unproven production builds must be rejected: %+v, %v", got, err)
	}
	got, err = c.mediaNodes(context.Background(), "media", map[MediaBuild]bool{{"9.2.1", "9.2", "tested"}: true})
	if err != nil || len(got) != 3 || got[0].Problem != "" || !strings.Contains(got[1].Problem, "S6") || !strings.Contains(got[2].Problem, "not online") {
		t.Fatalf("exact node qualification: %+v, %v", got, err)
	}
	if !slices.Contains(paths, "/api2/json/nodes/b/storage") {
		t.Fatalf("live storage not queried on b: %v", paths)
	}
}

func TestMediaStoreRequiresDedicatedBacking(t *testing.T) {
	media := mediaStorageDef{StorageDef: StorageDef{Storage: "media", Content: "iso", Type: "dir", Nodes: "pve1"}, Path: "/mnt/media"}
	local := mediaStorageDef{StorageDef: StorageDef{Storage: "other"}, Path: "/var/lib/vz"}
	if got := mediaStoreProblem([]mediaStorageDef{media, local}, "media"); got != "" {
		t.Fatal(got)
	}
	local.Path = "/mnt/media/subdir"
	if got := mediaStoreProblem([]mediaStorageDef{media, local}, "media"); !strings.Contains(got, "overlaps") {
		t.Fatalf("overlap not rejected: %q", got)
	}
	media.Nodes = "pve1,pve2"
	if got := mediaStoreProblem([]mediaStorageDef{media}, "media"); !strings.Contains(got, "one node") {
		t.Fatalf("multi-node local store accepted: %q", got)
	}
}

func TestMediaStorePrivilegesRejectsVisibleKubernetesToken(t *testing.T) {
	portal := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"/storage/media":{"Datastore.AllocateTemplate":0,"Datastore.Audit":0,"Datastore.Allocate":0}}}`)
	})
	visible := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"/storage/media":{"Datastore.Audit":0}}}`)
	})
	fenced := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{}}`)
	})
	ctx := context.Background()
	if err := portal.MediaStorePrivileges(ctx, "media", fenced, fenced); err != nil {
		t.Fatal(err)
	}
	if err := portal.MediaStorePrivileges(ctx, "media", visible, nil); err == nil || !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("visible Kubernetes token not rejected: %v", err)
	}
	if err := fenced.MediaStorePrivileges(ctx, "media", fenced, nil); err == nil || !strings.Contains(err.Error(), "PVEDatastoreAdmin") {
		t.Fatalf("missing platform rights not rejected: %v", err)
	}
}

func mediaTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	c, err := New(Config{APIURL: s.URL, TokenID: "user@pve!test", Secret: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
