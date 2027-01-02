//go:build integration

package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// personLB creates a person's balancer and answers with its row's external id.
func (s *lbBuildSite) personLB(ha bool) string {
	s.t.Helper()
	es, proj := s.site()
	w := httptest.NewRecorder()
	s.h.pveCreateLoadBalancer(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "u1", FirstName: "Ada"}, proj, es,
		map[string]any{"name": "web", "flavorId": "lb-small", "networkId": "net-1", "publicNetworkId": "vmbr1", "ha": ha})
	if w.Code != http.StatusOK {
		s.t.Fatalf("the create: %d %s", w.Code, w.Body)
	}
	return s.personRow().ExternalID
}

func (s *lbBuildSite) personRow() *cloud.CloudResource {
	s.t.Helper()
	rows, err := s.h.cloud.FindByServiceProjectAndType(context.Background(), "svc", "p1", cloud.TypeLoadBalancer)
	if err != nil || len(rows) != 1 {
		s.t.Fatalf("%d balancers, %v", len(rows), err)
	}
	return &rows[0]
}

// personLBUntil waits for the state done describes, and runs pass before each look when there is one.
func (s *lbBuildSite) personLBUntil(what string, pass func(), done func(*loadBalancer) bool) *loadBalancer {
	s.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if pass != nil {
			pass()
		}
		lb, err := lbOfRow(s.personRow())
		if err != nil {
			s.t.Fatal(err)
		}
		if done(lb) {
			return lb
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s: %s %q %+v, VMs %+v", what, lb.Status, lb.StatusMessage, lb.Appliances, s.f.built())
		}
	}
}

// loseLock ends the lease of whoever holds lock name now, over and over as its holder extends it, until taken is closed: a
// holder that cannot reach the database for a lease. It closes begun first, and returns once the holder can know.
func (s *lbBuildSite) loseLock(name string, begun chan<- struct{}, taken <-chan struct{}) {
	ctx := context.Background()
	var at string
	if err := s.db.Pool.QueryRow(ctx, `SELECT doc->>'lockedAt' FROM "shedLock" WHERE id = $1`, name).Scan(&at); err != nil {
		s.t.Error(err)
	}
	close(begun)
	for {
		if _, err := s.db.Pool.Exec(ctx, `UPDATE "shedLock" SET doc = jsonb_set(doc, '{lockUntil}', '"2000-01-01T00:00:00Z"') WHERE id = $1 AND doc->>'lockedAt' = $2`, name, at); err != nil {
			s.t.Error(err)
		}
		select {
		case <-taken:
			time.Sleep(lbLease / 2) // it asks every quarter
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// A create saves what it built beside the sync's pass, which reads the row, asks the appliances for seconds and writes the
// row back. On a site with two replicas of the API a pair lost its second appliance so: the pass had read the row with one,
// and wrote it after the create had saved two. What the tenant changed meanwhile was lost the other way round. Neither
// drops what the other wrote, for a pair and for a balancer on one VM.
func TestLBCreateBesideOtherWritersOfItsRow(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name         string
		ha           bool
		clones       int // the clone the other writer comes at
		pass, change bool
		expires      bool // the pass loses its lock while it is at work, and the create takes it
	}{
		{name: "a pair and a pass", ha: true, clones: 2, pass: true},
		{name: "a pair and a pass that loses its lock", ha: true, clones: 2, pass: true, expires: true},
		{name: "a pair and a change of the tenant", ha: true, clones: 2, change: true},
		{name: "one VM and a pass", clones: 1, pass: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := lbLogs(t)
			if c.expires {
				defer func(d time.Duration) { lbLease = d }(lbLease)
				lbLease = 4 * time.Second
			}
			s := newLBBuildSite(t, 2, "net-1")
			es, proj := s.site()
			// The pass is another replica's. Once it has read the row it waits until the create has answered, or for three
			// seconds: a create that waits for the pass does not answer before. One that loses its lock goes on after that.
			read, answered, passed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			other := &Handler{svc: s.h.svc, cloud: s.h.cloud, sdnLock: lock.New(s.db), publicIPs: s.h.publicIPs,
				pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
					once.Do(func() {
						if c.expires {
							s.loseLock("lb-"+s.personRow().ExternalID, read, answered)
							return
						}
						close(read)
						select {
						case <-answered:
						case <-time.After(3 * time.Second):
						}
					})
					return s.ps, nil
				}}
			clones := 0
			s.f.vm.Lock()
			s.f.cloning = func() {
				if clones++; clones != c.clones {
					return
				}
				row := s.personRow()
				if c.change {
					if err := s.h.pveLBUpdateConfig(ctx, es, proj, row, map[string]any{
						"listeners": []any{map[string]any{"port": float64(80), "protocol": "tcp", "pool": "web"}},
						"pools":     []any{map[string]any{"name": "web", "members": []any{}}}}); err != nil {
						t.Error(err)
					}
				}
				if !c.pass {
					return
				}
				if !c.ha { // of a balancer on one VM a pass writes nothing before its create is older than any can be
					if _, err := s.db.C("cloudResource").SetByID(ctx, row.ID, pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * lbBuildTimeout)}, nil); err != nil {
						t.Error(err)
					}
				}
				go func() {
					defer close(passed)
					if _, err := other.pveLBApply(ctx, es, proj, row.ExternalID); (err != nil) != c.expires {
						t.Errorf("the pass: %v, want an error from one that lost its lock only", err)
					}
				}()
				<-read
			}
			s.f.vm.Unlock()
			s.personLB(c.ha)
			close(answered)
			if c.pass {
				<-passed
			}
			lb := s.personLBUntil("after the create", nil, func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
			if want := map[bool]int{true: 2}[c.ha]; len(lb.Appliances) != want || lb.ServerID != "301" || lb.PrivateIP == "" || lb.PublicIP == "" ||
				len(lb.Listeners) != map[bool]int{true: 1}[c.change] {
				t.Fatalf("the row: VM %q (%s, %s), appliances %+v, listeners %+v", lb.ServerID, lb.PrivateIP, lb.PublicIP, lb.Appliances, lb.Listeners)
			}
			if vms := s.f.built(); len(vms) != clones || strings.Contains(logs(), "take back an appliance") {
				t.Fatalf("%d clones, VMs %+v; an appliance was lost from the row on the way:\n%s", clones, vms, logs())
			}
		})
	}
}

// pass is one pass of the sync over the site's balancers.
func (s *lbBuildSite) pass() {
	s.t.Helper()
	es, _ := s.site()
	if err := s.h.ReconcileLoadBalancers(context.Background(), s.ps, es); err != nil {
		s.t.Fatal(err)
	}
}

// rewrite puts the person's balancer row in the state change leaves it in.
func (s *lbBuildSite) rewrite(change func(*loadBalancer)) {
	s.t.Helper()
	es, _ := s.site()
	if _, err := s.h.lbEdit(context.Background(), es, s.personRow().ExternalID, change); err != nil {
		s.t.Fatal(err)
	}
}

// building holds the balancer's build lock, as another replica does while it builds, until the test ends it.
func (s *lbBuildSite) building() (end func()) {
	s.t.Helper()
	_, end, ok, err := lock.New(s.db).HoldWork(context.Background(), "lb-build-"+s.personRow().ExternalID, lbLease, 0)
	if err != nil || !ok {
		s.t.Fatal(ok, err)
	}
	return end
}

