package metal_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

const isoOrder = `{"name":"db-1","class":"standard","image":"iso","networkId":"v1"}`

type isoFixture struct {
	*orderFixture
	repo *media.Repo
	dir  string
	disc []byte
	sum  string
}

func newISOFixture(t *testing.T) *isoFixture {
	t.Helper()
	f := &isoFixture{orderFixture: newOrderFixture(t), dir: t.TempDir(), disc: make([]byte, 40<<10)}
	copy(f.disc[16*2048:], "\x01CD001")
	sum := sha256.Sum256(f.disc)
	f.sum, f.repo = hex.EncodeToString(sum[:]), media.NewRepo(f.db)
	if err := os.Chmod(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.Ensure(f.ctx); err != nil {
		t.Fatal(err)
	}
	var es pgdoc.M
	if _, err := f.db.C("externalService").Get(f.ctx, "pve-1", &es); err != nil {
		t.Fatal(err)
	}
	cfg := es["config"].(map[string]any)
	cfg["media"] = pgdoc.M{"offered": true, "storage": "pc-media", "stagingGiB": 1, "maxGiB": 1, "url": true}
	if _, err := f.db.C("externalService").SetByID(f.ctx, "pve-1", pgdoc.M{"config": cfg}, nil); err != nil {
		t.Fatal(err)
	}
	f.h.SetPVEMedia(f.repo, f.dir)
	f.h.SetPVEReservations(project.NewPVEReservationRepo(f.db))
	r := f.b.runner
	iso, err := metal.NewISO("http://bmc-side.example", "https://api.example", "platform-key", f.h.OpenInstallISO)
	if err != nil {
		t.Fatal(err)
	}
	r.ISO, r.DNS, f.b.engine.isoIP = iso, []string{"192.0.2.53"}, "10.2.3.10"
	f.h.SetMetalRentals(project.MetalRentals{Runner: r, Classes: []metal.Class{{Slug: "standard", Name: "Standard", VCPUs: 16, RAMMB: 65536, DiskGB: 960}}, Images: []project.MetalImage{{ID: "debian", Name: "Debian"}}, Orders: true,
		OpenURL: func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
			return &safeurl.Source{Body: io.NopCloser(bytes.NewReader(f.disc)), Size: int64(len(f.disc))}, nil
		}})
	if err := f.s.SetProjectLimit(f.ctx, "p", 1); err != nil {
		t.Fatal(err)
	}
	return f
}

// held is what the staging volume and its books hold.
func (f *isoFixture) held() (files, rows int) {
	f.t.Helper()
	names, err := filepath.Glob(f.dir + "/pc-iso-*")
	if err != nil {
		f.t.Fatal(err)
	}
	list, err := f.repo.List(f.ctx, pgdoc.M{"projectId": "p"})
	if err != nil {
		f.t.Fatal(err)
	}
	return len(names), len(list)
}

// recover is the first look of the recovery pass, as after a start of the API.
func (f *isoFixture) recover() {
	ctx, cancel := context.WithTimeout(f.ctx, time.Second)
	defer cancel()
	f.h.RunMediaRecovery(ctx, slog.New(slog.DiscardHandler))
}

func (f *isoFixture) allow() {
	f.t.Helper()
	if err := f.s.SetProjectISO(f.ctx, "p", true); err != nil {
		f.t.Fatal(err)
	}
}

func (f *isoFixture) public(want int, method, raw string) string {
	f.t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		f.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequest(method, strings.TrimPrefix(u.Path, "/api/v1"), nil))
	if w.Code != want {
		f.t.Fatalf("%s: %d, want %d", method, w.Code, want)
	}
	return w.Body.String()
}

