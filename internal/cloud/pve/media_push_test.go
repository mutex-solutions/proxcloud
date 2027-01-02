package pve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMediaUploadStreamsExactLengthAndRequiresTask(t *testing.T) {
	for _, task := range []string{"", "UPID:pve:00000000:00000000:00000000:imgcopy::user@pve!test:"} {
		body := "ISO bytes"
		c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/api2/json/nodes/pve/storage/iso/upload" || r.ContentLength <= int64(len(body)) {
				t.Errorf("unexpected request: %s %s length=%d", r.Method, r.URL.Path, r.ContentLength)
				return
			}
			mr, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			first, err := mr.NextPart()
			if err != nil || first.FormName() != "content" {
				t.Error("missing ISO content field", err)
				return
			}
			kind, _ := io.ReadAll(first)
			file, err := mr.NextPart()
			if err != nil || string(kind) != "iso" || file.FormName() != "filename" || file.FileName() != "pc-row-1.iso" {
				t.Error("unexpected multipart file", err)
				return
			}
			data, err := io.ReadAll(file)
			if err != nil || string(data) != body {
				t.Errorf("incorrect staged bytes: %q %v", data, err)
			}
			fmt.Fprintf(w, `{"data":%q}`, task)
		})
		got, err := c.UploadMedia(t.Context(), "pve", "iso", "pc-row-1.iso", strings.NewReader(body), int64(len(body)))
		if string(got) != task || (err == nil) != (task != "") {
			t.Fatalf("task=%q: got %q, %v", task, got, err)
		}
	}
}

func TestMediaUnknownCopyBlocksImageAndTemplateUploads(t *testing.T) {
	b := newImportCluster(t)
	held := false
	b.s.FirewallLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		held = true
		return ctx, func() { held = false }, true, nil
	}
	b.s.UploadHold = func(context.Context) error {
		if !held {
			t.Fatal("checked journal before obtaining the shared lock")
		}
		return errors.New("unsettled copy")
	}
	wantConflict(t, firstErr(b.s.ImportImage(t.Context(), "project", goodImport())), "unfinished customer ISO")
	if held || b.uploaded != nil {
		t.Fatal("image upload started or lock leaked")
	}
	_, _, err := b.s.LockImportUpload(t.Context()) // template updater uses this same entry point
	wantConflict(t, err, "unfinished customer ISO")
	if held {
		t.Fatal("template upload lock leaked")
	}
}

func TestMediaReferenceVeto(t *testing.T) {
	for _, tc := range []struct {
		name, config, pending string
		allowed               bool
		lock                  string
	}{
		{"another guest under a backup", `{"name":"vm","lock":"backup"}`, `[]`, true, "backup"},
		{"another guest under a cut snapshot", `{"name":"vm","lock":"snapshot"}`, `[]`, true, "snapshot"},
		{"current under a backup", `{"lock":"backup","sata4":"store:iso/pc-1.iso,media=cdrom"}`, `[]`, false, "backup"},
		{"a clone", `{"name":"vm","lock":"clone"}`, `[]`, false, "clone"},
		{"locked since the list", `{"name":"vm","lock":"rollback"}`, `[]`, false, ""},
		{"clear", `{"name":"vm"}`, `[]`, true, ""},
		{"current", `{"sata4":"store:iso/pc-1.iso,media=cdrom"}`, `[]`, false, ""},
		{"pending", `{"name":"vm"}`, `[{"pending":"store:iso/pc-1.iso,media=cdrom"}]`, false, ""},
		{"unknown", `{"name":"vm"}`, `null`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				var data string
				switch r.URL.Path {
				case "/api2/json/cluster/resources":
					data = fmt.Sprintf(`[{"type":"qemu","node":"n","vmid":100,"pool":"pc-p1","lock":%q}]`, tc.lock)
				case "/api2/json/nodes/n/qemu/100/config":
					data = tc.config
				case "/api2/json/nodes/n/qemu/100/pending":
					data = tc.pending
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					return
				}
				fmt.Fprintf(w, `{"data":%s}`, data)
			})
			s := &Service{C: c, PoolPrefix: "pc-"}
			for _, project := range []string{"", "p1"} { // an ISO of the catalog, and one of the guest's own project
				err := s.MediaUnreferenced(t.Context(), project, "pc-1.iso")
				if (err == nil) != tc.allowed {
					t.Fatalf("project %q: got %v", project, err)
				}
				if tc.lock == "clone" && !strings.Contains(err.Error(), "guest 100 on node n is locked (clone)") {
					t.Fatalf("the operator is not told which guest: %v", err)
				}
			}
		})
	}
}