// servers is how many SERVER rows the project has: what it is billed for.
func (s *lbBuildSite) servers() int {
	s.t.Helper()
	rows, err := s.h.cloud.FindByServiceProjectAndType(context.Background(), "svc", "p1", cloud.TypeServer)
	if err != nil {
		s.t.Fatal(err)
	}
	return len(rows)
}

func pairActive(lb *loadBalancer) bool { return lb.Status == lbStatusActive && len(lb.Appliances) == 2 }

// A site where a pair lost an appliance from its row: the next pass takes the VM back, and the pair is whole without a new
// build. While a build is at work, maybe in the other replica, the VM can be that build's and stays as it is. One that does
// not run is removed, and is billed no more: by the word of its node, since the list lags, and never without it.
func TestLBPairTakesBackAnApplianceItsRowLost(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	s.personLBUntil("the create", nil, pairActive)
	es, proj := s.site()
	fake := func(change func()) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		change()
	}
	lose := func() {
		t.Helper()
		s.rewrite(func(lb *loadBalancer) { lbTakeOut(lb, "302") })
		s.f.set("302", fresh)
	}
	row := func() *loadBalancer { return s.personLBUntil("", nil, func(*loadBalancer) bool { return true }) }
	alone := func(what string, vms int) {
		t.Helper()
		s.pass()
		if lb := row(); len(s.f.built()) != vms || s.servers() != vms || len(lb.Appliances) != 1 || lb.Status != lbStatusDegraded {
			t.Fatalf("%s: VMs %+v, %d SERVER rows, %s %+v", what, s.f.built(), s.servers(), lb.Status, lb.Appliances)
		}
	}
	back := func(what string) {
		t.Helper()
		lb := s.personLBUntil(what, s.pass, pairActive)
		if a := lb.Appliances[1]; a.PrivateIP == "" || a.PrivateIP == lb.Appliances[0].PrivateIP || a.HAProxyHash == "" || len(s.f.built()) != 2 || s.servers() != 2 {
			t.Fatalf("%s: %+v, VMs %+v, %d SERVER rows", what, a, s.f.built(), s.servers())
		}
	}

	lose()
	built := s.building()
	alone("a pass beside a build", 2)
	built()
	fake(func() { s.f.mute = "302" })
	alone("a VM whose node does not say whether it runs", 2)
	fake(func() { s.f.mute, s.f.late = "", "302" })
	s.pass()
	fake(func() { s.f.late = "" })
	back("a VM the list still calls stopped")

	// Two VMs no row names, and room for one.
	if _, err := s.h.lbBuildAppliance(ctx, nil, proj, es, s.ps, row()); err != nil {
		t.Fatal(err)
	}
	if lose(); len(s.f.built()) != 3 || s.servers() != 3 {
		t.Fatalf("VMs %+v, %d SERVER rows, want three of each", s.f.built(), s.servers())
	}
	back("the one of two there is room for")
	if s.f.clones != 3 {
		t.Fatalf("%d clones, want none for an appliance that was taken back", s.f.clones)
	}

	second := row().Appliances[1].ServerID
	s.rewrite(func(lb *loadBalancer) { lbTakeOut(lb, second) })
	if err := s.h.publicIPs.ReleaseNIC(ctx, "svc", second, privateNIC); err != nil {
		t.Fatal(err)
	}
	alone("a VM without its address", 1)

	if herr := s.h.pveLBReplace(ctx, &user.User{Sub: "u1", FirstName: "Ada"}, es, proj, s.personRow()); herr != nil {
		t.Fatal(herr.Msg)
	}
	second = s.personLBUntil("the replace", nil, func(lb *loadBalancer) bool { return pairActive(lb) && lb.Replacing == "" }).Appliances[1].ServerID
	s.rewrite(func(lb *loadBalancer) { lbTakeOut(lb, second) })
	s.f.set(second, func(g *lbGuest) { g.stopped = true })
	alone("a stopped VM", 1)
	if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); err != nil || len(s.f.built()) != 0 {
		t.Fatalf("the delete: %v, VMs %+v", err, s.f.built())
	}
}

// The row a pass wrote back can be of before the create had put the public address in it. The pair gets the address it
// holds back with its appliances, and serves on it. While the platform finds none, the appliances are given nothing and
// the row does not read ACTIVE.
func TestLBPairFindsTheAddressItsRowLost(t *testing.T) {
	s := newLBBuildSite(t, 2, "net-1")
	s.personLB(true)
	vip := s.personLBUntil("the create", nil, pairActive).PublicIP
	first := func(lb *loadBalancer) { // the row as the create inserted it
		*lb = loadBalancer{ID: lb.ID, Name: lb.Name, Status: lbStatusBuild, NetworkID: lb.NetworkID, NetworkRef: lb.NetworkRef,
			PublicNetworkID: lb.PublicNetworkID, HA: true, FlavorID: lb.FlavorID}
	}
	s.rewrite(first)
	s.f.set("301", fresh)
	s.f.set("302", fresh)
	lb := s.personLBUntil("the passes after it", s.pass, pairActive)
	if len(lb.VIPs) != 1 || lb.VIPs[0] != vip || lb.PublicIP != vip || lb.ServerID == "" || lb.PrivateIP == "" || s.f.clones != 2 {
		t.Fatalf("the row: VM %q (%s), addresses %v and %q, want %s; %d clones", lb.ServerID, lb.PrivateIP, lb.VIPs, lb.PublicIP, vip, s.f.clones)
	}
	for _, id := range []string{"301", "302"} {
		s.f.set(id, func(g *lbGuest) {
			if !strings.Contains(g.disk[lbGuestKeepalived], vip+"/24 dev ens19") {
				t.Errorf("appliance %s does not serve %s:\n%s", id, vip, g.disk[lbGuestKeepalived])
			}
		})
	}

	none := func(what string) {
		t.Helper()
		s.rewrite(func(lb *loadBalancer) { lb.VIPs, lb.PublicIP = nil, "" })
		s.f.set("301", fresh)
		s.f.set("302", fresh)
		s.pass()
		got := s.personLBUntil(what, nil, func(*loadBalancer) bool { return true })
		if got.Status != lbStatusError || !strings.Contains(got.StatusMessage, "does not find the public address") || len(got.VIPs) != 0 {
			t.Fatalf("%s: %s %q %v", what, got.Status, got.StatusMessage, got.VIPs)
		}
		s.f.set("301", func(g *lbGuest) {
			if len(g.disk) != 0 {
				t.Errorf("%s: the appliance was given %v", what, g.disk)
			}
		})
	}
	ctx := context.Background()
	es, proj := s.site()
	extra, err := s.h.publicIPs.Allocate(ctx, "svc", "p1", LBAddressOwner(lb.ID), publicNIC, *pveAllowedPublicNetwork(es, proj, lb.PublicNetworkID))
	if err != nil {
		t.Fatal(err)
	}
	none("which of two addresses is not known")
	if err := s.h.publicIPs.release(ctx, pgdoc.M{"serverId": LBAddressOwner(lb.ID), "ip": extra.IP}); err != nil {
		t.Fatal(err)
	}
	for _, other := range []pgdoc.M{{"projectId": "p2"}, {"projectId": "p1", "networkId": "vmbr9"}} {
		if _, err := s.db.C("pvePublicIp").SetFieldsOne(ctx, pgdoc.M{"serverId": LBAddressOwner(lb.ID)}, other, nil); err != nil {
			t.Fatal(err)
		}
		none("an address of another project, or of another network")
	}
}