func TestBareMetalISOFromURL(t *testing.T) {
	f := newISOFixture(t)
	if offer, _ := f.call(200, "owner", "GET", "p/baremetal/offers", "", ""); len(offer["images"].([]any)) != 1 {
		t.Fatalf("offered without the operator's word: %v", offer)
	}
	f.refused(400, "Unknown image", "owner", "POST", "p/baremetal", isoOrder, "k")
	f.allow()
	if offer, _ := f.call(200, "owner", "GET", "p/baremetal/offers", "", ""); len(offer["images"].([]any)) != 2 {
		t.Fatalf("not offered: %v", offer)
	}
	f.refused(400, "takes no SSH key", "owner", "POST", "p/baremetal", strings.Replace(orderBody, "debian", "iso", 1), "k")
	f.nothingTaken("refused")

	f.b.engine.calls = nil
	x, _ := f.call(202, "owner", "POST", "p/baremetal", isoOrder, "k")
	id := x["id"].(string)
	at := "p/baremetal/" + id
	f.shows(id, map[string]any{"state": "installing", "step": "waiting_for_iso", "ip": "10.2.3.10"})
	good := fmt.Sprintf(`{"url":"https://example.org/x.iso?signed=secret","sha256":"%s"}`, f.sum)
	f.refused(403, "permission", "viewer", "GET", at+"/iso", "", "")
	f.refused(403, "permission", "viewer", "POST", at+"/iso", good, "")
	f.refused(404, "not found", "owner", "GET", "other/baremetal/"+id+"/iso", "", "")
	f.refused(404, "not found", "owner", "POST", "other/baremetal/"+id+"/iso", good, "")
	f.refused(409, "not running", "owner", "POST", at+"/installed", "", "")
	info, _ := f.call(200, "owner", "GET", at+"/iso", "", "")
	finish, _ := info["finishUrl"].(string)
	if !strings.HasPrefix(finish, "https://api.example/api/v1/metal/installed/") || info["ip"] != "10.2.3.10" || info["gateway"] != "10.2.3.1" || info["cidr"] != "10.2.3.0/24" || info["mtu"] != 1430.0 || fmt.Sprint(info["dns"]) != "[192.0.2.53]" || info["serviceId"] != "pve-1" || info["deadline"] == nil {
		t.Fatalf("%v", info)
	}

	// What is wrong with the ISO is said at once. Nothing of it reaches the machine and nothing is kept.
	for body, why := range map[string]string{
		`{}`: "either mediaId", `{"url":"https://example.org/x.iso"}`: "either mediaId", `{"mediaId":"a","sha256":"b"}`: "either mediaId", `{"x":1}`: "invalid request body",
		strings.Replace(good, f.sum, "abc", 1):                   "64-character",
		strings.Replace(good, f.sum, strings.Repeat("0", 64), 1): "does not match the supplied digest",
	} {
		f.refused(400, why, "owner", "POST", at+"/iso", body, "")
	}
	disc := f.disc
	f.disc = make([]byte, len(disc))
	f.refused(400, "does not contain an ISO", "owner", "POST", at+"/iso", good, "")
	f.disc = disc
	if files, rows := f.held(); files != 0 || rows != 0 || len(f.b.engine.calls) != 0 {
		t.Fatalf("%d files, %d rows, calls %v", files, rows, f.b.engine.calls)
	}
	if err := f.s.SetProjectISO(f.ctx, "p", false); err != nil {
		t.Fatal(err)
	}
	f.refused(403, "may not install", "owner", "POST", at+"/iso", good, "")
	f.allow()

	x, raw := f.call(202, "owner", "POST", at+"/iso", good, "")
	if x["step"] != "checking" || strings.Contains(raw, "secret") {
		t.Fatal(raw)
	}
	f.refused(409, "has its ISO already", "owner", "POST", at+"/iso", good, "")
	if list, err := f.repo.List(f.ctx, pgdoc.M{}); err != nil || len(list) != 1 || list[0].Source != media.MetalSource || strings.Contains(fmt.Sprint(list), "secret") {
		t.Fatalf("%+v %v", list, err)
	}
	if lib, _ := f.call(200, "owner", "GET", "p/media", "", ""); len(lib["list"].([]any)) != 0 {
		t.Fatalf("the library shows it: %v", lib)
	}
	f.b.until("install_iso_run")
	f.recover()
	if got := f.public(200, "GET", f.b.engine.image); got != string(f.disc) {
		t.Fatalf("served %d bytes", len(got))
	}
	f.shows(id, map[string]any{"state": "installing", "step": "running_installer"})
	f.refused(403, "permission", "viewer", "POST", at+"/installed", "", "")
	f.call(202, "owner", "POST", at+"/installed", "", "")
	f.b.drain()
	f.shows(id, map[string]any{"state": "delivered", "image": "iso", "fault": nil})
	f.public(404, "GET", f.b.engine.image)
	f.public(404, "POST", finish)
	f.recover()
	if files, rows := f.held(); files != 0 || rows != 0 {
		t.Fatalf("%d files and %d rows are left", files, rows)
	}
}

