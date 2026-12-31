package metal_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

const isoBytes = "0123456789"

// isoBench is a machine in stock, a project that may rent it, and an installer that calls the finish URL.
func isoBench(t *testing.T) *bench {
	t.Helper()
	b := rentalBench(t)
	file := filepath.Join(t.TempDir(), "iso")
	if err := os.WriteFile(file, []byte(isoBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	iso, err := metal.NewISO("http://bmc-side.example", "https://api.example", "platform-key", func(_ context.Context, project, media string) (*os.File, error) {
		if project != "p" || media != "media-1" {
			return nil, fmt.Errorf("opens %s of %s", media, project)
		}
		return os.Open(file)
	})
	if err != nil {
		t.Fatal(err)
	}
	b.runner.ISO, b.engine.isoIP = iso, "10.1.2.9"
	return b
}

func (b *bench) http(method, url, span string) *httptest.ResponseRecorder {
	b.t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/metal/iso/{token}", b.runner.ServeISO)
	r.Head("/api/v1/metal/iso/{token}", b.runner.ServeISO)
	r.Post("/api/v1/metal/installed/{token}", b.runner.ISOInstalled)
	q := httptest.NewRequest(method, url, nil)
	if span != "" {
		q.Header.Set("Range", span)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	return w
}

func (b *bench) answers(want int, method, url, span string) string {
	b.t.Helper()
	w := b.http(method, url, span)
	if w.Code != want {
		_, h := b.read()
		b.t.Fatalf("%s at step %s: %d, want %d", method, h.Step, w.Code, want)
	}
	return w.Body.String()
}

// waits is an order for an ISO that has none yet.
func (b *bench) waits(request string) (l metal.Lease) {
	b.t.Helper()
	err := b.db.WithTx(b.ctx, func(ctx context.Context) (err error) {
		if l, _, err = b.store.ReserveClass(ctx, "p", metal.RentalSelection{Site: "site", Class: "standard", Name: "db-1", Image: metal.ImageISO}, request, "customer"); err != nil {
			return err
		}
		_, _, err = b.store.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "customer", func(context.Context) error { return nil })
		return err
	})
	if err != nil {
		b.t.Fatal(err)
	}
	return l
}

func (b *bench) orderISO(request string) metal.Lease {
	b.t.Helper()
	l := b.waits(request)
	if created, err := b.runner.InstallISO(b.ctx, l.ID, "media-1", "customer"); err != nil || !created {
		b.t.Fatal(created, err)
	}
	return l
}

func TestISOInstalledAndReturned(t *testing.T) {
	b := isoBench(t)
	b.engine.calls = nil
	l := b.waits("order")
	if at, err := b.runner.ISODeadline(b.ctx, l.ID); err != nil || at == nil || time.Until(*at) < 23*time.Hour || time.Until(*at) > 24*time.Hour {
		t.Fatalf("the ISO's deadline: %v %v", at, err)
	}
	if _, _, err := b.runner.Install(b.ctx, l.ID, "customer"); !errors.Is(err, metal.ErrInvalid) {
		t.Fatalf("installed without its ISO: %v", err)
	}
	if created, err := b.runner.InstallISO(b.ctx, l.ID, "media-1", "customer"); err != nil || !created {
		t.Fatal(created, err)
	}
	if created, err := b.runner.InstallISO(b.ctx, l.ID, "media-2", "customer"); err != nil || created {
		t.Fatalf("a second ISO: %t %v", created, err)
	}
	finish := b.runner.ISO.FinishURL(l.ID)
	if at, err := b.runner.ISODeadline(b.ctx, l.ID); err != nil || at != nil {
		t.Fatalf("a deadline before the installer runs: %v %v", at, err)
	}

	// The URL of the ISO is known from the attach on; it is the same for the whole life of the lease.
	b.until("install_iso_run")
	iso := b.engine.image
	if !strings.HasPrefix(iso, "http://bmc-side.example/api/v1/metal/iso/") || !strings.HasSuffix(iso, ".iso") || !strings.HasPrefix(finish, "https://api.example/api/v1/metal/installed/") {
		t.Fatalf("%s %s", iso, finish)
	}
	for step, want := range map[string]int{"install_enroll": 404, "install_iso_disconnect": 404, "install_iso_attach": 404, "install_iso_insert": 200, "install_iso_run": 200,
		"install_iso_end": 200, "install_iso_eject": 404, "install_iso_first_boot": 404, "return_close": 404, "quarantine_power_off": 404} {
		b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{step}',to_jsonb($1::text)) WHERE ended_at IS NULL`, step)
		b.answers(want, "GET", iso, "")
		if step != "install_iso_run" {
			b.answers(404, "POST", finish, "")
		}
	}
	b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{step}','"install_iso_run"') WHERE ended_at IS NULL`)

	if got := b.answers(200, "GET", iso, ""); got != isoBytes {
		t.Fatalf("served %q", got)
	}
	if w := b.http("GET", iso, "bytes=2-5"); w.Code != 206 || w.Body.String() != "2345" || w.Header().Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("range: %d %q %v", w.Code, w.Body, w.Header())
	}
	b.answers(416, "GET", iso, "bytes=20-")
	if w := b.http("HEAD", iso, ""); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "10" || w.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("head: %d %q %v", w.Code, w.Body, w.Header())
	}
	token := strings.TrimPrefix(finish, "https://api.example/api/v1/metal/installed/")
	for _, u := range []string{strings.TrimSuffix(iso, ".iso"), "/api/v1/metal/iso/", "/api/v1/metal/iso/.iso", "/api/v1/metal/iso/" + token + ".iso", "/api/v1/metal/iso/" + strings.Repeat("A", 43) + ".iso"} {
		b.answers(404, "GET", u, "")
	}

	// Nothing but the installer's word ends it.
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "install_iso_run" || !strings.Contains(h.Waiting, "report the end") {
		t.Fatalf("%+v", h)
	}
	if at, err := b.runner.ISODeadline(b.ctx, l.ID); err != nil || at == nil || time.Until(*at) < 5*time.Hour || time.Until(*at) > 6*time.Hour {
		t.Fatalf("the installer's deadline: %v %v", at, err)
	}
	b.answers(204, "POST", finish, "")
	b.answers(204, "POST", finish, "")
	b.delivered(l)
	b.answers(404, "GET", iso, "")
	b.answers(404, "POST", finish, "")
	want := []string{"patch", "port closed", "clone", "port service", "inspect", "power off", "port closed", "port closed", "clone", "port customer",
		"insert", "boot cdrom", "power on", "power off", "eject", "boot disk", "power on", "assign", "adopt"}
	if !slices.Equal(b.engine.calls, want) {
		t.Fatalf("calls %v\nwant  %v", b.engine.calls, want)
	}
	if b.engine.node["instance_uuid"] != metal.DeliveryInstance(l.ID, l.Generation) || fmt.Sprint(b.engine.node["instance_info"]) != "map[]" || b.engine.node["deploy_interface"] != "direct" {
		t.Fatalf("adopted as %v", b.engine.node)
	}
	b.back(l, b.giveBack(l), 1)
}