// A create on one VM whose last write of the row failed, or that stopped before it: the VM runs and no row names it. Once
// no create can be at work any more, a pass gives the row its VM and its addresses, and starts the VM when it is stopped.
// A VM without its addresses is of no use, and is removed.
func TestLBOnOneVMFindsTheVMItsRowDoesNotName(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 1, "net-1")
	es, proj := s.site()
	undo := s.onWrite("UPDATE", "cloudResource", `NEW.doc->>'type' = 'LOAD_BALANCER'`, `RAISE EXCEPTION 'no room for the row'`)
	w := httptest.NewRecorder()
	s.h.pveCreateLoadBalancer(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "u1", FirstName: "Ada"}, proj, es,
		map[string]any{"name": "web", "flavorId": "lb-small", "networkId": "net-1", "publicNetworkId": "vmbr1", "ha": false})
	undo()
	if w.Code < 500 || len(s.f.built()) != 1 || s.servers() != 1 {
		t.Fatalf("a create that cannot write its row: %d %s, VMs %+v, %d SERVER rows", w.Code, w.Body, s.f.built(), s.servers())
	}
	unnamed := func(what string) {
		t.Helper()
		s.pass()
		s.personLBUntil(what, nil, func(lb *loadBalancer) bool {
			if lb.ServerID != "" || lb.Status != lbStatusBuild || len(s.f.built()) != 1 {
				t.Fatalf("%s: VM %q, %s %q, VMs %+v", what, lb.ServerID, lb.Status, lb.StatusMessage, s.f.built())
			}
			return true
		})
	}
	unnamed("a create that can still be at work")
	if _, err := s.db.C("cloudResource").SetByID(ctx, s.personRow().ID, pgdoc.M{"createdAt": time.Now().UTC().Add(-2 * lbBuildTimeout)}, nil); err != nil {
		t.Fatal(err)
	}
	built := s.building()
	unnamed("a create that is at work")
	built()

	held, err := s.h.publicIPs.ForServer(ctx, "svc", "301")
	if err != nil || len(held) != 2 {
		t.Fatalf("the VM's addresses: %+v, %v", held, err)
	}
	for _, stopped := range []bool{false, true} {
		s.f.set("301", func(g *lbGuest) { fresh(g); g.stopped = stopped })
		lb := s.personLBUntil("the passes after it", s.pass, func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
		for _, a := range held {
			if got := map[bool]string{true: lb.PublicIP, false: lb.PrivateIP}[a.IsPublic()]; got != a.IP {
				t.Fatalf("stopped %v: the row has %q where the VM has %s", stopped, got, a.IP)
			}
		}
		if lb.ServerID != "301" || lb.PrivatePrefix != 24 || s.f.clones != 1 || s.servers() != 1 {
			t.Fatalf("stopped %v: VM %q, prefix %d, %d clones, %d SERVER rows", stopped, lb.ServerID, lb.PrivatePrefix, s.f.clones, s.servers())
		}
		s.rewrite(func(lb *loadBalancer) {
			*lb = loadBalancer{ID: lb.ID, Name: lb.Name, Status: lbStatusBuild, NetworkID: lb.NetworkID, PublicNetworkID: lb.PublicNetworkID}
		})
	}

	if err := s.h.publicIPs.ReleaseNIC(ctx, "svc", "301", publicNIC); err != nil {
		t.Fatal(err)
	}
	s.pass()
	lb := s.personLBUntil("without its address", nil, func(*loadBalancer) bool { return true })
	if lb.Status != lbStatusError || lb.ServerID != "" || len(s.f.built()) != 0 || s.servers() != 0 {
		t.Fatalf("a VM without its public address: %s, VM %q, VMs %+v, %d SERVER rows", lb.Status, lb.ServerID, s.f.built(), s.servers())
	}
}

// A create on one VM holds the balancer's build lock until its row names the VM, for as long as the build takes.
func TestLBOnOneVMHoldsItsBuildLock(t *testing.T) {
	s := newLBBuildSite(t, 1, "net-1")
	taken := false
	s.f.vm.Lock()
	s.f.cloning = func() {
		_, end, ok, err := s.h.lbBuildLock(context.Background(), s.personRow().ExternalID)
		if err != nil {
			t.Error(err)
		} else if ok {
			taken = true
			end()
		}
	}
	s.f.vm.Unlock()
	if s.personLB(false); taken {
		t.Fatal("the lock was free while the VM was built")
	}
	lb := s.personLBUntil("the create", nil, func(lb *loadBalancer) bool { return lb.Status == lbStatusActive })
	if lb.FlavorID != "lb-small" {
		t.Errorf("single appliance flavorId = %q", lb.FlavorID)
	}
	s.building()()
}

// A cluster's pair is completed by the cluster's own build, which waits after one that failed: a pass meanwhile takes no VM
// back, and the build removes the VM no row names.
func TestLBClusterPairTakesNothingBack(t *testing.T) {
	logs := lbLogs(t)
	s := newLBBuildSite(t, 2, "net-1")
	s.until("the first Service", []string{"web"}, lbAllReady)
	s.quiet()
	es, _ := s.site()
	if _, err := s.h.lbEdit(context.Background(), es, s.ext, func(lb *loadBalancer) {
		lbTakeOut(lb, "302")
		lb.Cluster.BuildFailedAt = time.Now().UTC().Format(time.RFC3339)
	}); err != nil {
		t.Fatal(err)
	}
	s.h.lbClusterConverge(context.Background(), "c1", true)
	if lb := s.row(); len(lb.Appliances) != 1 || len(s.f.built()) != 2 {
		t.Fatalf("a pass before the next build: %+v, VMs %+v", lb.Appliances, s.f.built())
	}
	s.aged()
	s.h.lbClusterConverge(context.Background(), "c1", true)
	if lb := s.row(); len(lb.Appliances) != 2 || len(s.f.built()) != 2 || s.f.clones != 3 || strings.Contains(logs(), "take back an appliance") {
		t.Fatalf("the next build: %+v, VMs %+v, %d clones", lb.Appliances, s.f.built(), s.f.clones)
	}
}

