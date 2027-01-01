//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestAppCertificateDelivery(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	logs := logged(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, row, a := appGuardRows(t, x.h)
	owner := "app/" + a.ID + "/server"
	const peerUUID = "b85902f1-d9db-452d-aa8a-a9638789cfc0"
	peer, err := x.h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: row.ProjectID, ServiceID: row.ServiceID, Type: cloud.TypeServer, ExternalID: "102", Data: map[string]any{"pveUUID": peerUUID}})
	must(err)
	a.Roles = append(a.Roles, appRole{Name: "peer", ServerRowID: peer.ID, ServerID: "102", UUID: peerUUID, PublicIP: "203.0.113.11"})
	must(setAppRow(row, a))
	_, err = x.h.cloud.Insert(ctx, row)
	must(err)
	script := &fstest.MapFile{Data: []byte("#!/bin/sh\n")}
	catalog, err := apps.Load(fstest.MapFS{
		"site/app.yaml": {Data: []byte(`schema: 1
name: site
version: 1.0.0
title: Site
summary: Two public servers.
stability: preview
form: [{key: hostname, type: hostname, label: Address}]
roles:
  - {name: server, image: debian, public: true, certificate: true, timeoutMinutes: 15, size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}}
  - {name: peer, image: debian, public: true, certificate: true, timeoutMinutes: 15, size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}}
dns:
  - {name: "${form.hostname}", type: A, value: "${role.server.publicIp}"}
  - {name: "peer.${form.hostname}", type: A, value: "${role.peer.publicIp}"}
`)},
		"site/server/apply": script, "site/server/health": script,
		"site/peer/apply": script, "site/peer/health": script,
	})
	must(err)
	b := catalog["site"]
	in := appInstance{ID: a.ID, ProjectID: row.ProjectID, RowID: row.ID, ServiceID: row.ServiceID, Bundle: b.Digest}

	// The guest remembers its applied file across boots, but not its units.
	// Fail just before a command to leave the preceding work to another replica.
	const marker = "output-from-the-guest"
	type guest struct {
		uuid, unit, applied string
		exit                int
		starts              []string
	}
	server := &guest{uuid: appGuardUUID}
	failing := &guest{uuid: peerUUID, exit: 1}
	status := "running"
	var out, cut string
	var pushes, commands int
	files := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var data any
		path := r.URL.Path
		g := server
		if strings.Contains(path, "/qemu/102/") {
			g = failing
		}
		switch {
		case strings.HasSuffix(path, "/cluster/resources"):
			data = []pve.ClusterResource{{Type: "qemu", Node: "n", Pool: "pc-p1", VMID: 101}, {Type: "qemu", Node: "n", Pool: "pc-p1", VMID: 102}}
		case strings.HasSuffix(path, "/status/current"):
			data = pgdoc.M{"status": status}
		case strings.HasSuffix(path, "/config"):
			data = pgdoc.M{"smbios1": "uuid=" + g.uuid}
		case strings.HasSuffix(path, "/agent/file-write"):
			files[r.Form.Get("file")] = r.Form.Get("content")
		case strings.HasSuffix(path, "/agent/exec-status"):
			data = pgdoc.M{"exited": 1, "exitcode": 0, "out-data": out, "err-data": marker}
		case strings.HasSuffix(path, "/agent/exec"):
			commands++
			cmd := r.Form["command"]
			script := cmd[2]
			out = ""
			data = pgdoc.M{"pid": commands}
			if cut != "" && strings.Contains(script, cut) {
				http.Error(w, marker, 500)
				return
			}
			switch {
			case strings.Contains(script, "cat $E/tls-applied"):
				out = g.applied
			case strings.Contains(script, "echo have"):
				out = "have"
			case strings.Contains(script, "mv -fT"):
				pushes++
			case strings.Contains(script, "systemd-run"):
				if g.unit != "" {
					t.Error("started again without polling the previous unit")
				}
				g.unit = cmd[4]
				g.starts = append(g.starts, g.unit)
			case strings.Contains(script, "ExecMainStatus"):
				out = "LoadState=not-found\nlog\n"
				if cmd[4] == g.unit {
					state := "active"
					if g.exit < 0 {
						state = "activating"
					}
					out = fmt.Sprintf("LoadState=loaded\nActiveState=%s\nResult=success\nExecMainStatus=%d\nlog\n%s", state, g.exit, marker)
				}
			case strings.Contains(script, "tls-applied.new"):
				if g.unit == "" || g.exit != 0 {
					t.Error("marked without a successful apply")
				}
				g.applied = cmd[4]
			case strings.Contains(script, "systemctl stop"):
				if cmd[4] != g.unit || g.exit == 0 && g.applied == "" {
					t.Error("ended the wrong unit or ended before marking")
				}
				g.unit = ""
			default:
				t.Error("unexpected guest command")
			}
		default:
			t.Errorf("unexpected endpoint: %s", path)
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	must(err)
	other := x.handler()
	for _, h := range []*Handler{x.h, other} {
		h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
		must(h.SetApps(ctx, nil, x.db, h.lbCertKeys)) // only the stored bundle is available
	}
	must(x.db.WithTx(ctx, func(tc context.Context) error { return x.h.appSaveBundle(tc, b) }))
	must(x.h.appSeal(&in, nil, nil))
	must(x.h.appInstances.Upsert(ctx, in.ID, &in))
	key := lbcerttest.EC(t, elliptic.P256())
	newCert := func() lbcerttest.Cert { return lbcerttest.New(t, key, time.Now().Add(72*time.Hour), a.CloudName) }
	cert := x.upload("web", newCert())
	x.ensure(owner, cert.ID, a.CloudName)
	place, found := x.bound(owner)
	if !found {
		t.Fatal("no certificate place")
	}
	// A person knows the app by its name, not by the owner of its place.
	const called = "app My site (server)"
	if p := x.view(cert.ID).Places; len(p) != 1 || p[0].Name != called || p[0].Kind != "app" || p[0].Ref != a.ID+"/server" {
		t.Fatalf("places %+v, want %q", p, called)
	}
	if _, err := x.h.lbCertRemove(ctx, "p1", cert.ID); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "used by "+called) {
		t.Fatalf("delete a certificate that an app uses: %v", err)
	}
	deliver := func(ctx context.Context, h *Handler, done bool) {
		t.Helper()
		has, why, err := h.certWriters["app"].Deliver(ctx, place, cert.version())
		if err != nil || strings.Contains(why, marker) || (has == cert.version()) != done || (why == "") != done {
			t.Fatalf("delivered=%v, want %v, why=%q err=%v", has == cert.version(), done, why, err)
		}
	}
	renew := func() appRenew {
		t.Helper()
		var saved appInstance
		ok, err := x.h.appInstances.Get(ctx, a.ID, &saved)
		must(err)
		if !ok {
			t.Fatal("missing instance")
		}
		return saved.Renew["server"]
	}
	set := func(table, id string, values pgdoc.M) {
		t.Helper()
		ok, err := x.db.C(table).SetByID(ctx, id, values, nil)
		must(err)
		if !ok {
			t.Fatal("missing row")
		}
	}
	_, release, held, err := x.h.appLock(ctx, a.ID, 0)
	must(err)
	if !held {
		t.Fatal("app lock busy")
	}
	deliver(ctx, other, false)
	release()
	x.status(StatusDisabled)
	deliver(ctx, x.h, false)
	x.status(StatusEnabled)
	set("cloudResource", row.ID, pgdoc.M{"data.app.installed": false})
	deliver(ctx, x.h, false)
	set("cloudResource", row.ID, pgdoc.M{"data.app.installed": true})
	set("app_instance", a.ID, pgdoc.M{"run.jobId": "busy"})
	deliver(ctx, x.h, false)
	set("app_instance", a.ID, pgdoc.M{"run.jobId": ""})
	status = "stopped"
	deliver(ctx, x.h, false)
	status, server.uuid = "running", "other"
	deliver(ctx, x.h, false)
	if commands != 0 || renew() != (appRenew{}) {
		t.Fatal("touched an unavailable guest")
	}
	server.uuid = appGuardUUID
	cut = "systemd-run"
	deliver(ctx, x.h, false)
	if r := renew(); r.Attempt != 1 || r.Version != cert.version() || pushes != 1 || len(server.starts) != 0 || server.applied != "" {
		t.Fatal("lost the attempt between push and start")
	}
	cut = "tls-applied.new"
	deliver(ctx, other, false)
	if len(server.starts) != 1 || server.applied != "" || renew().Attempt != 1 {
		t.Fatal("lost the attempt between start and mark")
	}
	cut = ""
	x.h.DeliverCertificates(ctx)
	deliver(ctx, other, true)
	if p, _ := x.bound(owner); p.Applied != cert.version() || server.applied != cert.File || renew() != (appRenew{}) || server.unit != "" || pushes != 2 || len(server.starts) != 1 {
		t.Fatal("did not settle the original attempt exactly once")
	}
	if !strings.Contains(files["/etc/proxcloud-app/env.new"], "APP_REASON='certificate'") || files["/etc/proxcloud-app/tls/fullchain.pem.new"] == "" || !strings.Contains(files["/etc/proxcloud-app/tls/privkey.pem.new"], "PRIVATE KEY") {
		t.Fatal("missing input files")
	}
	old := server.applied
	cert = x.replace(cert.ID, newCert(), 0)
	server.exit = -1
	brief, cancel := context.WithTimeout(ctx, time.Second)
	deliver(brief, other, false)
	cancel()
	if server.unit == "" || server.applied != old || renew().Attempt != 1 {
		t.Fatal("acknowledged a running attempt")
	}
	server.unit, server.exit = "", 1 // reboot, then a failed script
	deliver(ctx, x.h, false)
	if len(server.starts) != 3 || server.starts[2] != server.starts[1] || server.applied != old || renew().Attempt != 2 {
		t.Fatal("after reboot, expected the same attempt and no acknowledgement on failure")
	}
	server.exit = 0
	deliver(ctx, other, true)
	if len(server.starts) != 4 || server.starts[3] == server.starts[2] || server.applied != cert.File || renew() != (appRenew{}) {
		t.Fatal("did not retry a failed script under a fresh name")
	}

	// The peer's script always fails. Its next attempt must neither block the
	// server's renewal nor disappear when the server finishes its own attempt.
	peerOwner, host := "app/"+a.ID+"/peer", "peer."+a.CloudName
	peerCert := x.upload("peer", lbcerttest.New(t, key, time.Now().Add(72*time.Hour), host))
	x.ensure(peerOwner, peerCert.ID, host)
	peerPlace, _ := x.bound(peerOwner)
	must(x.h.certPlacePass(ctx, peerPlace.ID, 0))
	if len(failing.starts) != 1 || failing.applied != "" {
		t.Fatal("expected a failed peer renewal")
	}
	cert = x.replace(cert.ID, newCert(), 0)
	deliver(ctx, other, true)
	must(x.h.certPlacePass(ctx, peerPlace.ID, 0))
	if server.applied != cert.File || len(failing.starts) != 2 || failing.starts[0] == failing.starts[1] || failing.applied != "" {
		t.Fatal("lost one role's renewal while delivering the other")
	}
	if strings.Contains(logs(), marker) || strings.Contains(logs(), "PRIVATE KEY") {
		t.Fatal("guest output or key in logs")
	}
}
