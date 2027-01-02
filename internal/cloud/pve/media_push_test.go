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
					data = fmt.Sprintf(`[{"type":"qemu","node":"n","vmid":100,"lock":%q}]`, tc.lock)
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
			err := c.MediaUnreferenced(t.Context(), "pc-1.iso")
			if (err == nil) != tc.allowed {
				t.Fatalf("got %v", err)
			}
			if tc.lock == "clone" && !strings.Contains(err.Error(), "guest 100 on node n is locked (clone)") {
				t.Fatalf("the operator is not told which guest: %v", err)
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