// The first install of an appliance ends after the time a build has, or runs when a pass of the services sync looks: the
// platform's own retries bring the configuration, and nobody waits for the next sync. A new balancer that is given up on is
// one line in the log.
func TestLBInstallThatOutlastsItsBuild(t *testing.T) {
	defer func(every time.Duration, tries int) { lbRetryEvery, lbRetryTries = every, tries }(lbRetryEvery, lbRetryTries)
	lbRetryEvery, lbRetryTries = 200*time.Millisecond, 50
	const gaveUp = "is not ACTIVE in the time its build has"
	for name, ha := range map[string]bool{"a pair": true, "one VM": false} {
		t.Run(name, func(t *testing.T) {
			logs := lbLogs(t)
			s := newLBBuildSite(t, 2, "net-1")
			s.personLB(ha)
			active := func(lb *loadBalancer) bool { return lb.Status == lbStatusActive }
			s.personLBUntil("the create", nil, active)
			es, proj := s.site()
			vm := map[bool]string{true: "302", false: "301"}[ha]
			for _, c := range []struct {
				what string
				look func()
				says int
			}{
				{"a pass of the sync", s.pass, 0},
				{"the end of a build's time", func() {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					s.h.lbConverge(ctx, es, proj, s.personRow().ExternalID)
				}, 1},
			} {
				s.f.set(vm, func(g *lbGuest) { *g = lbGuest{} })
				s.rewrite(func(lb *loadBalancer) { // as of before its first configuration
					if lb.AppliedHash, lb.Status = "", lbStatusBuild; ha {
						a := &lb.Appliances[1]
						*a = lbAppliance{ServerID: a.ServerID, Node: a.Node, PrivateIP: a.PrivateIP, State: lbAppBuilding}
					}
				})
				c.look()
				if lb, err := lbOfRow(s.personRow()); err != nil || active(lb) || strings.Count(logs(), gaveUp) != c.says {
					t.Fatalf("%s during the install: %v, %s, %d lines %q, want %d", c.what, err, lb.Status, strings.Count(logs(), gaveUp), gaveUp, c.says)
				}
				s.f.set(vm, fresh)
				s.personLBUntil("the install ended after "+c.what, nil, active)
			}
		})
	}
}

// replace asks for a replace of the person's pair as the action does.
func (s *lbBuildSite) replace() *httpx.HTTPError {
	s.t.Helper()
	es, proj := s.site()
	return s.h.pveLBReplace(context.Background(), &user.User{Sub: "u1", FirstName: "Ada"}, es, proj, s.personRow())
}

// A replace of a pair whose second appliance never got a configuration builds that one again first: the only one that
// serves stays until the new one can take the address.
func TestLBReplaceKeepsTheOneThatServes(t *testing.T) {
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	serves, fresh := "", ""
	for _, a := range s.personLBUntil("the create", nil, pairActive).Appliances {
		if a.HoldsVIP {
			serves = a.ServerID
		} else {
			fresh = a.ServerID
		}
	}
	s.rewrite(func(lb *loadBalancer) {
		for i, a := range lb.Appliances {
			if a.ServerID == fresh {
				lb.Appliances[i] = lbAppliance{ServerID: fresh, Node: a.Node, PrivateIP: a.PrivateIP, State: lbAppBuilding}
			}
		}
	})
	s.f.set(fresh, func(g *lbGuest) { *g = lbGuest{agentDown: true} })
	var mu sync.Mutex
	var there []bool // at each clone, whether the one that served is still there
	s.f.vm.Lock()
	s.f.cloning = func() {
		_, ok := s.f.built()[serves]
		mu.Lock()
		defer mu.Unlock()
		there = append(there, ok)
	}
	s.f.vm.Unlock()
	if herr := s.replace(); herr != nil {
		t.Fatal(herr.Msg)
	}
	lb := s.personLBUntil("the replace", nil, func(lb *loadBalancer) bool { return lb.Replacing == "" })
	mu.Lock()
	defer mu.Unlock()
	if !pairActive(lb) || lb.ReplaceFault != "" || len(there) != 2 || !there[0] || there[1] {
		t.Fatalf("%s %q, fault %q; %s was there at the clones: %v", lb.Status, lb.StatusMessage, lb.ReplaceFault, serves, there)
	}
}

// A replace takes no appliance that the token does not see for one that is gone: the row keeps naming it, so that a delete
// still waits for it and the address is not given to another customer while it runs.
func TestLBReplaceWaitsForAnApplianceOutOfSight(t *testing.T) {
	ctx := context.Background()
	defer func(d time.Duration) { lbListWait = d }(lbListWait)
	lbListWait = time.Second
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	lb := s.personLBUntil("the create", nil, pairActive)
	old := lb.Appliances[0].ServerID
	es, proj := s.site()
	hide := func(id string) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		s.f.hidden = id
	}
	move := func(pool string) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		s.f.vms[old].pool = pool
	}
	kept := func(what string) {
		t.Helper()
		if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); !errors.Is(err, errLBUnseen) {
			t.Fatalf("%s: the delete: %v", what, err)
		}
		held, err := s.h.publicIPs.ForServer(ctx, "svc", LBAddressOwner(lb.ID))
		if err != nil || len(held) != 1 || len(s.f.built()) != 2 || s.f.clones != 2 {
			t.Fatalf("%s: %v, addresses %+v, VMs %+v, %d clones", what, err, held, s.f.built(), s.f.clones)
		}
	}
	for _, c := range []struct {
		what     string
		out, end func()
	}{
		{"hidden", func() { hide(old) }, func() { hide("") }},
		{"in another pool", func() { move("elsewhere") }, func() { move("pc-p1") }},
	} {
		c.out()
		if herr := s.replace(); herr != errLBUnseen {
			t.Fatalf("%s: the replace: %+v", c.what, herr)
		}
		// It went out of sight after the replace had begun.
		if why := s.h.lbReplaceStep(ctx, nil, es, proj, s.ps, s.personRow().ExternalID, old); !strings.Contains(why, "cannot see the VM of appliance "+old) {
			t.Fatalf("%s: the step: %q", c.what, why)
		}
		row, err := lbOfRow(s.personRow())
		if err != nil || len(row.Appliances) != 2 || row.Appliances[0].ServerID != old || row.ServerID != lb.ServerID || row.Replacing != "" {
			t.Fatalf("%s: the row: %v, %+v", c.what, err, row)
		}
		kept(c.what)
		c.end()
	}

	// Out of sight only once the switch away from it has begun: the row no longer lists it, and remembers it.
	s.f.vm.Lock()
	var step atomic.Int32
	s.f.before = func(r *http.Request) bool {
		switch {
		case step.Load() == 0 && strings.Contains(r.URL.Path, "/qemu/"+old+"/agent/"):
			step.Store(1)
		case step.Load() == 1 && strings.HasSuffix(r.URL.Path, "/qemu/"+old+"/status/current"): // the last look at it
			step.Store(2)
		case step.Load() == 2:
			hide(old)
		}
		return true
	}
	s.f.vm.Unlock()
	if why := s.h.lbReplaceStep(ctx, nil, es, proj, s.ps, s.personRow().ExternalID, old); !strings.Contains(why, "could not be removed") {
		t.Fatalf("hidden during the switch: %q", why)
	}
	kept("hidden during the switch")

	s.f.vm.Lock()
	s.f.before, s.f.hidden = nil, ""
	s.f.vm.Unlock()
	if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); err != nil || len(s.f.built()) != 0 {
		t.Fatalf("the delete once it is seen: %v, VMs %+v", err, s.f.built())
	}
}

