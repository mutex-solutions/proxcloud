//go:build integration

package project

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
)

// The room of a cluster's balancer (lbClusterRoom): at its two limits, sixteen certificates and the size of the
// config, a change of one Service never takes the listener or the address of another. Each test runs the gateway's
// handler, the portal behind it and the converge, against a real PostgreSQL and the pair's two simulated appliances.

const roomCertKey = "proxcloud.io/lb-certificate"

// roomFixture is cluster c1 of project p1 with its pair built and fourteen workers, twenty certificates of the
// project and twenty Secrets of the cluster.
type roomFixture struct {
	*certFixture
	id     string // the balancer's
	store  *lbgw.Store
	gw     *lbgw.Handler
	secret string
	nodes  []lbgw.Node
	ids    []string                        // the project's certificates
	hashes []string                        // the cluster's Secrets, sec-<i>
	data   map[string]lbgw.CertificateData // what the cluster's controller sends when asked, by hash
}

func newRoomFixture(t *testing.T) *roomFixture {
	t.Helper()
	ctx := context.Background()
	x := newCertFixture(t)
	r := &roomFixture{certFixture: x, id: lbClusterExternalID("c1")[len("lb-"):], store: lbgw.NewStore(x.db), data: map[string]lbgw.CertificateData{}}
	x.f.tag = pve.LBTag(r.id)
	flavors := pveflavor.New(x.db)
	x.h.lbGW, x.h.pveFlavors = r.store, flavors
	if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "lb-small", Name: "lb-small", VCPUs: 1, RAMMb: 1024, DiskGb: 10, Active: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": "k8s", "type": "CLOUD", "config": pgdoc.M{"provider": "kamaji",
		"cluster": pgdoc.M{"loadBalancer": pgdoc.M{"publicNetworkId": "vmbr1", "flavorId": "lb-small"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.C("project").SetByID(ctx, "p1", pgdoc.M{"quota": pgdoc.M{"floatingIps": 10}}, nil); err != nil {
		t.Fatal(err)
	}
	var err error
	if _, r.secret, err = r.store.MintCredential(ctx, lbgw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", KubernetesServiceID: "k8s", NetworkID: "net-1", Vnet: "v1"}); err != nil {
		t.Fatal(err)
	}
	vnet := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1", Ranges: []string{"10.0.0.2-10.0.0.254"}}
	reserved, err := x.h.publicIPs.Reserve(ctx, "svc", "p1", kamajiReservation("c1"), vnet, kamajiWorkerAddrs+kamajiLBAddrs)
	if err != nil {
		t.Fatal(err)
	}
	for i, addr := range reserved[:14] {
		r.nodes = append(r.nodes, lbgw.Node{Name: fmt.Sprintf("worker-%d", i), Address: addr})
	}
	row := &cloud.CloudResource{ExternalID: "lb-" + r.id, ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeLoadBalancer}
	if err := setLBRow(row, &loadBalancer{ID: r.id, Name: "k8s-" + r.id, Status: lbStatusBuild, NetworkID: "v1", NetworkRef: "net-1",
		PublicNetworkID: "vmbr1", HA: true, FlavorID: "lb-small", ServerID: "301", PrivateIP: "10.0.0.31", PrivatePrefix: 24,
		Appliances: []lbAppliance{{ServerID: "301", PrivateIP: "10.0.0.31"}, {ServerID: "302", PrivateIP: "10.0.0.32"}},
		Cluster:    &lbCluster{ID: "c1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.h.cloud.Insert(ctx, row); err != nil {
		t.Fatal(err)
	}
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	for i := range 20 {
		r.ids = append(r.ids, x.upload(fmt.Sprintf("room-%d", i), lbcerttest.New(t, key, until, fmt.Sprintf("p%d.example.org", i))).ID)
		c := lbcerttest.New(t, key, until, fmt.Sprintf("s%d.example.org", i))
		d := lbgw.CertificateData{Certificate: c.Chain, PrivateKey: c.Key}
		hash := lbgw.SecretHash([]byte(d.Certificate), []byte(d.PrivateKey))
		r.hashes, r.data[hash] = append(r.hashes, hash), d
	}
	r.fresh()
	return r
}

// fresh is a gateway whose limit of calls is unused.
func (r *roomFixture) fresh() {
	r.gw = &lbgw.Handler{Reg: r.store, Portal: r.h, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// roomSvc is what a test asks of Service s<i>: so many ports, and TLS on them with certificates of the project, with
// Secrets, with a certificate that does not exist, or not at all.
type roomSvc struct {
	ports            int
	project, secrets []int
	unknown          bool
}

func (r *roomFixture) service(i int, c roomSvc) lbgw.Service {
	name := fmt.Sprintf("s%d", i)
	s := lbgw.Service{UID: name, Namespace: "web", Name: name, ExternalTrafficPolicy: "Cluster"}
	for j := range c.ports {
		s.Ports = append(s.Ports, lbgw.Port{Protocol: "TCP", Port: 8000 + j, NodePort: 30000 + 100*i + j})
	}
	var names []string
	switch {
	case c.unknown:
		s.Annotations = map[string]string{roomCertKey: strings.Repeat("0", 32)}
	case len(c.project) > 0:
		for _, n := range c.project {
			names = append(names, r.ids[n])
		}
		s.Annotations = map[string]string{roomCertKey: strings.Join(names, ",")}
	case len(c.secrets) > 0:
		for _, n := range c.secrets {
			names = append(names, fmt.Sprintf("sec-%d", n))
			s.Certificates = append(s.Certificates, lbgw.CertRef{Secret: names[len(names)-1], SHA256: r.hashes[n]})
		}
		s.Annotations = map[string]string{"proxcloud.io/lb-tls-secret": strings.Join(names, ",")}
	}
	return s
}

// put is one turn of the cluster's controller: the state, and once more with the Secrets the portal asked for.
func (r *roomFixture) put(services ...lbgw.Service) *lbgw.Answer {
	r.t.Helper()
	req := lbgw.Request{Services: services, Nodes: r.nodes}
	for {
		raw, _ := json.Marshal(req)
		hr := httptest.NewRequest(http.MethodPut, lbgw.StatePath, bytes.NewReader(raw))
		hr.Header.Set("Authorization", "PVEAPIToken="+lbgw.TokenID("c1")+"="+r.secret)
		hr.Header.Set(lbgw.ProtocolHeader, "2")
		w := httptest.NewRecorder()
		r.gw.ServeHTTP(w, hr)
		var ans lbgw.Answer
		if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || w.Code != http.StatusOK {
			r.t.Fatalf("PUT: %d %s %v", w.Code, w.Body, err)
		}
		if len(ans.NeedCertificates) == 0 || req.CertificateData != nil {
			return &ans
		}
		for _, hash := range ans.NeedCertificates {
			req.CertificateData = append(req.CertificateData, r.data[hash])
		}
	}
}

// converge waits until a pass has left the pair settled on the stored state: both appliances serve what the row says,
// and no address waits to be given back. The pass is the one the PUT started, or one of its own when that left work.
func (r *roomFixture) converge() *loadBalancer {
	r.t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		lb := r.row(r.id)
		if st, err := r.store.State(ctx, "c1"); err == nil && !r.h.lbPassDue("c1", lbStateDigest(st), lb) {
			return lb
		}
		_, _ = lbClusterTry(ctx, r.h, "c1")
	}
	lb := r.row(r.id)
	r.t.Fatalf("the balancer did not settle: %+v %s", lb.Cluster, lb.StatusMessage)
	return nil
}

// roomSeen is a Service as it is served: its address, the lines of both appliances' running configs that bind it,
// and what the stored state has of it.
type roomSeen struct{ vip, binds, stored string }

func (r *roomFixture) seen(lb *loadBalancer) map[string]roomSeen {
	r.t.Helper()
	st, err := r.store.State(context.Background(), "c1")
	if err != nil || st == nil {
		r.t.Fatalf("state: %v", err)
	}
	out := map[string]roomSeen{}
	for _, s := range st.Services {
		raw, _ := json.Marshal(s)
		out[s.UID] = roomSeen{stored: string(raw)}
	}
	for _, c := range lb.Cluster.Services {
		if c.VIP == "" {
			continue
		}
		var binds []string
		for _, vm := range []string{"301", "302"} {
			r.f.set(vm, func(g *lbGuest) {
				for _, line := range strings.Split(g.loaded, "\n") {
					if g.serving() && strings.Contains(line, "bind "+c.VIP+":") {
						binds = append(binds, vm+" "+strings.TrimSpace(line))
					}
				}
			})
		}
		seen := out[c.UID]
		seen.vip, seen.binds = c.VIP, strings.Join(binds, "\n")
		out[c.UID] = seen
	}
	return out
}

// lost says what a Service that had an address lost between two looks, "" when nothing. A Service the requests in
// between did not change (touched) keeps its address and is served line for line as it was, or, when the state now
// has it as it asked all along (want: a change that had no room before), on every port it asks for. One they did
// change keeps its address when address is set.
func roomLost(before, after map[string]roomSeen, want map[string]lbgw.Service, touched map[string]bool, address bool) string {
	for uid, was := range before {
		w, wanted := want[uid]
		now := after[uid]
		switch {
		case was.vip == "" || !wanted:
		case now.vip != was.vip && (address || !touched[uid]):
			return fmt.Sprintf("%s had %s and has %q", uid, was.vip, now.vip)
		case touched[uid]:
		case now.stored == was.stored && now.binds != was.binds:
			return fmt.Sprintf("%s is served otherwise:\n%s\nwas\n%s", uid, now.binds, was.binds)
		case now.stored != was.stored:
			if raw, _ := json.Marshal(w); now.stored != string(raw) || strings.Count(now.binds, "bind ") != 2*len(w.Ports) {
				return fmt.Sprintf("%s is neither as it was nor as it asks: state %s, %d listeners on the pair\n%s", uid, now.stored, strings.Count(now.binds, "bind "), now.binds)
			}
		}
	}
	return ""
}

func roomEvent(ans *lbgw.Answer, uid, reason string) string {
	for _, s := range ans.Services {
		for _, ev := range s.Events {
			if s.UID == uid && ev.Reason == reason {
				return ev.Message
			}
		}
	}
	return ""
}

// A PUT blocked between its room decision and its state write may not commit
// after another replica takes over the room.
func TestLBClusterRoomLossCancelsPut(t *testing.T) {
	r := newRoomFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cred, err := r.store.Credential(ctx, "c1")
	if err != nil || cred == nil {
		t.Fatal(err)
	}
	if err := r.db.C("lbGatewayState").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := r.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE "lbGatewayState" IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	old := lbLease
	lbLease = time.Second
	defer func() { lbLease = old }()
	done := make(chan error, 1)
	go func() {
		_, err := r.h.LBClusterState(ctx, cred, nil, nil, nil, nil)
		done <- err
	}()
	for {
		var waiting bool
		if err := r.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE relation='"lbGatewayState"'::regclass AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ok, err := r.db.C("shedLock").SetByID(ctx, "lb-room-c1", pgdoc.M{"lockedBy": "peer"}, nil); err != nil || !ok {
		t.Fatalf("take over room: %v, %v", ok, err)
	}
	if err := <-done; err == nil || ctx.Err() != nil {
		t.Fatalf("lost room did not interrupt PUT: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := r.store.State(ctx, "c1"); err != nil || st != nil {
		t.Fatalf("stale state persisted: %+v, %v", st, err)
	}
}

// The two cases a review found open (v0.18 certificates, round 5).
func TestLBClusterRoomKeepsWorkingServices(t *testing.T) {
	r := newRoomFixture(t)

	// Five Services serve with one certificate of the project and fifteen Secrets, the most a cluster holds. The
	// first one changes its certificate for four Secrets: three more than there is room for. It keeps what it
	// serves and is told, and the fifth, which the gateway refused by its place in the request, is as it was.
	t.Run("CertificateLimit", func(t *testing.T) {
		svcs := []lbgw.Service{r.service(0, roomSvc{ports: 1, project: []int{0}}), r.service(1, roomSvc{ports: 1, secrets: []int{0, 1, 2, 3}}),
			r.service(2, roomSvc{ports: 1, secrets: []int{4, 5, 6, 7}}), r.service(3, roomSvc{ports: 1, secrets: []int{8, 9, 10, 11}}), r.service(4, roomSvc{ports: 1, secrets: []int{12, 13, 14}})}
		r.put(svcs...)
		before := r.seen(r.converge())
		if len(before) != 5 || slices.ContainsFunc(svcs, func(s lbgw.Service) bool { return before[s.UID].binds == "" }) {
			t.Fatalf("five Services with sixteen certificates: %+v", before)
		}
		svcs[0] = r.service(0, roomSvc{ports: 1, secrets: []int{15, 16, 17, 18}})
		ans := r.put(svcs...)
		after := r.seen(r.converge())
		want := map[string]lbgw.Service{}
		for _, s := range svcs {
			want[s.UID] = s
		}
		if lost := roomLost(before, after, want, map[string]bool{"s0": true}, true); lost != "" || roomEvent(ans, "s0", lbgw.ReasonTooLarge) == "" ||
			after["s0"].binds != before["s0"].binds || slices.ContainsFunc(ans.Services, func(s lbgw.ServiceStatus) bool { return s.State != lbgw.StateReady }) {
			t.Fatalf("a change to four Secrets at the limit: %s\n%+v", lost, ans.Services)
		}
		// With one Secret in its place the change has room.
		svcs[0] = r.service(0, roomSvc{ports: 1, secrets: []int{15}})
		ans = r.put(svcs...)
		if got := r.seen(r.converge()); roomEvent(ans, "s0", lbgw.ReasonTooLarge) != "" || got["s0"].vip != before["s0"].vip || got["s0"].binds == before["s0"].binds {
			t.Fatalf("a change that fits: %+v\n%s", ans.Services, got["s0"].binds)
		}
		r.put()
		r.converge()
	})

	// The first and the third Service serve, the second is too large for what they leave. The first names one
	// certificate where it named four: the room that frees is not the third's to lose. The second gets it only when
	// it fits beside both.
	t.Run("ConfigLimit", func(t *testing.T) {
		r.fresh()
		svcs := []lbgw.Service{r.service(0, roomSvc{ports: 20, project: []int{0, 1, 2, 3}}), r.service(1, roomSvc{ports: 20}), r.service(2, roomSvc{ports: 8})}
		r.put(svcs...)
		lb := r.converge()
		before := r.seen(lb)
		if s := lbClusterStatus(lb, "s1"); s.Reason != lbgw.ReasonTooLarge || s.Address != "" || before["s0"].binds == "" || before["s2"].binds == "" {
			t.Fatalf("two Services that serve and one without room: %+v, %d bytes", lb.Cluster.Services, len(lbRender(lb)))
		}
		svcs[0] = r.service(0, roomSvc{ports: 20, project: []int{0}})
		r.put(svcs...)
		lb = r.converge()
		after := r.seen(lb)
		want := map[string]lbgw.Service{}
		for _, s := range svcs {
			want[s.UID] = s
		}
		if lost := roomLost(before, after, want, map[string]bool{"s0": true}, true); lost != "" || lbClusterStatus(lb, "s1").Reason != lbgw.ReasonTooLarge ||
			strings.Count(after["s0"].binds, " crt ") != 2*20 {
			t.Fatalf("a shorter list of certificates: %s\n%+v, %d bytes", lost, lb.Cluster.Services, len(lbRender(lb)))
		}
		// Eighteen ports fewer on the first Service, and the second fits beside both.
		svcs[0] = r.service(0, roomSvc{ports: 2, project: []int{0}})
		r.put(svcs...)
		lb = r.converge()
		if got := r.seen(lb); got["s1"].vip == "" || got["s2"].binds != before["s2"].binds || got["s0"].vip != before["s0"].vip {
			t.Fatalf("room for the second Service: %+v, %d bytes", lb.Cluster.Services, len(lbRender(lb)))
		}
	})

	// A request that comes while the pass of the one before is at work. The first frees room, which its pass gives
	// to the Service that waited without an address; the second asks for that room for a Service that serves. One
	// of the two gets it, whichever comes first, and neither a pass nor a request decides with what the other had
	// before: the Service that asked keeps its address either way. Ten times, since it is a matter of timing; the
	// random runs found it once in some two hundred.
	t.Run("RequestDuringAPass", func(t *testing.T) {
		for range 10 {
			r.fresh()
			r.put()
			r.converge()
			svcs := []lbgw.Service{r.service(0, roomSvc{ports: 6}), r.service(2, roomSvc{ports: 20}), r.service(3, roomSvc{ports: 16}), r.service(1, roomSvc{ports: 20})}
			r.put(svcs...)
			lb := r.converge()
			before := r.seen(lb)
			if lbClusterStatus(lb, "s1").Reason != lbgw.ReasonTooLarge || before["s0"].vip == "" || before["s2"].vip == "" || before["s3"].vip == "" {
				t.Fatalf("three Services that serve and one without room: %+v", lb.Cluster.Services)
			}
			svcs[1] = r.service(2, roomSvc{ports: 2})
			r.put(svcs...)
			svcs[0] = r.service(0, roomSvc{ports: 20})
			r.put(svcs...)
			lb = r.converge()
			after, want := r.seen(lb), map[string]lbgw.Service{}
			for _, s := range svcs {
				want[s.UID] = s
			}
			grew := strings.Count(after["s0"].binds, "bind ") == 2*20
			if lost := roomLost(before, after, want, map[string]bool{"s0": true, "s2": true}, true); lost != "" || grew == (after["s1"].vip != "") {
				t.Fatalf("a request during a pass: %s\n%+v", lost, lb.Cluster.Services)
			}
		}
	})
}

func TestLBClusterRoomSecretTLS(t *testing.T) {
	r := newRoomFixture(t)
	plain := r.service(0, roomSvc{ports: 2})
	peer := r.service(1, roomSvc{ports: 20})
	shared := r.service(2, roomSvc{ports: 14, secrets: []int{0}})
	r.put(plain, peer, shared)
	before := r.seen(r.converge())[plain.UID]
	if strings.Count(before.binds, "bind ") != 4 {
		t.Fatalf("expected two plain ports on both appliances: %s", before.binds)
	}

	// The Secret is already on the pair. Only the config limit holds this change back.
	want := r.service(0, roomSvc{ports: 20, secrets: []int{0}})
	want.Annotations["proxcloud.io/lb-tls-ports"] = "8001"
	ans := r.put(want, peer, shared)
	after := r.seen(r.converge())[plain.UID]
	if roomEvent(ans, plain.UID, lbgw.ReasonTooLarge) == "" || after.vip != before.vip ||
		strings.Count(after.binds, ":8000") != 2 || strings.Contains(after.binds, ":8001") {
		t.Fatalf("only the new TLS port should close: %+v\n%s", ans.Services, after.binds)
	}
}

func TestLBClusterRoomRetainsCertificateReferences(t *testing.T) {
	ctx := context.Background()
	r := newRoomFixture(t)
	secret := r.service(0, roomSvc{ports: 1, secrets: []int{0}})
	project := r.service(1, roomSvc{ports: 2, project: []int{0}})
	project.Annotations["proxcloud.io/lb-tls-ports"] = "8000"
	a, b := r.service(2, roomSvc{ports: 20}), r.service(3, roomSvc{ports: 14})
	r.put(secret, project, a, b)
	before := r.seen(r.converge())
	if strings.Count(before[secret.UID].binds, " ssl crt ") != 2 || strings.Count(before[project.UID].binds, " ssl crt ") != 2 {
		t.Fatal("both certificates must be serving on both appliances")
	}
	if _, err := r.h.lbCerts.SetByID(ctx, lbClusterCertID("c1", r.hashes[0]), pgdoc.M{"createdAt": time.Now().Add(-time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}

	// Neither expansion fits. The request names no certificates, but both still serve.
	ans := r.put(r.service(0, roomSvc{ports: 20}), r.service(1, roomSvc{ports: 20}), a, b)
	if roomEvent(ans, secret.UID, lbgw.ReasonTooLarge) == "" || roomEvent(ans, project.UID, lbgw.ReasonTooLarge) == "" {
		t.Fatalf("expected both changes to be held: %+v", ans.Services)
	}
	st, err := r.store.State(ctx, "c1")
	if err != nil || st == nil {
		t.Fatalf("state: %v", err)
	}
	if !slices.Equal(st.CertHashes, []string{r.hashes[0]}) || st.CertificateProject != "p1" || !slices.Equal(st.CertificateUsers[r.ids[0]], []string{"web/s1"}) {
		t.Errorf("retained certificate references: %d Secret hashes, project %q, users %v", len(st.CertHashes), st.CertificateProject, st.CertificateUsers)
	}
	if err := r.h.lbClusterPruneCerts(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	r.h.lbPasses.Delete("c1")
	if after := r.seen(r.converge()); !maps.Equal(before, after) {
		t.Fatalf("listeners after pruning: %s\n%s", after[secret.UID].binds, after[project.UID].binds)
	}
}

// Two hundred random runs of changes at both limits. After each change the pair is looked at: no Service that the
// change did not name lost its address or a listener, and one that it did name kept its address. A run is a new
// set of three to six Services and eight requests, each changing one or two of them: more or fewer ports, other
// certificates of the project or other Secrets (up to four each, of twenty), a certificate that does not exist, no
// TLS, a Service that goes or comes, the request in another order. Some requests follow each other without a look
// in between, while the pass of the one before is at work.
func TestLBClusterRoomRandomEdits(t *testing.T) {
	const workers, runs, edits = 8, 25, 8
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(before)
	limits := make([][2]int, workers)  // how often each limit was met: certificates, config
	again := os.Getenv("LB_ROOM_SEED") // one run alone, as a failure names it
	t.Run("workers", func(t *testing.T) {
		for w := range workers {
			t.Run(fmt.Sprint(w), func(t *testing.T) {
				t.Parallel()
				r := newRoomFixture(t)
				for run := range runs {
					seed := uint64(1000*w + run)
					if again != "" && again != fmt.Sprint(seed) {
						continue
					}
					if what := r.random(seed, edits, &limits[w]); what != "" {
						t.Fatalf("seed %d (alone: LB_ROOM_SEED=%d): %s", seed, seed, what)
					}
				}
			})
		}
	})
	var certs, config int
	for _, l := range limits {
		certs, config = certs+l[0], config+l[1]
	}
	t.Logf("the limit of certificates was met %d times, the config's %d times", certs, config)
	if !t.Failed() && again == "" && (certs < runs || config < runs) {
		t.Errorf("the runs met the limit of certificates %d times and the config's %d times: too few to show anything", certs, config)
	}
}

// random is one run: "" or what a Service lost, with the requests that led there.
func (r *roomFixture) random(seed uint64, edits int, limits *[2]int) string {
	rng := rand.New(rand.NewPCG(seed, 18))
	r.fresh()
	r.put() // from nothing: the Services of the run before go, and their addresses
	r.converge()
	pick := func(n int) []int { return rng.Perm(20)[:n] }
	// Every other run has few ports and many certificates: it meets the limit of certificates, the others the config's.
	few := seed%2 == 1
	some := func() roomSvc {
		c := roomSvc{ports: 1 + rng.IntN(lbgw.MaxPorts)}
		kind, certs := rng.IntN(7), 1+rng.IntN(lbgw.MaxServiceCerts)
		if few {
			c.ports, kind, certs = 1+rng.IntN(3), rng.IntN(5), lbgw.MaxServiceCerts-rng.IntN(2)
		}
		switch kind {
		case 0, 1:
			c.project = pick(certs)
		case 2, 3:
			c.secrets = pick(certs)
		case 4:
			c.unknown = rng.IntN(4) == 0
		}
		return c
	}
	asked := map[int]roomSvc{}
	for i := range 3 + rng.IntN(4) {
		asked[i] = some()
	}
	var log []string
	request := func() (svcs []lbgw.Service, want map[string]lbgw.Service) {
		want = map[string]lbgw.Service{}
		said := map[string]string{}
		for _, i := range slices.Sorted(maps.Keys(asked)) {
			s := r.service(i, asked[i])
			svcs, want[s.UID], said[s.UID] = append(svcs, s), s, fmt.Sprintf("%+v", asked[i])
		}
		if rng.IntN(4) == 0 {
			rng.Shuffle(len(svcs), func(a, b int) { svcs[a], svcs[b] = svcs[b], svcs[a] })
		}
		ans := r.put(svcs...)
		line := fmt.Sprintf("request %d:", len(log)+1)
		for _, s := range ans.Services {
			texts := []string{s.Message}
			for _, ev := range s.Events {
				texts = append(texts, ev.Message)
			}
			line += fmt.Sprintf("\n  %s %s: %s %s %s", s.UID, said[s.UID], s.State, s.Address, strings.Join(texts, " "))
			for _, text := range texts {
				switch {
				case strings.Contains(text, "certificates: name fewer"):
					limits[0]++
				case strings.Contains(text, "config would be too large"):
					limits[1]++
				}
			}
		}
		log = append(log, line)
		return svcs, want
	}
	request()
	seen := r.seen(r.converge())
	touched := map[string]bool{}
	strict := true // every request since the last look was followed by its converge
	for edit := range edits {
		for range 1 + rng.IntN(2) {
			i := rng.IntN(6)
			touched[fmt.Sprintf("s%d", i)] = true
			c, ok := asked[i]
			switch what := rng.IntN(10); {
			case !ok:
				asked[i] = some()
			case what == 0:
				delete(asked, i)
			case what < 4:
				c.ports = 1 + rng.IntN(lbgw.MaxPorts)
				asked[i] = c
			default:
				c.project, c.secrets, c.unknown = some().project, nil, false
				if next := some(); c.project == nil {
					c.secrets, c.unknown = next.secrets, next.unknown
				}
				asked[i] = c
			}
		}
		_, want := request()
		if edit < edits-1 && rng.IntN(5) == 0 {
			strict = false
			continue // the next request comes before anyone looks
		}
		lb := r.converge()
		now := r.seen(lb)
		for _, c := range lb.Cluster.Services {
			if c.Reason == lbgw.ReasonTooLarge && strings.Contains(c.Message, "config would be too large") {
				limits[1]++
			}
		}
		log = append(log, fmt.Sprintf("the pair, %d bytes of config: %+v", len(lbRender(lb)), lb.Cluster.Services))
		if lost := roomLost(seen, now, want, touched, strict); lost != "" {
			return fmt.Sprintf("after request %d, %s\n%s", len(log), lost, strings.Join(log, "\n"))
		}
		seen, touched, strict = now, map[string]bool{}, true
	}
	return ""
}
