//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// holdSDN takes the network lock as another project's change does.
func holdSDN(t *testing.T, db *pgdoc.DB) (release func()) {
	t.Helper()
	_, release, ok, err := project.HoldSDN(t.Context(), t.Context(), lock.New(db), 0)
	if err != nil || !ok {
		t.Fatalf("take the network lock: %v %v", ok, err)
	}
	t.Cleanup(release)
	return release
}

func TestHoldSDNWaits(t *testing.T) {
	db := freshPG(t)
	ctx, l := t.Context(), lock.New(db)
	release := holdSDN(t, db)

	began := time.Now()
	if _, _, ok, err := project.HoldSDN(ctx, ctx, l, 600*time.Millisecond); ok || err != nil || time.Since(began) < 600*time.Millisecond {
		t.Fatalf("a lock that stays taken: %v %v after %s", ok, err, time.Since(began))
	}

	// One whose asker leaves ends at once.
	asker, leave := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, leave)
	began = time.Now()
	if _, _, ok, err := project.HoldSDN(ctx, asker, l, time.Minute); ok || err != nil || time.Since(began) > 10*time.Second {
		t.Fatalf("an asker that left: %v %v after %s", ok, err, time.Since(began))
	}

	// Many wait together: no connection is kept by any of them, and each gets its turn.
	const waiters = 8
	done := make(chan error, waiters)
	for range waiters {
		go func() {
			_, release, ok, err := project.HoldSDN(ctx, ctx, l, time.Minute)
			if err == nil && !ok {
				err = errors.New("the lock stayed taken")
			}
			if err == nil {
				release()
			}
			done <- err
		}()
	}
	time.Sleep(300 * time.Millisecond)
	for end := time.Now().Add(10 * time.Second); db.Pool.Stat().AcquiredConns() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the waiters keep database connections")
		}
	}
	release()
	for range waiters {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// A request that meets another network change waits for it, stages nothing meanwhile, and then goes by what is stored now.
func TestNetworkRequestsWaitForTheLock(t *testing.T) {
	ctx := t.Context()
	rig := newNetworkRig(t)
	network := func(name string) map[string]any {
		return map[string]any{"type": "NETWORK", "serviceId": "pve", "data": map[string]any{"name": name}}
	}
	// behind sends the request while the lock is held, runs meanwhile, and frees the lock.
	behind := func(method, path string, body any, meanwhile func()) *httptest.ResponseRecorder {
		t.Helper()
		rig.site.taken()
		release := holdSDN(t, rig.db)
		answer := make(chan *httptest.ResponseRecorder, 1)
		go func() { answer <- rig.call(ctx, method, path, body) }()
		select {
		case w := <-answer:
			t.Fatalf("%s %s did not wait: %d %s", method, path, w.Code, w.Body)
		case <-time.After(time.Second):
		}
		if w := rig.site.taken(); len(w) != 0 {
			t.Fatalf("%s %s staged %v while it waited", method, path, w)
		}
		meanwhile()
		release()
		return <-answer
	}

	if w := behind(http.MethodPost, "", network("web"), func() {}); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	rows, err := rig.rows.FindByServiceProjectAndType(ctx, "pve", "p1", cloud.TypeNetwork)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows: %v %v", rows, err)
	}
	path := "/" + rows[0].ID
	if w := behind(http.MethodPost, path+"/action", map[string]any{"action": "ADD_SUBNET", "data": map[string]any{}}, func() {}); w.Code != http.StatusOK {
		t.Fatalf("add a subnet: %d %s", w.Code, w.Body)
	}

	// A client that leaves ends the wait, and nothing was staged. It gets the answer of a lock that stayed taken.
	rig.site.taken()
	release := holdSDN(t, rig.db)
	client, leave := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, leave)
	began := time.Now()
	w := rig.call(client, http.MethodPost, "", network("left"))
	if w.Code != http.StatusConflict || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), "Another network change is being applied") ||
		time.Since(began) > project.SDNRequestWait/2 || len(rig.site.taken()) != 0 {
		t.Fatalf("a client that left: %d %s after %s", w.Code, w.Body, time.Since(began))
	}
	release()

	// A cluster was created on the network while its removal waited: both stay, with the cluster's addresses.
	vnet := rows[0].ExternalID
	if w := behind(http.MethodDelete, path, nil, func() {
		mustInsert(t, rig.db, "cloudResource", pgdoc.M{"_id": "k1", "type": cloud.TypeKubernetesCluster, "serviceId": "pve", "projectId": "p1", "externalId": "c1"})
		for i := range 3 {
			ip := fmt.Sprintf("10.100.0.%d", 10+i)
			mustInsert(t, rig.db, "pvePublicIp", pgdoc.M{"_id": "pve/" + vnet + "/" + ip, "serviceId": "pve", "networkId": vnet, "ip": ip,
				"projectId": "p1", "serverId": "k8s:c1", "nic": project.ReservedNIC})
		}
	}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Network is in use by cluster c1") || len(rig.site.taken()) != 0 {
		t.Fatalf("delete a network that a cluster took: %d %s", w.Code, w.Body)
	}
	if held, err := project.NewPublicIPRepo(rig.db).InNetwork(ctx, "pve", vnet); err != nil || len(held) != 3 {
		t.Fatalf("the cluster's addresses: %v %v", held, err)
	}

	// The network went away while a change of its subnets waited, in Proxmox too.
	cidr, _ := rows[0].Data["network"].(map[string]any)["cidr"].(string)
	for action, data := range map[string]map[string]any{
		"ADD_SUBNET": {}, "REMOVE_SUBNET": {"cidr": cidr}, "SET_SNAT": {"cidr": cidr, "snat": true}, // what the subnet has
	} {
		vnets, subnets := rig.site.vnets, rig.site.subnets
		archived := rows[0]
		if w := behind(http.MethodPost, path+"/action", map[string]any{"action": action, "data": data}, func() {
			if err := rig.rows.DeleteAndArchive(ctx, &archived, time.Now().UTC()); err != nil {
				t.Error(err)
			}
			rig.site.set(func() { rig.site.vnets, rig.site.subnets = nil, map[string][]map[string]any{} })
		}); w.Code != http.StatusNotFound || len(rig.site.taken()) != 0 {
			t.Fatalf("%s on a network that is gone: %d %s", action, w.Code, w.Body)
		}
		// Gone from Proxmox already when the request comes, and its row not yet.
		mustInsert(t, rig.db, "cloudResource", pgdoc.M{"_id": rows[0].ID, "type": cloud.TypeNetwork, "serviceId": "pve", "projectId": "p1", "externalId": vnet, "data": rows[0].Data})
		archived = rows[0]
		if w := behind(http.MethodPost, path+"/action", map[string]any{"action": action, "data": data}, func() {
			if err := rig.rows.DeleteAndArchive(ctx, &archived, time.Now().UTC()); err != nil {
				t.Error(err)
			}
		}); w.Code != http.StatusNotFound || len(rig.site.taken()) != 0 {
			t.Fatalf("%s on a network that is being deleted: %d %s", action, w.Code, w.Body)
		}
		rig.site.set(func() { rig.site.vnets, rig.site.subnets = vnets, subnets })
		mustInsert(t, rig.db, "cloudResource", pgdoc.M{"_id": rows[0].ID, "type": cloud.TypeNetwork, "serviceId": "pve", "projectId": "p1", "externalId": vnet, "data": rows[0].Data})
	}

	// The network went away while its removal waited.
	if w := behind(http.MethodDelete, path, nil, func() {
		if err := rig.rows.DeleteAndArchive(ctx, &rows[0], time.Now().UTC()); err != nil {
			t.Error(err)
		}
	}); w.Code != http.StatusNotFound || len(rig.site.taken()) != 0 {
		t.Fatalf("delete a network that is gone: %d %s", w.Code, w.Body)
	}
	// The project's deletion began while a create waited: nothing would remove that network.
	if w := behind(http.MethodPost, "", network("late"), func() {
		if _, err := rig.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDeleteInProgress}, nil); err != nil {
			t.Error(err)
		}
	}); w.Code < 400 || w.Code >= 500 || len(rig.site.taken()) != 0 {
		t.Fatalf("create in a project being deleted: %d %s", w.Code, w.Body)
	}
}