// A replace whose portal stopped leaves its clone under the build name, with the balancer's tag. The delete takes it away
// with the pair, and before the pair: while it cannot go, or while another replica builds, nothing is destroyed. The mark
// that the replace left on the row holds nothing back.
func TestLBDeleteTakesTheCloneOfAStoppedReplace(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	lb := s.personLBUntil("the create", nil, pairActive)
	es, proj := s.site()
	s.f.vm.Lock()
	s.f.vms["303"] = &lbBuiltVM{node: "n1", pool: "pc-p1", sets: map[string][]string{}, cfg: map[string]string{
		"name": pve.NewBuildName(), "tags": "proxcloud;" + pve.LBTag(lb.ID), "lock": "clone", "smbios1": "uuid=11111111-1111-4111-8111-000000000303"}}
	s.f.vm.Unlock()
	s.f.mu.Lock()
	s.f.guests["303"] = &lbGuest{stopped: true}
	s.f.mu.Unlock()
	s.rewrite(func(lb *loadBalancer) { lb.Replacing = time.Now().UTC().Format(time.RFC3339) })
	vnet := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1", Ranges: []string{"10.0.0.2-10.0.0.254"}}
	if _, err := s.h.publicIPs.Allocate(ctx, "svc", "p1", "303", privateNIC, vnet); err != nil {
		t.Fatal(err)
	}
	held := func(owner string) int {
		t.Helper()
		ips, err := s.h.publicIPs.ForServer(ctx, "svc", owner)
		if err != nil {
			t.Fatal(err)
		}
		return len(ips)
	}
	refused := func(what, why string) {
		t.Helper()
		err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow())
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusConflict || !strings.Contains(he.Msg, why) {
			t.Fatalf("%s: the delete: %v", what, err)
		}
		if vms := s.f.built(); len(vms) != 3 || s.servers() != 2 || held("303") != 1 || held(LBAddressOwner(lb.ID)) != 1 {
			t.Fatalf("%s: VMs %+v, %d SERVER rows; want nothing destroyed", what, vms, s.servers())
		}
	}
	refused("a clone Proxmox still works on", "unfinished VM of this load balancer is locked")
	s.f.vm.Lock()
	delete(s.f.vms["303"].cfg, "lock")
	s.f.vm.Unlock()
	end := s.building()
	refused("a build of another replica", "is being built")
	end()
	name := ""
	away := func(down string) { // some minutes after a host went down, Proxmox lists its VMs without a name
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		for id, vm := range s.f.vms {
			vm.node = map[bool]string{true: "n2", false: "n1"}[id == "303"]
		}
		s.f.down, name, s.f.vms["303"].cfg["name"] = down, s.f.vms["303"].cfg["name"], name
	}
	away("n2")
	refused("a clone on a host that is down", "The host of an appliance of this load balancer is down")
	away("")

	if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); err != nil {
		t.Fatalf("the delete: %v", err)
	}
	if vms := s.f.built(); len(vms) != 0 || s.servers() != 0 || held("303") != 0 || held(LBAddressOwner(lb.ID)) != 0 {
		t.Fatalf("after the delete: VMs %+v, %d SERVER rows, %d and %d addresses", vms, s.servers(), held("303"), held(LBAddressOwner(lb.ID)))
	}
}

// The mark of a replace whose portal stopped goes at the next pass, and stays while the replace is at work.
func TestLBReplaceMarkOfAStoppedPortal(t *testing.T) {
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	s.personLBUntil("the create", nil, pairActive)
	any := func(*loadBalancer) bool { return true }
	s.rewrite(func(lb *loadBalancer) { lb.Replacing = time.Now().UTC().Format(time.RFC3339) })
	end := s.building()
	s.pass()
	if lb := s.personLBUntil("", nil, any); lb.Replacing == "" || lb.ReplaceFault != "" {
		t.Fatalf("a pass beside the replace: mark %q, fault %q", lb.Replacing, lb.ReplaceFault)
	}
	end()
	s.pass()
	if lb := s.personLBUntil("", nil, any); lb.Replacing != "" || !strings.Contains(lb.ReplaceFault, "interrupted") || !lb.Converged {
		t.Fatalf("a pass after the portal stopped: mark %q, fault %q, converged %v", lb.Replacing, lb.ReplaceFault, lb.Converged)
	}
}

// A replace that could not build the new appliance is refused before it takes one away, and the reason of one that
// stopped stays on the row until the next one.
func TestLBReplaceThatCannotBuild(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	s.personLBUntil("the create", nil, pairActive)
	refused := func(what, says string) {
		t.Helper()
		herr := s.replace()
		lb := s.personLBUntil("", nil, func(*loadBalancer) bool { return true })
		if herr == nil || !strings.Contains(herr.Msg, says) || lb.Replacing != "" || len(s.f.built()) != 2 {
			t.Fatalf("%s: %+v, mark %q, VMs %+v", what, herr, lb.Replacing, s.f.built())
		}
	}
	flavor, err := s.h.pveFlavors.Get(ctx, "lb-small")
	if err != nil {
		t.Fatal(err)
	}
	active := func(on bool) {
		t.Helper()
		flavor.Active = on
		if err := s.h.pveFlavors.Save(ctx, flavor); err != nil {
			t.Fatal(err)
		}
	}
	active(false)
	refused("a flavor that is off", "lb-small, is not active")
	active(true)
	s.f.vm.Lock()
	s.f.before = func(r *http.Request) bool { return !strings.HasSuffix(r.URL.Path, "/qemu/9000/config") }
	s.f.vm.Unlock()
	refused("an image that cannot be read", "could not be read")
	s.f.vm.Lock()
	s.f.before = nil
	s.f.vm.Unlock()

	s.f.refuseClones("no space left")
	if herr := s.replace(); herr != nil {
		t.Fatal(herr.Msg)
	}
	stopped := func(lb *loadBalancer) bool { return lb.Replacing == "" }
	s.personLBUntil("the replace that stops", nil, stopped)
	s.pass()
	if lb := s.personLBUntil("", nil, stopped); !strings.Contains(lb.ReplaceFault, "could not be built") || lb.Status != lbStatusDegraded || len(s.f.built()) != 1 {
		t.Fatalf("a pass after the replace that stopped: %s, fault %q, VMs %+v", lb.Status, lb.ReplaceFault, s.f.built())
	}
	s.f.refuseClones("")
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		herr := s.replace() // the last one may hold the build lock for a moment after its mark went
		if herr == nil {
			break
		}
		if !strings.Contains(herr.Msg, "is being built") || time.Now().After(end) {
			t.Fatal(herr.Msg)
		}
	}
	if lb := s.personLBUntil("the next replace", nil, stopped); !pairActive(lb) || lb.ReplaceFault != "" {
		t.Fatalf("the next replace: %s %q, fault %q", lb.Status, lb.StatusMessage, lb.ReplaceFault)
	}
}

// The reason a replace stopped is for the tenant, and the error of a call that got no answer names the address of
// the Proxmox API: the row says it in plain words, and the log has the error.
func TestLBReplaceFaultNamesNoProviderAddress(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logs.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	s.personLBUntil("the create", nil, pairActive)
	s.f.vm.Lock()
	s.f.before = func(r *http.Request) bool {
		if r.Method == http.MethodDelete {
			panic(http.ErrAbortHandler) // the connection goes with no answer
		}
		return true
	}
	s.f.vm.Unlock()
	if herr := s.replace(); herr != nil {
		t.Fatal(herr.Msg)
	}
	lb := s.personLBUntil("the replace that stops", nil, func(lb *loadBalancer) bool { return lb.Replacing == "" })
	if !strings.HasSuffix(lb.ReplaceFault, "could not be removed: its virtual machine could not be deleted") ||
		lb.StatusMessage != "Replacing the appliances stopped: "+lb.ReplaceFault {
		t.Fatalf("fault %q, message %q", lb.ReplaceFault, lb.StatusMessage)
	}
	mu.Lock()
	defer mu.Unlock()
	if i := strings.Index(logs.String(), "load balancer: replace stopped"); i < 0 || !strings.Contains(logs.String()[i:], "127.0.0.1") {
		t.Fatalf("the log lacks the error:\n%s", logs.String())
	}
}