// A Lenovo machine with UEFI follows its own boot order: the general entry for a disk goes past the system's boot loader.
func TestISOOnLenovo(t *testing.T) {
	b := isoBench(t)
	b.engine.vendor, b.engine.calls = "Lenovo", nil
	l := b.orderISO("order")
	b.until("install_iso_run")
	b.engine.sync()
	b.answers(204, "POST", b.runner.ISO.FinishURL(l.ID), "")
	b.delivered(l)
	if slices.Contains(b.engine.calls, "boot disk") {
		t.Fatalf("calls %v", b.engine.calls)
	}
}

// The process stops at the next of all its places, before or after an effect. The installer still runs once and the
// rental is delivered once.
func TestISOJobStoppedAnywhere(t *testing.T) {
	b := isoBench(t)
	cycles := 0
	for stopped := true; stopped; cycles++ {
		b.engine.calls, b.engine.boots = nil, 0
		at := 0
		stopped = false
		b.engine.step = func() {
			if b.stage != pve.PortClosed && (b.rental != pve.PortClosed || b.engine.media) {
				t.Error("the customer's installer can reach the service network")
			}
			if at++; at == cycles+1 {
				stopped = true
				b.exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
			}
		}
		l := b.waits(fmt.Sprintf("order-%d", cycles))
		b.engine.finished = func() { b.answers(204, "POST", b.runner.ISO.FinishURL(l.ID), "") }
		if _, err := b.runner.InstallISO(b.ctx, l.ID, "media-1", "customer"); err != nil {
			t.Fatal(err)
		}
		b.delivered(l)
		if b.engine.boots != 1 || b.engine.media || count(b.engine.calls, "power on") != 2 || count(b.engine.calls, "adopt") != 1 || slices.Contains(b.engine.calls, "provide") || slices.Contains(b.engine.calls, "active") {
			t.Fatalf("cycle %d: %d installer boots, %v", cycles, b.engine.boots, b.engine.calls)
		}
		b.back(l, b.giveBack(l), 1)
		if len(b.steps(l)) != 5 {
			t.Fatalf("cycle %d: %v", cycles, b.steps(l))
		}
	}
	if cycles < 30 {
		t.Fatalf("only %d cycles", cycles)
	}
}

// A return that is authorized at any moment before the delivery cancels the installation, and nothing is charged.
func TestISOCancelledAnywhere(t *testing.T) {
	b := isoBench(t)
	for n := 1; ; n++ {
		at := 0
		var r metal.Receipt
		l := b.waits(fmt.Sprintf("order-%d", n))
		b.engine.finished = func() { b.http("POST", b.runner.ISO.FinishURL(l.ID), "") }
		b.engine.step = func() {
			if at++; at == n {
				r = b.giveBack(l)
			}
		}
		if _, err := b.runner.InstallISO(b.ctx, l.ID, "media-1", "customer"); err != nil {
			t.Fatal(err)
		}
		b.drain()
		if r.Revision == 0 {
			if n < 25 {
				t.Fatalf("only %d places", n)
			}
			return
		}
		b.back(l, r, 0)
		if b.engine.media {
			t.Fatalf("place %d: the ISO is still inserted", n)
		}
	}
}