// A project's deletion waits for the lock, removes all its networks with one apply, and a lock it did not get is no ERROR.
func TestProjectDeletionWaitsForTheNetworkLock(t *testing.T) {
	ctx := t.Context()
	rig := newNetworkRig(t)
	rig.site.set(func() {
		for _, v := range []string{"va", "vb", "vc"} {
			rig.site.vnets = append(rig.site.vnets, map[string]any{"vnet": v, "zone": "pcm0", "alias": pve.VnetAlias("p1", v)})
			for i := range 2 {
				cidr := fmt.Sprintf("10.100.%d.0/24", len(rig.site.vnets)*10+i)
				rig.site.subnets[v] = append(rig.site.subnets[v], map[string]any{"subnet": "pcm0-" + strings.ReplaceAll(cidr, "/", "-"), "cidr": cidr})
			}
		}
	})
	past := time.Now().UTC().Add(-time.Hour)
	if _, err := rig.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDeleteInProgress, "scheduledForDeletionAt": past}, nil); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log, old := slog.New(slog.NewTextHandler(&logged, nil)), slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(old) })
	repo := project.NewRepo(rig.db)
	job := project.NewDeletionJob(repo, teardownDeleter(rig.h.TeardownProject), log)

	release := holdSDN(t, rig.db)
	short, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if n, err := job.ExecuteAll(short); n != 0 || err != nil || len(rig.site.taken()) != 0 {
		t.Fatalf("a sweep that did not get the lock: %d %v", n, err)
	}
	if p, err := repo.FindByID(ctx, "p1"); err != nil || p == nil || p.Status != project.StatusDeleteInProgress {
		t.Fatalf("the project after it: %+v %v", p, err)
	}
	if s := logged.String(); strings.Contains(s, "level=ERROR") || !strings.Contains(s, "the project's networks wait for the next sweep") {
		t.Errorf("logged: %s", s)
	}

	time.AfterFunc(time.Second, release)
	n, err := job.ExecuteAll(ctx)
	applies := 0
	for _, w := range rig.site.taken() {
		if w == "PUT " {
			applies++
		}
	}
	if n != 1 || err != nil || applies != 1 || len(rig.site.vnets) != 0 {
		t.Fatalf("the next sweep: %d deleted, %v, %d applies, left %v\n%s", n, err, applies, rig.site.vnets, logged.String())
	}
}