// restoredScript runs a script of deploy/scripts as an operator does on a restored portal database, with psql's variables
// filled in, and answers how many rows its last statement printed.
func restoredScript(t *testing.T, db *pgdoc.DB, name string, vars ...string) int {
	t.Helper()
	return len(restoredColumn(t, db, name, 0, vars...))
}

// restoredColumn is restoredScript, and answers one column of these rows.
func restoredColumn(t *testing.T, db *pgdoc.DB, name string, column int, vars ...string) (values []string) {
	t.Helper()
	raw, err := os.ReadFile("../../../deploy/scripts/" + name)
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	for i := 0; i < len(vars); i += 2 {
		sql = strings.ReplaceAll(sql, ":'"+vars[i]+"'", "'"+vars[i+1]+"'")
	}
	conn, err := db.Pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	results, err := conn.Conn().PgConn().Exec(t.Context(), sql).ReadAll()
	if err != nil {
		t.Fatal(name, err)
	}
	for _, row := range results[len(results)-1].Rows {
		values = append(values, string(row[column]))
	}
	return values
}

// releaseRestored ends the hold of one balancer with the statement of docs/portal-database-backup.md.
func releaseRestored(t *testing.T, db *pgdoc.DB, lb string) {
	t.Helper()
	if _, err := db.Pool.Exec(t.Context(), `DELETE FROM "shedLock" WHERE doc->>'lockedBy' = 'restored-dump' AND doc->>'balancer' = $1`, lb); err != nil {
		t.Fatal(err)
	}
}

// A restored database has the two appliances of before a replace: one number is free now, and the other is the new VM's, which
// has another address. On hold, the pass changes nothing. Once the record has the two that run, the pair serves with them, and
// no VM was removed or built.
func TestLBPairOfARestoredDump(t *testing.T) {
	defer func(d time.Duration) { lbLockWait = d }(lbLockWait)
	s := newLBBuildSite(t, 4, "net-1")
	ext := s.personLB(true)
	now := s.personLBUntil("the create", nil, pairActive).Appliances
	old := slices.Clone(now)
	old[0].ServerID, old[0].PrivateIP, old[1].PrivateIP = "901", "10.0.0.251", "10.0.0.250"
	clones := s.f.clones
	s.rewrite(func(lb *loadBalancer) { lb.Appliances = slices.Clone(old) })
	same := func(what string) {
		t.Helper()
		vms := s.f.built()
		if _, a := vms[now[0].ServerID]; !a || len(vms) != 2 || s.f.clones != clones {
			t.Fatalf("%s: VMs %+v, %d clones, want %s and %s", what, vms, s.f.clones-clones, now[0].ServerID, now[1].ServerID)
		}
	}
	name := func(old, new lbAppliance) int {
		return restoredScript(t, s.db, "name-load-balancer-vm.sql", "lb", ext, "old", old.ServerID, "new", new.ServerID, "node", new.Node, "ip", new.PrivateIP)
	}
	if n := name(old[0], now[0]); n != 0 {
		t.Fatal("the record was changed while its balancer is not on hold")
	}
	if n := restoredScript(t, s.db, "hold-load-balancers-of-restored-dump.sql"); n != 2 { // and the cluster without a balancer
		t.Fatalf("%d balancers on hold, want 2", n)
	}
	lbLockWait = 10 * time.Millisecond
	s.pass()
	same("a pass over a balancer on hold")
	if lb, err := lbOfRow(s.personRow()); err != nil || lb.Appliances[0].ServerID != "901" || lb.Appliances[0].State != lbAppUp {
		t.Fatalf("the row of a balancer on hold changed: %+v %v", lb, err)
	}
	if n := name(lbAppliance{}, now[0]); n != 0 {
		t.Fatal("the record names three VMs")
	}
	if name(old[0], now[0]) != 1 || name(now[1], now[1]) != 1 {
		t.Fatal("the record was not changed")
	}
	releaseRestored(t, s.db, ext)
	lbLockWait = 30 * time.Second
	lb := s.personLBUntil("the pair that runs", s.pass, pairActive)
	for i, a := range lb.Appliances {
		if a.ServerID != now[i].ServerID || a.PrivateIP != now[i].PrivateIP || a.HAProxyHash == "" {
			t.Fatalf("the pair %+v, want %+v", lb.Appliances, now)
		}
	}
	same("the pass after the release")
}

// A pass never takes the pair that serves for what a build left when the record names appliances that are gone.
func TestLBPairKeepsAppliancesWhileItsOwnAreGone(t *testing.T) {
	s := newLBBuildSite(t, 4, "net-1")
	s.personLB(true)
	serves := s.personLBUntil("the create", nil, pairActive).Appliances
	s.rewrite(func(lb *loadBalancer) { lb.Appliances[0].ServerID, lb.Appliances[1].ServerID = "901", "902" })
	s.pass()
	if lb, err := lbOfRow(s.personRow()); err != nil || len(s.f.built()) != 2 || lb.Appliances[0].State != lbAppGone {
		t.Fatalf("VMs %+v, want %+v; the row has %+v, %v", s.f.built(), serves, lb, err)
	}
}

// A dump of while a cluster's pair was built: on hold, neither the sync nor the cluster's controller builds an appliance,
// removes one or takes an address. What the controller sends is stored, and is what the pair gets after the release.
func TestLBClusterPairOfARestoredDump(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 4, "net-1")
	s.until("the pair", []string{"web"}, func(ans []lbgw.ServiceStatus) bool { return lbAllReady(ans) && len(s.row().Appliances) == 2 })
	s.quiet()
	es, _ := s.site()
	second := s.row().Appliances[1]
	if _, err := s.h.lbEdit(ctx, es, s.ext, func(lb *loadBalancer) { lbTakeOut(lb, second.ServerID) }); err != nil {
		t.Fatal(err)
	}
	clones := s.f.clones
	addresses := func() int {
		t.Helper()
		rows, err := s.h.publicIPs.find(ctx, pgdoc.M{"serviceId": "svc"})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	held := addresses()
	if n := restoredScript(t, s.db, "hold-load-balancers-of-restored-dump.sql"); n != 1 {
		t.Fatalf("%d balancers on hold, want 1", n)
	}
	s.put("web", "new")
	s.h.lbClusterConverge(ctx, "c1", true)
	time.Sleep(time.Second) // the pass the controller's call may have started
	if lb := s.row(); len(lb.Appliances) != 1 || len(lb.Cluster.Services) != 1 || len(s.f.built()) != 2 || s.f.clones != clones || addresses() != held {
		t.Fatalf("on hold: %+v, Services %+v, VMs %+v, %d addresses of %d", lb.Appliances, lb.Cluster.Services, s.f.built(), addresses(), held)
	}
	if n := restoredScript(t, s.db, "name-load-balancer-vm.sql", "lb", s.ext, "old", "", "new", second.ServerID, "node", second.Node, "ip", second.PrivateIP); n != 1 {
		t.Fatal("the record was not changed")
	}
	releaseRestored(t, s.db, s.ext)
	s.h.lbClusterConverge(ctx, "c1", true)
	s.until("the state of the controller", []string{"web", "new"}, lbAllReady)
	if lb := s.row(); len(lb.Appliances) != 2 || len(s.f.built()) != 2 || s.f.clones != clones || addresses() != held+1 {
		t.Fatalf("after the release: %+v, VMs %+v, %d addresses, want %d", lb.Appliances, s.f.built(), addresses(), held+1)
	}
}