// A gateway that gives up on the request while the ISO is downloaded does not stop the installation.
func TestBareMetalISODownloadOutlastsItsRequest(t *testing.T) {
	f := newISOFixture(t)
	f.allow()
	ctx, leave := context.WithCancel(f.ctx)
	defer leave()
	f.h.SetMetalRentals(project.MetalRentals{Runner: f.b.runner, Classes: []metal.Class{{Slug: "standard", Name: "Standard", VCPUs: 16, RAMMB: 65536, DiskGB: 960}}, Orders: true,
		OpenURL: func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
			leave()
			return &safeurl.Source{Body: io.NopCloser(bytes.NewReader(f.disc)), Size: int64(len(f.disc))}, nil
		}})
	x, _ := f.call(202, "owner", "POST", "p/baremetal", isoOrder, "k")
	id := x["id"].(string)
	r := httptest.NewRequest("POST", "/project/p/baremetal/"+id+"/iso", strings.NewReader(fmt.Sprintf(`{"url":"https://example.org/x.iso","sha256":"%s"}`, f.sum)))
	f.router.ServeHTTP(httptest.NewRecorder(), r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "owner", Email: "owner@example.org"})))
	if ctx.Err() == nil {
		t.Fatal("the ISO was not asked for")
	}
	f.shows(id, map[string]any{"state": "installing", "step": "checking"})
}

// The ISO is offered beside a class with GPUs, but not for it.
func TestBareMetalISONotForGPUs(t *testing.T) {
	f := newISOFixture(t)
	f.allow()
	f.h.SetMetalRentals(project.MetalRentals{Runner: f.b.runner, Classes: []metal.Class{{Slug: "standard", Name: "Two cards", VCPUs: 16, RAMMB: 65536, DiskGB: 960, GPUModel: "test-h100", GPUCount: 2}}, Orders: true})
	f.refused(400, "with GPUs cannot be installed from your own ISO", "owner", "POST", "p/baremetal", isoOrder, "k")
	f.nothingTaken("refused")
}

// The library's staged copy is used where it is, and outlives its own end for as long as the installation needs it.
func TestBareMetalISOFromLibrary(t *testing.T) {
	f := newISOFixture(t)
	f.allow()
	root, volume, err := media.UploadVolume(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	add := func(project string, change func(*media.Row)) string {
		t.Helper()
		row := media.Row{ID: pgdoc.NewID(), ServiceID: "pve-1", ProjectID: project, Name: "disc", State: media.Ready, Source: media.UploadSource, Size: int64(len(f.disc)), SHA256: f.sum,
			StagingBytes: int64(len(f.disc)), StageVolume: volume, UploadUntil: time.Now().Add(time.Hour).Unix(), Attempts: []media.Attempt{{Name: "pushed", Settled: true}}}
		if change != nil {
			change(&row)
		}
		if err := root.WriteFile("pc-iso-upload-"+row.ID, f.disc, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.repo.Insert(f.ctx, &row); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	x, _ := f.call(202, "owner", "POST", "p/baremetal", isoOrder, "k")
	at := "p/baremetal/" + x["id"].(string)
	send := func(id string) string { return `{"mediaId":"` + id + `"}` }
	f.refused(404, "not found", "owner", "POST", at+"/iso", send(add("other", nil)), "")
	f.refused(409, "no longer holds a copy", "owner", "POST", at+"/iso", send(add("p", func(r *media.Row) { r.StagingBytes = 0 })), "")
	f.refused(409, "no longer holds a copy", "owner", "POST", at+"/iso", send(add("p", func(r *media.Row) { r.State = media.Fetching })), "")
	f.refused(409, "no longer holds a copy", "owner", "POST", at+"/iso", send(add("p", func(r *media.Row) { r.Size++ })), "")
	id := add("p", nil)
	if n, err := f.repo.OpenUploadCount(f.ctx, "p"); err != nil || n != 1 { // the one that is uploading
		t.Fatalf("%d open uploads: %v", n, err)
	}
	f.call(202, "owner", "POST", at+"/iso", send(id), "")
	f.b.until("install_iso_run")
	expire := func() {
		t.Helper()
		if _, err := f.repo.Edit(f.ctx, "pve-1", "p", id, func(r *media.Row) error { r.UploadUntil = 1; return nil }); err != nil {
			t.Fatal(err)
		}
		f.recover()
	}
	expire()
	f.refused(409, "attached to a server", "owner", "DELETE", "p/media/"+id, "", "")
	if got := f.public(200, "GET", f.b.engine.image); got != string(f.disc) {
		t.Fatalf("served %d bytes", len(got))
	}
	f.public(204, "POST", f.b.runner.ISO.FinishURL(x["id"].(string)))
	f.b.drain()
	expire()
	row, err := f.repo.Get(f.ctx, "pve-1", "p", id)
	if err != nil || row.StagingBytes != 0 || len(row.StagedFor) != 0 || row.State != media.Ready {
		t.Fatalf("%+v %v", row, err)
	}
	if _, err := root.Stat("pc-iso-upload-" + id); !os.IsNotExist(err) {
		t.Fatalf("the staged copy is left: %v", err)
	}
}