// What is not known of another project's server does not hold a project's ISO. A reference does, wherever it is, and so
// does all that is unsure in the project's own pool, in no pool of a project, and for an ISO of the catalog.
func TestMediaHeldByAGuest(t *testing.T) {
	const with = `{"name":"vm","sata4":"store:iso/pc-1.iso,media=cdrom"}`
	for _, tc := range []struct {
		name, pool, lock, config string // config "" cannot be read
		project, catalog         string // why it is held, "" = it is not
	}{
		{"another project's, locked", "pc-p2", "migrate", `{"name":"vm","lock":"migrate"}`, "", "is locked"},
		{"another project's, on a dead node", "pc-p2", "", "", "", "cannot be read"},
		{"another project's, locked, with the ISO", "pc-p2", "backup", with, "has the ISO", "has the ISO"},
		{"its own, locked", "pc-p1", "", `{"name":"vm","lock":"rollback"}`, "qm unlock 100", "is locked"},
		{"its own, lock in the list alone", "pc-p1", "clone", `{"name":"vm"}`, "is locked", "is locked"},
		{"its own, on a dead node", "pc-p1", "", "", "cannot be read", "cannot be read"},
		{"its own, under a backup, with the ISO", "pc-p1", "backup", with, "has the ISO", "has the ISO"},
		{"its own, backup ended since the list", "pc-p1", "backup", `{"name":"vm"}`, "is locked (backup)", "is locked (backup)"},
		{"in no pool, locked", "", "migrate", `{"name":"vm","lock":"migrate"}`, "", "is locked"},
		{"in no pool, on a dead node", "", "", "", "cannot be read", "cannot be read"},
		{"in the operator's pool, on a dead node", "ops", "", "", "cannot be read", "cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{PoolPrefix: "pc-", C: mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
				case path == "/cluster/resources" && r.URL.Query().Get("type") == "node":
					fmt.Fprint(w, `{"data":[{"type":"node","node":"n","status":"online"},{"type":"node","node":"dead","status":"offline"}]}`)
				case path == "/cluster/resources":
					fmt.Fprintf(w, `{"data":[{"type":"qemu","node":"n","vmid":100,"pool":%q,"lock":%q},{"type":"qemu","node":"dead","vmid":200,"pool":"pc-p3"}]}`, tc.pool, tc.lock)
				case strings.HasPrefix(path, "/nodes/dead/"):
					t.Errorf("asked a dead node about another project's server: %s", path)
					w.WriteHeader(595)
				case tc.config == "":
					w.WriteHeader(595)
				case path == "/nodes/n/qemu/100/config":
					fmt.Fprintf(w, `{"data":%s}`, tc.config)
				default:
					fmt.Fprint(w, `{"data":[]}`)
				}
			})}
			for project, want := range map[string]string{"p1": tc.project, "": tc.catalog} {
				err := s.MediaUnreferenced(t.Context(), project, "pc-1.iso")
				var held *MediaHeldError
				if want == "" && err != nil || want != "" && (!errors.As(err, &held) || held.VMID != 100 || held.Node != "n" || !strings.Contains(held.Reason, want)) {
					t.Errorf("project %q: %v, want %q", project, err, want)
				}
			}
		})
	}
}

func TestMediaLostTaskNeedsEveryEntryNode(t *testing.T) {
	const up = "UPID:entry:1:2:3:imgcopy::portal@pve!media:"
	const task = `{"node":"entry","type":"imgcopy","starttime":3,"user":"portal@pve!media","upid":"` + up + `"}`
	for _, tc := range []struct {
		name, page, status string
		idle               bool
	}{
		{"idle", `[]`, "", true},
		{"null", `null`, "", false},
		{"partial", `[],"total":1`, "", false},
		{"malformed", `[{}]`, "", false},
		{"truncated", `[` + strings.Repeat(task+",", 499) + task + `]`, "", false},
		{"running", `[` + task + `]`, `{"status":"running"}`, false},
		{"unknown", `[` + task + `]`, `null`, false},
		{"wrong worker", `[` + task + `]`, `{"status":"stopped","exitstatus":"OK","node":"destination"}`, false},
		{"just stopped", `[` + task + `]`, `{"status":"stopped","exitstatus":"OK"}`, true},
		{"filtered", `[]`, "", false},
		{"offline", `[]`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected write: %s", r.Method)
				}
				var data string
				switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
				case "/nodes":
					data = `[{"node":"entry","status":"online"},{"node":"destination","status":"online"}]`
					if tc.name == "offline" {
						data = strings.Replace(data, "online", "offline", 1)
					}
				case "/cluster/status":
					data = `[{"type":"node","name":"destination"},{"type":"node","name":"entry"}]`
				case "/access/permissions":
					path := r.URL.Query().Get("path")
					data = fmt.Sprintf(`{%q:{"Sys.Audit":0}}`, path)
					if tc.name == "filtered" && path == "/nodes/entry" {
						data = `{}`
					}
				case "/nodes/destination/tasks":
					data = `[]`
				case "/nodes/entry/tasks":
					if r.URL.Query().Get("source") != "active" || r.URL.Query().Get("typefilter") != "imgcopy" {
						t.Error("not checking active uploads")
					}
					data = tc.page
				case "/nodes/entry/tasks/" + up + "/status":
					data = tc.status
				default:
					t.Errorf("unexpected read %s", r.URL.Path)
				}
				fmt.Fprintf(w, `{"data":%s}`, data)
			})
			if got := c.MediaCopiesIdle(t.Context(), "destination", "destination,entry"); got != tc.idle {
				t.Fatalf("idle=%v", got)
			}
			if tc.idle && c.MediaCopiesIdle(t.Context(), "destination", "destination,entry,missing") {
				t.Error("changed membership accepted")
			}
		})
	}
}