// On the chart's database an operator runs the script as the superuser, and a site that never had a managed cluster has no
// table of their credentials yet. What the script creates has to be the portal's.
func TestHoldScriptLeavesThePortalItsTables(t *testing.T) {
	ctx := t.Context()
	super, _ := serverJobDB(ctx, t, nil)
	for _, q := range []string{`CREATE ROLE "the-portal" LOGIN PASSWORD 'p'`, `CREATE DATABASE portal OWNER "the-portal"`} {
		if _, err := super.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	as := func(name string) *pgdoc.DB {
		t.Helper()
		u, err := url.Parse(super.Pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		u.User, u.Path = url.UserPassword(name, "p"), "/portal"
		db, err := pgdoc.Connect(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close(context.Background()) })
		return db
	}
	portal := as("the-portal")
	if err := cloud.NewRepo(portal).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	restoredScript(t, as("u"), "hold-load-balancers-of-restored-dump.sql")
	if _, _, err := lbgw.NewStore(portal).MintCredential(ctx, lbgw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", KubernetesServiceID: "k8s", NetworkID: "net-1", Vnet: "v1"}); err != nil {
		t.Errorf("the credential of a cluster: %v", err)
	}
	if _, release, ok, err := lock.New(portal).HoldWork(ctx, "lb-x", time.Minute, 0); err != nil || !ok {
		t.Errorf("a lock of the portal: %t %v", ok, err)
	} else {
		release()
	}
}

// A create that was open in the backup is a job of its own. The script names it, and on hold the job builds nothing and takes
// no address.
func TestTenantLBCreateOfARestoredDumpOnHold(t *testing.T) {
	ctx := t.Context()
	s := newLBBuildSite(t, 4, "net-1")
	worker := tenantLBRunner(t, s)
	row, _ := tenantLBAccepted(t, s, true)
	if kinds := restoredColumn(t, s.db, "hold-load-balancers-of-restored-dump.sql", 3); !slices.Contains(kinds, "being built") {
		t.Fatalf("the script says %q about the balancer", kinds)
	}
	before, err := s.h.publicIPs.find(ctx, pgdoc.M{"serviceId": "svc"})
	if err != nil {
		t.Fatal(err)
	}
	j, err := worker.Jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.LoadBalancerCreate})
	if err != nil || j == nil {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := s.h.runLBCreate(ctx, worker.Jobs, j); err != nil {
		t.Fatal(err)
	}
	ips, err := s.h.publicIPs.find(ctx, pgdoc.M{"serviceId": "svc"})
	if err != nil || len(ips) != len(before) || s.f.clones != 0 {
		t.Fatalf("on hold: %d clones, %d addresses of %d, %v", s.f.clones, len(ips), len(before), err)
	}
	if lb, err := lbOfRow(s.personRow()); err != nil || s.personRow().ID != row.ID || lb.CreateJob == "" {
		t.Fatalf("the row of a balancer on hold changed: %+v %v", lb, err)
	}
}

