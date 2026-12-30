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
	b.s.HolderLock = func(context.Context, string, time.Duration, time.Duration) (func(), bool, error) {
		held = true
		return func() { held = false }, true, nil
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
	_, err := b.s.LockImportUpload(t.Context()) // template updater uses this same entry point
	wantConflict(t, err, "unfinished customer ISO")
	if held {
		t.Fatal("template upload lock leaked")
	}
}

func TestMediaReferenceVeto(t *testing.T) {
	for _, tc := range []struct {
		name, config, pending string
		allowed               bool
	}{
		{"clear", `{"name":"vm"}`, `[]`, true},
		{"current", `{"sata4":"store:iso/pc-1.iso,media=cdrom"}`, `[]`, false},
		{"pending", `{"name":"vm"}`, `[{"pending":"store:iso/pc-1.iso,media=cdrom"}]`, false},
		{"unknown", `{"name":"vm"}`, `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mediaTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				var data string
				switch r.URL.Path {
				case "/api2/json/cluster/resources":
					data = `[{"type":"qemu","node":"n","vmid":100}]`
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
			if err := c.MediaUnreferenced(t.Context(), "pc-1.iso"); (err == nil) != tc.allowed {
				t.Fatalf("got %v", err)
			}
		})
	}
}