func TestISOInstallFails(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
	}{
		"no end": {func(b *bench) {
			b.until("install_iso_run")
			b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{since}',to_jsonb(now()-interval '6 hours 1 minute')) WHERE ended_at IS NULL`)
		}, "install_iso_run took longer than 6h0m0s: the installer or its customer to report"},
		"suspended": {func(b *bench) {
			b.until("install_iso_run")
			b.project(project.StatusDisabled)
		}, "the project is not enabled any more"},
		"not inserted": {func(b *bench) { b.engine.refuses = true }, "the BMC does not insert the ISO"},
		"switched off": {func(b *bench) {
			b.until("install_iso_insert")
			b.runner.ISO = nil
		}, "installations from an ISO are switched off"},
		"not adopted": {func(b *bench) { b.engine.fail["adopt"] = "adopt failed" }, "did not take over the installation"},
	} {
		t.Run(name, func(t *testing.T) {
			b := isoBench(t)
			l := b.orderISO("order")
			if name != "no end" && name != "suspended" {
				b.engine.finished = func() { b.answers(204, "POST", b.runner.ISO.FinishURL(l.ID), "") }
			}
			tc.prepare(b)
			m, h := b.drain()
			running, ended := b.rows(l)
			if m.StockState != metal.StockQuarantined || !strings.Contains(h.Reason, tc.reason) || running+ended != 0 || b.engine.power != "power off" || b.rental != pve.PortClosed || b.stage != pve.PortClosed {
				t.Fatalf("%+v\n%+v\npower %s, ports %s %s, calls %v", m, h, b.engine.power, b.stage, b.rental, b.engine.calls)
			}
			if b.engine.image != "" { // it was asked to insert one
				b.answers(404, "GET", b.engine.image, "")
			}
			b.engine.fail, b.engine.refuses = map[string]string{}, false
			b.project(project.StatusEnabled)
			r := b.giveBack(l)
			b.begin("OPS-1")
			b.back(l, r, 0)
			if b.engine.media {
				t.Fatal("the ISO is still inserted")
			}
		})
	}
}

// The engine still copies the ISO when its customer cancels: the return waits for it and needs no operator.
func TestISOCancelledWhileTheEngineCopiesIt(t *testing.T) {
	b := isoBench(t)
	l := b.orderISO("order")
	b.until("install_iso_insert")
	for b.engine.node["reservation"] == nil {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	copied := b.engine.soon
	b.engine.soon = nil
	r := b.giveBack(l)
	b.until("return_shut_down")
	b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{since}',to_jsonb(now()-interval '100 minutes')) WHERE ended_at IS NULL`)
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "return_shut_down" || b.rental != pve.PortClosed {
		t.Fatalf("%+v, port %s", h, b.rental)
	}
	b.engine.soon = copied
	b.back(l, r, 0)
	if b.engine.media {
		t.Fatal("the ISO is still inserted")
	}
}

// An order whose ISO never comes gives its machine back by itself. One that is younger waits, and so does one whose ISO is
// being downloaded.
func TestISOOrderIsNotKeptForEver(t *testing.T) {
	b := isoBench(t)
	repo := media.NewRepo(b.db)
	if err := repo.Ensure(b.ctx); err != nil {
		t.Fatal(err)
	}
	l := b.waits("order")
	row := media.Row{ID: pgdoc.NewID(), ServiceID: "pve", ProjectID: "p", Name: "disc", State: media.Fetching, Source: media.MetalSource, StagedFor: []string{l.ID}}
	if err := repo.Insert(b.ctx, &row); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		age     string
		fetched bool
	}{{"23 hours", true}, {"25 hours", true}, {"23 hours", false}, {"25 hours", false}} {
		if !tc.fetched {
			b.exec(`DELETE FROM "pveCustomerMedia"`)
		}
		b.exec(`UPDATE metal_leases SET created_at=now()-$2::text::interval WHERE id=$1`, l.ID, tc.age)
		if err := b.runner.SweepISOOrdersForTest(b.ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := b.store.Lease(b.ctx, l.ID); err != nil || (got.State == metal.Returning) != (tc.age == "25 hours" && !tc.fetched) {
			t.Fatalf("%+v: %+v %v", tc, got, err)
		}
	}
	b.stock(b.drain())
	if created, err := b.runner.InstallISO(b.ctx, l.ID, "media-1", "customer"); created || err != nil && !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("installed after its return: %t %v", created, err)
	}
	if _, err := metal.NewISO("http://x.example", "https://api.example", "", nil); err == nil {
		t.Fatal("tokens without a key")
	}
}