// The query of the chart README goes through every provider, also past one whose list of public networks is null.
func TestPublicNetworksQueryOfTheWayBack(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, nil)
	for id, networks := range map[string]any{
		"a-null": nil,
		"b": []any{
			pgdoc.M{"id": "vmbr1", "cidr": "203.0.113.0/24", "exclude": []any{"203.0.113.7"}},
			pgdoc.M{"id": "vmbr2", "cidr": "203.0.113.0/25", "exclude": nil},
			pgdoc.M{"id": "vmbr3", "cidr": "198.51.100.0/24"}, pgdoc.M{"id": "vmbr4"},
		},
	} {
		if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": id, "name": id, "config": pgdoc.M{"network": pgdoc.M{"publicNetworks": networks}}}); err != nil {
			t.Fatal(err)
		}
	}
	readme, err := os.ReadFile("../../../deploy/charts/proxcloud/README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, query, _ := strings.Cut(string(readme), "public_networks() {")
	_, query, _ = strings.Cut(query, "<<'SQL'\n")
	query, _, found := strings.Cut(query, "   SQL\n")
	if !found {
		t.Fatal("the README has no public_networks query")
	}
	rows, err := db.Pool.Query(ctx, strings.ReplaceAll(query, ":'ips'", "'203.0.113.7'"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		v, err := r.Values()
		return fmt.Sprint(v), err
	})
	want := []string{"[203.0.113.7 b b vmbr1 203.0.113.0/24 true]", "[203.0.113.7 b b vmbr2 203.0.113.0/25 false]"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
}

// A node that goes down during the clone of a new appliance leaves a VM that the token does not see and that nobody but the
// operator can remove. It never had an address, so neither the balancer's delete nor the project's waits for it. That holds
// for a row that an earlier release left with its number, too.
func TestLBDoesNotWaitForACloneThatWasCutOff(t *testing.T) {
	ctx := context.Background()
	defer func(d time.Duration) { lbListWait = d }(lbListWait)
	lbListWait = time.Second
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	s.personLBUntil("the create", nil, pairActive)
	es, proj := s.site()
	var mu sync.Mutex
	step, id := 0, ""
	s.f.vm.Lock()
	s.f.before = func(r *http.Request) bool { // the answer of the clone's task is lost, and then the first look for its VM
		mu.Lock()
		defer mu.Unlock()
		switch {
		case step == 0 && strings.HasSuffix(r.URL.Path, "/9000/clone"):
			step, id = 1, r.PostForm.Get("newid")
		case step == 1 && strings.Contains(r.URL.Path, ":qmclone:"):
			step = 2
			return false
		case step == 2 && strings.HasSuffix(r.URL.Path, "/cluster/resources") && r.Form.Get("type") == "vm":
			step = 3
			s.f.vm.Lock()
			defer s.f.vm.Unlock()
			s.f.hidden, s.f.vms[id].pool, s.f.vms[id].cfg["lock"] = id, "", "clone"
			return false
		}
		return true
	}
	s.f.vm.Unlock()
	if herr := s.replace(); herr != nil {
		t.Fatal(herr.Msg)
	}
	lb := s.personLBUntil("the replace", nil, func(lb *loadBalancer) bool { return lb.Replacing == "" })
	s.f.vm.Lock()
	s.f.before = nil
	s.f.vm.Unlock()
	if step != 3 || lb.Left != "" || len(lb.Appliances) != 1 || !strings.Contains(lb.ReplaceFault, "could not be built") {
		t.Fatalf("after the cut (step %d): Left %q, %+v, fault %q", step, lb.Left, lb.Appliances, lb.ReplaceFault)
	}

	s.rewrite(func(lb *loadBalancer) { lb.Left = id })
	if err := s.h.pveRowsGone(ctx, s.ps, "svc", "pc-p1", []cloud.CloudResource{*s.personRow()}); err != nil {
		t.Fatalf("the project's teardown: %v", err)
	}
	s.pass()
	if lb, err := lbOfRow(s.personRow()); err != nil || lb.Left != "" {
		t.Fatalf("after a pass: Left %q, %v", lb.Left, err)
	}
	s.rewrite(func(lb *loadBalancer) { lb.Left = id })
	if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); err != nil {
		t.Fatalf("the delete: %v", err)
	}
	held, err := s.h.publicIPs.ForServer(ctx, "svc", LBAddressOwner(lb.ID))
	if vms := s.f.built(); err != nil || len(held) != 0 || len(vms) != 1 || vms[id].cfg["lock"] != "clone" {
		t.Fatalf("after the delete: addresses %+v, VMs %+v, %v", held, vms, err)
	}
}

// An appliance whose host is down may still run there, cut off from the cluster alone. A replace keeps it in the row, or the
// other one would not hear it any more and both would hold the address. A delete takes nothing before it can take all.
func TestLBApplianceOnAHostThatIsDown(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 3, "net-1")
	s.personLB(true)
	lb := s.personLBUntil("the create", nil, pairActive)
	es, proj := s.site()
	away := lb.Appliances[0].ServerID
	host := func(down string) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		for id, vm := range s.f.vms {
			vm.node = map[bool]string{true: "n2", false: "n1"}[id == away]
		}
		s.f.down = down
	}
	host("n2")
	if herr := s.replace(); herr != nil {
		t.Fatal(herr.Msg)
	}
	lb = s.personLBUntil("the replace", nil, func(lb *loadBalancer) bool { return lb.Replacing == "" })
	if !strings.Contains(lb.ReplaceFault, "the host of appliance "+away+" is down") || len(lb.Appliances) != 2 || len(s.f.built()) != 2 || s.f.clones != 2 {
		t.Fatalf("the replace: fault %q, %+v, %d clones", lb.ReplaceFault, lb.Appliances, s.f.clones)
	}
	// Cut off a moment ago, and Proxmox still lists the host as online.
	host("")
	mute := func(id string) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		s.f.mute = id
	}
	mute(away)
	why := s.h.lbReplaceStep(ctx, nil, es, proj, s.ps, s.personRow().ExternalID, away)
	if row, err := lbOfRow(s.personRow()); err != nil || !strings.Contains(why, "the host of appliance "+away+" does not answer") || len(row.Appliances) != 2 || len(s.f.built()) != 2 {
		t.Fatalf("the replace of an appliance that does not answer: %q, %+v, %v", why, row, err)
	}
	mute("")
	host("n2")
	refused := func(what string) {
		t.Helper()
		var he *httpx.HTTPError
		if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); !errors.As(err, &he) || he.Status != http.StatusConflict || !strings.Contains(he.Msg, "The host of ") {
			t.Fatalf("%s: the delete: %v", what, err)
		}
		if vms := s.f.built(); len(vms) != 2 || s.servers() != 2 {
			t.Fatalf("%s: VMs %+v, %d SERVER rows; want nothing destroyed", what, vms, s.servers())
		}
	}
	refused("in the row")
	s.rewrite(func(lb *loadBalancer) { lbTakeOut(lb, away) }) // as a replace of an earlier release left it
	refused("out of the row")
	host("")
	if err := s.h.pveDeleteLoadBalancer(ctx, es, proj, s.personRow()); err != nil || len(s.f.built()) != 0 || s.servers() != 0 {
		t.Fatalf("the delete once the host is back: %v, VMs %+v", err, s.f.built())
	}
}

// An address that a cluster's Service gave up goes back to the pool only when no appliance can hold it: not while there is one
// that the row does not name any more, on a host that is down or on one that is back.
func TestLBClusterKeepsAnAddressWhileAnApplianceIsOutOfReach(t *testing.T) {
	ctx := context.Background()
	s := newLBBuildSite(t, 4, "net-1")
	whole := func(ans []lbgw.ServiceStatus) bool { return lbAllReady(ans) && pairActive(s.row()) }
	s.until("two Services", []string{"a", "b"}, whole)
	s.quiet()
	lb := s.row()
	away, vip := lb.Appliances[0].ServerID, lb.Cluster.Services[slices.IndexFunc(lb.Cluster.Services, func(v lbClusterSvc) bool { return v.UID == "a" })].VIP
	host := func(down string) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		for id, vm := range s.f.vms {
			vm.node = map[bool]string{true: "n2", false: "n1"}[id == away]
		}
		s.f.down = down
	}
	host("n2")
	es, _ := s.site()
	if _, err := s.h.lbEdit(ctx, es, s.ext, func(lb *loadBalancer) { lbTakeOut(lb, away) }); err != nil {
		t.Fatal(err)
	}
	held := func() bool {
		t.Helper()
		ips, err := s.h.publicIPs.ForServer(ctx, "svc", LBAddressOwner(lb.ID))
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(ips, func(ip PublicIP) bool { return ip.IP == vip })
	}
	pass := func() { // a put starts its pass in the background
		t.Helper()
		s.quiet()
		s.h.lbClusterConverge(ctx, "c1", true)
		s.quiet()
	}
	s.until("the Service is gone and the pair whole", []string{"b"}, whole)
	pass()
	kept := func(what string) {
		t.Helper()
		if got := s.row(); !held() || !slices.Equal(got.Cluster.Releasing, []string{vip}) || s.f.built()[away].cfg == nil {
			t.Fatalf("%s: %s given back %v, waiting %v, VMs %+v", what, vip, !held(), got.Cluster.Releasing, s.f.built())
		}
	}
	kept("the host is down")
	if got := s.row(); got.Status != lbStatusActive || strings.Count(got.StatusMessage, "VM "+away+", which this load balancer no longer uses, is on a host that is down") != 1 {
		t.Fatalf("the row while the host is down: %s %q", got.Status, got.StatusMessage)
	}
	refuse := func(deletes int) {
		s.f.vm.Lock()
		defer s.f.vm.Unlock()
		s.f.keep = deletes
	}
	refuse(1 << 20)
	host("")
	for range 2 {
		pass()
		kept("the host is back, and the appliance cannot be removed")
	}
	// The pair lost its other appliance, and the last build failed just now: no build and no sweep comes to remove it.
	gone := s.row().Appliances[1].ServerID
	if _, err := s.h.lbEdit(ctx, es, s.ext, func(lb *loadBalancer) {
		lbTakeOut(lb, gone)
		lb.Cluster.BuildFailedAt = time.Now().UTC().Format(time.RFC3339)
	}); err != nil {
		t.Fatal(err)
	}
	s.f.vm.Lock()
	delete(s.f.vms, gone)
	s.f.vm.Unlock()
	refuse(0)
	for range 2 {
		pass()
		kept("the host is back, and no build comes")
	}
	s.aged()
	s.until("the host is back", []string{"b"}, func([]lbgw.ServiceStatus) bool { return len(s.row().Cluster.Releasing) == 0 })
	if held() {
		t.Fatalf("%s is still held", vip)
	}
}
