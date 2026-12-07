//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A request names a server by a string: the id of its row, or its VM number written as one ("102"). A serverId of
// another JSON type was read as no server named, and the request went on with another target than the one written: an
// attach put the volume back on the server it was detached from, a volume create made a volume on no server, and an
// image create said the field was missing (#778). Each is refused before the server is looked up, and nothing changes.
// A request that names its server by a string, or names none, is answered as before. Every case has a site of its own.
func TestServerIDMustBeAString(t *testing.T) {
	ctx := context.Background()
	const refused = `{"errors":{"code":400,"message":"serverId must be a string"}}`
	notStrings := []struct{ name, json string }{
		{"a number", `102`}, {"a boolean", `true`}, {"an array", `["102"]`}, {"an object", `{"id":"102"}`}, {"null", `null`},
	}
	// The two strings that name server 102, given a site's row ids.
	byString := []struct {
		name     string
		serverID func(ids map[string]string) string
	}{
		{"the VM number as a string", func(map[string]string) string { return "102" }},
		{"the row id", func(ids map[string]string) string { return ids["102"] }},
	}

	const vol, onServer102 = "local-zfs:vm-101-disk-1", "local-zfs:vm-102-disk-1"
	type volumeSite struct {
		f    *rowsPVE
		repo *cloud.Repo
		ids  map[string]string
		post func(path, body string) (int, string)
	}
	// newVolumeSite has the servers 101 and 102 and one data volume, detached from 101.
	newVolumeSite := func(t *testing.T) *volumeSite {
		t.Helper()
		f := &rowsPVE{}
		repo, ids, post := rowsSite(t, f, map[int]map[string]string{
			101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": vol + ",size=5G"},
			102: {"scsi0": "local-zfs:vm-102-disk-0,size=10G"},
		})
		return &volumeSite{f: f, repo: repo, ids: ids, post: post}
	}
	// dataVolume answers the data volume's row and its volume, read by the id the row had at the start.
	dataVolume := func(t *testing.T, s *volumeSite) (*cloud.CloudResource, map[string]any) {
		t.Helper()
		row, err := s.repo.FindByID(ctx, s.ids[vol])
		if err != nil || row == nil {
			t.Fatalf("the volume's row %s is gone: %v", s.ids[vol], err)
		}
		v, _ := row.Data["volume"].(map[string]any)
		return row, v
	}
	// untouched fails unless the volume is as it was (the same row, on its volid, detached from 101), the project has
	// its three volume rows and Proxmox got no write.
	untouched := func(t *testing.T, s *volumeSite) {
		t.Helper()
		if row, v := dataVolume(t, s); row.ExternalID != vol || v["status"] != "available" || asFloat(v["vmid"]) != 101 {
			t.Fatalf("the volume is on %s: %+v, want it on %s, available, of server 101", row.ExternalID, v, vol)
		}
		if rows, err := s.repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume); err != nil || len(rows) != 3 {
			t.Fatalf("volume rows: %d, %v, want the 3 there were", len(rows), err)
		}
		if len(s.f.writes) != 0 {
			t.Fatalf("writes to Proxmox: %v, want none", s.f.writes)
		}
	}

	t.Run("volume attach", func(t *testing.T) {
		attach := func(s *volumeSite, data string) (int, string) {
			return s.post("/cloud/"+s.ids[vol]+"/action", `{"action":"ATTACH"`+data+`}`)
		}
		for _, tt := range notStrings {
			t.Run(tt.name, func(t *testing.T) {
				s := newVolumeSite(t)
				if code, body := attach(s, `,"data":{"serverId":`+tt.json+`}`); code != http.StatusBadRequest || body != refused {
					t.Fatalf("answer = %d %s, want 400 %s", code, body, refused)
				}
				untouched(t, s)
			})
		}
		// The type is wrong whatever state the volume is in: one that is moving is not told to try again.
		t.Run("a number for a volume that is moving", func(t *testing.T) {
			s := newVolumeSite(t)
			since := time.Now().UTC().Truncate(time.Millisecond)
			if err := s.repo.MarkMoving(ctx, &cloud.CloudResource{ID: s.ids[vol]}, &since); err != nil {
				t.Fatal(err)
			}
			if code, body := attach(s, `,"data":{"serverId":102}`); code != http.StatusBadRequest || body != refused {
				t.Fatalf("answer = %d %s, want 400 %s", code, body, refused)
			}
			if row, _ := dataVolume(t, s); row.MovingSince == nil || !row.MovingSince.Equal(since) {
				t.Fatalf("the volume's move mark: %v, want the one it had, %s", row.MovingSince, since)
			}
			untouched(t, s)
		})
		for _, tt := range byString {
			t.Run(tt.name, func(t *testing.T) {
				s := newVolumeSite(t)
				if code, body := attach(s, `,"data":{"serverId":"`+tt.serverID(s.ids)+`"}`); code != http.StatusOK {
					t.Fatalf("answer = %d %s, want 200", code, body)
				}
				if row, v := dataVolume(t, s); row.ExternalID != onServer102 || v["status"] != "in-use" || asFloat(v["vmid"]) != 102 {
					t.Fatalf("the volume is on %s: %+v, want it in use on server 102", row.ExternalID, v)
				}
			})
		}
		// No server named: the volume goes back on the server it was detached from.
		for _, tt := range []struct{ name, data string }{
			{"no data", ``}, {"no serverId", `,"data":{}`}, {"an empty serverId", `,"data":{"serverId":""}`},
		} {
			t.Run(tt.name, func(t *testing.T) {
				s := newVolumeSite(t)
				if code, body := attach(s, tt.data); code != http.StatusOK {
					t.Fatalf("answer = %d %s, want 200", code, body)
				}
				s.f.mu.Lock()
				own, other := s.f.vms[101]["scsi1"], s.f.vms[102]["scsi1"]
				s.f.mu.Unlock()
				if own != vol || other != "" {
					t.Fatalf("slot scsi1 holds %q on server 101 and %q on server 102, want the volume on 101 alone", own, other)
				}
			})
		}
	})

	t.Run("volume create", func(t *testing.T) {
		create := func(s *volumeSite, serverID string) (int, string) {
			return s.post("/cloud", `{"type":"VOLUME","data":{"sizeGiB":1,"serverId":`+serverID+`}}`)
		}
		for _, tt := range notStrings {
			t.Run(tt.name, func(t *testing.T) {
				s := newVolumeSite(t)
				if code, body := create(s, tt.json); code != http.StatusBadRequest || body != refused {
					t.Fatalf("answer = %d %s, want 400 %s", code, body, refused)
				}
				untouched(t, s)
			})
		}
		for _, tt := range byString {
			t.Run(tt.name, func(t *testing.T) {
				s := newVolumeSite(t)
				if code, body := create(s, `"`+tt.serverID(s.ids)+`"`); code != http.StatusOK {
					t.Fatalf("answer = %d %s, want 200", code, body)
				}
				row, err := s.repo.FindByServiceIDAndExternalID(ctx, "svc", onServer102)
				if err != nil || row == nil {
					t.Fatalf("the row of the new volume %s: %+v, %v", onServer102, row, err)
				}
				if v, _ := row.Data["volume"].(map[string]any); v["status"] != "in-use" || asFloat(v["vmid"]) != 102 || asFloat(v["size"]) != 1 {
					t.Fatalf("the new volume: %+v, want 1 GB in use on server 102", v)
				}
			})
		}
	})

	t.Run("image create", func(t *testing.T) {
		// newImageSite has the servers 101 and 102, and what the clone of a server into an image reads: the next free
		// VM number, 200, and the clone's config.
		newImageSite := func(t *testing.T) (f *consolePVE, images func() int, ids map[string]string, create func(data string) (int, any)) {
			t.Helper()
			f = &consolePVE{routes: map[string]func(http.ResponseWriter, *http.Request){
				"GET /cluster/nextid": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":"200"}`) },
				"GET /nodes/pve1/qemu/200/config": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, `{"data":{"name":"pc-img-build-img1","scsi0":"z:vm-200-disk-0,size=8G"}}`)
				},
			}}
			repo, ids, call := consoleSite(t, f, pgdoc.M{})
			images = func() int {
				t.Helper()
				rows, err := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeImage)
				if err != nil {
					t.Fatal(err)
				}
				return len(rows)
			}
			return f, images, ids, func(data string) (int, any) {
				t.Helper()
				code, answer := call("/cloud", `{"type":"IMAGE","data":`+data+`}`)
				return code, answer["message"]
			}
		}
		for _, tt := range notStrings {
			t.Run(tt.name, func(t *testing.T) {
				f, images, _, create := newImageSite(t)
				if code, msg := create(`{"name":"img1","serverId":` + tt.json + `}`); code != http.StatusBadRequest || msg != "serverId must be a string" {
					t.Fatalf("answer = %d %v, want 400 %q", code, msg, "serverId must be a string")
				}
				if n := images(); n != 0 || len(f.writes) != 0 {
					t.Fatalf("%d images and the writes %v to Proxmox, want neither", n, f.writes)
				}
			})
		}
		// No server named: the field is missing, as the answer says.
		for _, tt := range []struct{ name, data string }{
			{"no serverId", `{"name":"img1"}`}, {"an empty serverId", `{"name":"img1","serverId":""}`},
		} {
			t.Run(tt.name, func(t *testing.T) {
				_, _, _, create := newImageSite(t)
				if code, msg := create(tt.data); code != http.StatusBadRequest || msg != "name and serverId are required" {
					t.Fatalf("answer = %d %v, want 400 %q", code, msg, "name and serverId are required")
				}
			})
		}
		for _, tt := range byString {
			t.Run(tt.name, func(t *testing.T) {
				f, images, ids, create := newImageSite(t)
				if code, msg := create(`{"name":"img1","serverId":"` + tt.serverID(ids) + `"}`); code != http.StatusOK {
					t.Fatalf("answer = %d %v, want 200 (writes %v)", code, msg, f.writes)
				}
				if n := images(); n != 1 || !slices.Contains(f.writes, "POST /nodes/pve1/qemu/102/clone") {
					t.Fatalf("%d images after the writes %v, want 1 and a clone of server 102", n, f.writes)
				}
			})
		}
	})
}
