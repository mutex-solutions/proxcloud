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
		case "/nodes/a/apt/versions":
			fmt.Fprint(w, mediaPackageRows)
			return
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

// The release's own maps, without a test entry: the measured build opens the
// four Linux and BSD cells, and nothing near it does.
func TestMediaReleaseQualification(t *testing.T) {
	const build = `{"version":"9.3.1","release":"9.3","repoid":"4cbab754a7da645d"}`
	for name, tc := range map[string]struct{ version, packages, problem string }{
		"measured build":                      {build, mediaPackageRows, ""},
		"newer packages":                      {build, strings.NewReplacer("9.2.24", "9.10.0", "9.1.26", "9.2.0").Replace(mediaPackageRows), ""},
		"another build":                       {strings.Replace(build, "4cbab", "5cbab", 1), mediaPackageRows, "S6"},
		"old qemu-server, newer one on offer": {build, strings.Replace(mediaPackageRows, `"OldVersion":"9.2.24"`, `"OldVersion":"9.2.9"`, 1), "qemu-server 9.2.24"},
		"old storage library":                 {build, strings.ReplaceAll(mediaPackageRows, "9.1.26", "9.1.25"), "libpve-storage-perl 9.1.26"},
		"package not listed":                  {build, `{"data":[]}`, "qemu-server"},
		"packages unreadable":                 {build, "", "Sys.Audit"},
	} {
		c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
			case "/nodes":
				fmt.Fprint(w, `{"data":[{"node":"a","status":"online"}]}`)
			case "/nodes/a/version":
				fmt.Fprintf(w, `{"data":%s}`, tc.version)
			case "/nodes/a/storage":
				fmt.Fprint(w, `{"data":[{"storage":"media","content":"iso","active":1,"enabled":1}]}`)
			case "/nodes/a/apt/versions":
				if tc.packages == "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				fmt.Fprint(w, tc.packages)
			}
		})
		nodes, err := c.MediaNodes(t.Context(), "media")
		if err != nil || len(nodes) != 1 || (nodes[0].Problem == "") != (tc.problem == "") || !strings.Contains(nodes[0].Problem, tc.problem) {
			t.Errorf("%s: %+v, %v", name, nodes, err)
			continue
		}
		want := []MediaHardware{}
		if tc.problem == "" {
			want = []MediaHardware{{MediaBIOS, false}, {MediaBIOS, true}, {MediaUEFI, false}, {MediaUEFI, true}}
		}
		s := &Service{MediaProfiles: MediaProfiles{BIOS: true, UEFI: true, Windows: true}}
		if got := s.InstallHardware(nodes, map[string]bool{"a": true}); !slices.Equal(got, want) {
			t.Errorf("%s: hardware %v", name, got)
		}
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
	// The seed inventory has to read every storage ACL path, so its token may see the store, but not change it.
	if err := portal.MediaStorePrivileges(ctx, "media", fenced, visible); err != nil {
		t.Fatal(err)
	}
	if err := portal.MediaStorePrivileges(ctx, "media", fenced, portal); err == nil || !strings.Contains(err.Error(), "seed inventory") {
		t.Fatalf("writing seed inventory token not rejected: %v", err)
	}
	if err := portal.MediaStorePrivileges(ctx, "media", nil, nil); err == nil || !strings.Contains(err.Error(), CAPITokenID) {
		t.Fatalf("missing Kubernetes token secret: %v", err)
	}
	if err := portal.MediaStorePrivileges(ctx, "media", visible, nil); err == nil || !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("visible Kubernetes token not rejected: %v", err)
	}
	if err := fenced.MediaStorePrivileges(ctx, "media", fenced, nil); err == nil || !strings.Contains(err.Error(), "PVEDatastoreAdmin") {
		t.Fatalf("missing platform rights not rejected: %v", err)
	}
}

// The same reader passes both checks: the ISO store's own ACL row is one of the paths the seed inventory must see.
func TestSeedInventoryCoexistsWithTheMediaStore(t *testing.T) {
	granted := map[string]string{"/access": "Sys.Audit", "/": "Sys.Audit", "/nodes": "Sys.Audit", "/vms": "VM.Audit", "/pool": "VM.Audit",
		"/storage": "Datastore.Audit", "/storage/media": "Datastore.Audit"}
	reader := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access/acl") {
			fmt.Fprint(w, `{"data":[{"path":"/storage/media","type":"user","ugid":"portal@pve","roleid":"PVEDatastoreAdmin","propagate":0}]}`)
			return
		}
		p := r.URL.Query().Get("path")
		fmt.Fprintf(w, `{"data":{%q:{%q:1}}}`, p, granted[p])
	})
	portal := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"/storage/media":{"Datastore.AllocateTemplate":0,"Datastore.Audit":0,"Datastore.Allocate":0}}}`)
	})
	fenced := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{}}`) })
	if err := portal.MediaStorePrivileges(t.Context(), "media", fenced, reader); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.proveSeedVisibility(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A hidden store still blocks seed cleanup: the inventory is never assumed complete.
	granted["/storage/media"] = "None"
	if _, err := reader.proveSeedVisibility(t.Context()); err == nil {
		t.Fatal("an unreadable store passed the seed inventory")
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