// Only a scheduled sync waits for the lock, and only as long as the run may in all.
func TestScheduledSyncWaitsForTheNetworkLock(t *testing.T) {
	ctx := t.Context()
	rig := newNetworkRig(t)
	if w := rig.call(ctx, http.MethodPost, "", map[string]any{"type": "NETWORK", "serviceId": "pve", "data": map[string]any{"name": "web"}}); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	alias := func() (a any) {
		rig.site.set(func() { a = rig.site.vnets[0]["alias"] })
		return a
	}
	want := alias()
	rig.site.set(func() { delete(rig.site.vnets[0], "alias") })
	job := rig.job.WithSDNWait(30 * time.Second)

	release := holdSDN(t, rig.db)
	began := time.Now()
	if err := job.SyncOne(ctx, "p1", ""); err != nil || alias() != nil || time.Since(began) > 15*time.Second {
		t.Fatalf("a sync somebody asked for: %v, alias %v after %s", err, alias(), time.Since(began))
	}
	time.AfterFunc(time.Second, release)
	if _, err := job.Run(ctx); err != nil || alias() != want {
		t.Fatalf("a scheduled sync: %v, alias %v, want %v", err, alias(), want)
	}
}

// Slow projects do not hold up the others, a few go on at a time, and one that panics takes nothing with it.
func TestProjectDeletionsSideBySide(t *testing.T) {
	ctx := t.Context()
	repo := project.NewRepo(freshPG(t))
	past := time.Now().UTC().Add(-time.Hour)
	for i := range 7 {
		p, err := repo.Insert(ctx, &project.Project{Name: fmt.Sprint(i), Status: project.StatusDeleteInProgress, OrganizationID: "o", ScheduledForDeletionAt: &past})
		if err != nil {
			t.Fatal(p, err)
		}
	}
	var running, most, calls atomic.Int32
	job := project.NewDeletionJob(repo, deleterFunc(func(context.Context, string) error {
		now := running.Add(1)
		defer running.Add(-1)
		for old := most.Load(); now > old && !most.CompareAndSwap(old, now); old = most.Load() {
		}
		time.Sleep(500 * time.Millisecond)
		if calls.Add(1) == 1 {
			panic("one project")
		}
		return nil
	}), nil)
	if n, err := job.ExecuteAll(ctx); n != 6 || err != nil || most.Load() != 4 {
		t.Fatalf("%d deleted, %v, %d at a time", n, err, most.Load())
	}
}
