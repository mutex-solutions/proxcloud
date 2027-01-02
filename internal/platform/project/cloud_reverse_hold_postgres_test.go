package project

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// What becomes of a public address when it is released and its reverse name still stands in a zone of the portal (HoldNIC).

const reverseIP, reverseRow = "203.0.113.7", "svc/wan/203.0.113.7"

// oneZone is a zone of the portal with one address in it.
type oneZone struct {
	network string // "" for wan
	err     error  // nobody knows whether there is a zone
	removed bool
	down    bool
	live    string
	during  func() // right before the write, which still has allowed
}

func (z *oneZone) Zone(context.Context, string, netip.Addr) (*reversedns.Zone, error) {
	if z.err != nil {
		return nil, z.err
	}
	if z.removed {
		return nil, nil
	}
	if z.network == "" {
		return &reversedns.Zone{ServiceID: "svc", NetworkID: "wan"}, nil
	}
	return &reversedns.Zone{ServiceID: "svc", NetworkID: z.network}, nil
}

func (z *oneZone) Set(ctx context.Context, _ *reversedns.Zone, _ netip.Addr, name, from string, still func(context.Context, int) (bool, error)) (int, error) {
	if z.down {
		return 0, errors.New("away")
	}
	if z.live == name || name == "" && z.live != from {
		return reversedns.TTL, nil
	}
	if ok, err := still(ctx, reversedns.TTL); err != nil {
		return 0, err
	} else if !ok {
		return 0, reversedns.ErrChanged
	}
	if z.during != nil {
		z.during()
	}
	z.live = name
	return reversedns.TTL, nil
}
func (*oneZone) Here(*reversedns.Zone, netip.Addr, dnsnames.Reverse) bool { return true }
func (*oneZone) Pass(context.Context)                                     {}

func (s *reverseSite) zone(z *oneZone) *oneZone {
	s.h.reverseDNS.Writer, s.h.reverseDNS.Holds = z, s.h.publicIPs
	return z
}

func (s *reverseSite) address() *PublicIP {
	s.Helper()
	var p PublicIP
	found, err := s.h.publicIPs.col.Get(s.Context(), reverseRow, &p)
	s.must(err)
	if !found {
		return nil
	}
	return &p
}

// pass runs the job with every row due. over: the TTL of what was taken out has gone by.
func (s *reverseSite) pass(over bool) {
	s.Helper()
	names := s.h.reverseDNS.Names
	_, err := names.SetFields(s.Context(), pgdoc.M{}, pgdoc.M{"checkedAt": nil}, nil)
	s.must(err)
	if over {
		_, err := names.SetFields(s.Context(), pgdoc.M{}, pgdoc.M{"goneAt": time.Now().UTC().Add(-(reversedns.TTL + 1) * time.Second)}, nil)
		s.must(err)
	}
	s.h.reverseDNS.Pass(s.Context())
}

func TestReleasedAddressWaitsForItsName(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	z, ips := s.zone(&oneZone{}), s.h.publicIPs
	s.forward, s.public = true, []string{"a.example.org"}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	before := s.address()
	if z.live != "a.example.org" {
		t.Fatalf("the zone has %q", z.live)
	}

	z.down = true // a release does not wait for the DNS server
	s.must(ips.ReleaseServer(ctx, "svc", "101"))
	isHeld := func(when string) {
		t.Helper()
		a := s.address()
		if a == nil || !a.IsHold() || a.IsPublic() || a.ProjectID != "" || a.ServerID != "dns" || a.ID != before.ID || a.Prefix != before.Prefix || !a.CreatedAt.Equal(*before.CreatedAt) {
			t.Fatalf("%s: %+v, before it was %+v", when, a, before)
		}
	}
	isHeld("after the release")
	if n, err := ips.CountForProject(ctx, "svc", "p1"); n != 0 || err != nil {
		t.Errorf("the quota counts %d, %v", n, err)
	}
	if rows, err := ips.ForProject(ctx, "svc", "p1"); len(rows) != 0 || err != nil { // what the meter and the orphan pass read
		t.Errorf("the project still has %+v, %v", rows, err)
	}
	if rows, err := ips.HeldAddresses(ctx); len(rows) != 1 || rows[0].ProjectID != "p2" || err != nil {
		t.Errorf("%+v, %v", rows, err)
	}
	if got := s.list("alice", "p1"); len(got) != 0 {
		t.Errorf("the project still sees %v", got)
	}
	if rows, err := ips.PublicOfService(ctx, "svc"); len(rows) != 2 || err != nil {
		t.Errorf("another Proxmox provider may be given the address: %+v, %v", rows, err)
	}

	// Nobody gets it, and no release takes it.
	pool := externalservice.PVEPublicNetwork{ID: "wan", CIDR: "203.0.113.0/24", Ranges: []string{"203.0.113.7-203.0.113.8"}}
	if _, err := ips.Reserve(ctx, "svc", "p2", "cluster", pool, 2); err == nil {
		t.Error("a cluster got the address")
	}
	if a, err := ips.Allocate(ctx, "svc", "p2", "202", publicNIC, pool); err != nil || a.IP != "203.0.113.8" {
		t.Errorf("%+v, %v", a, err)
	}
	if a, err := ips.Allocate(ctx, "svc", "p2", "203", publicNIC, pool); err == nil {
		t.Errorf("another project got %s", a.IP)
	}
	if claimed, holder, err := ips.Claim(ctx, PublicIP{ServiceID: "svc", NetworkID: "wan", IP: reverseIP, ProjectID: "p2", ServerID: "204", NIC: publicNIC}, nil); claimed || holder == nil || !holder.IsHold() || err != nil {
		t.Errorf("claimed %t, holder %+v, %v", claimed, holder, err)
	}
	s.must(ips.ReleaseServer(ctx, "svc", "dns"))
	s.must(ips.ReleaseProject(ctx, "svc", ""))
	isHeld("after other releases")

	s.pass(true)
	isHeld("while the DNS server is away")
	z.down = false
	s.pass(false)
	if z.live != "" {
		t.Errorf("the zone still has %q", z.live)
	}
	s.pass(true)
	isHeld("while the public DNS shows the name")
	s.public = nil
	_, err := s.h.reverseDNS.Names.SetFields(ctx, pgdoc.M{}, pgdoc.M{"goneAt": time.Now().UTC()}, nil)
	s.must(err)
	s.pass(false)
	isHeld("before the TTL is over")
	s.pass(true)
	if a := s.address(); a != nil {
		t.Errorf("still held: %+v", a)
	}
	if n, err := s.h.reverseDNS.Names.Count(ctx, pgdoc.M{}); n != 0 || err != nil {
		t.Errorf("%d names left, %v", n, err)
	}
	if a, err := ips.Allocate(ctx, "svc", "p2", "203", publicNIC, pool); err != nil || a.IP != reverseIP {
		t.Errorf("%+v, %v", a, err)
	}
}

func TestReleaseRetiresManualReverseRequest(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.forward = true
	s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.example.org"}`)
	names := s.h.reverseDNS
	requests, err := names.ProviderRequests(ctx)
	s.must(err)
	if len(requests) != 1 || requests[0].State != reversedns.Asked {
		t.Fatalf("expected one SET request, got %+v", requests)
	}
	s.must(s.h.publicIPs.ReleaseServer(ctx, "svc", "101"))
	if got, err := names.ProviderRequests(ctx); err != nil || len(got) != 0 {
		t.Fatalf("unpublished name still requested after release: %+v, %v", got, err)
	}
	if marked, err := names.MarkAsked(ctx, requests[0].ID, requests[0].Revision, time.Now()); err != nil || marked {
		t.Fatalf("mark released request: %v, %v", marked, err)
	}
}

// Mail and the old reverse name hold one address: it is free when both have let it go, whoever is first.
func TestAddressHeldForItsNameAndForMail(t *testing.T) {
	for _, mailFirst := range []bool{true, false} {
		s, ctx := newReverseSite(t), t.Context()
		s.h.mailAddresses = s.db.C("app_mail_address")
		s.must(s.h.mailAddresses.Ensure(ctx))
		s.zone(&oneZone{})
		s.forward = true
		s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
		was := s.address()
		_, err := s.h.mailAddresses.InsertOne(ctx, mailAddress{ID: "app-gateway", AddressID: was.ID, ProjectID: "p1", ServiceID: "svc", AppID: "app",
			NetworkID: was.NetworkID, IP: was.IP, CreatedAt: *was.CreatedAt})
		s.must(err)
		s.must(s.h.publicIPs.ReleaseServer(ctx, "svc", "101"))
		is := func(nic string) {
			t.Helper()
			if a := s.address(); a == nil && nic != "" || a != nil && (a.NIC != nic || a.ProjectID != "") {
				t.Fatalf("mail first %t: %+v, want %q", mailFirst, a, nic)
			}
		}
		is(HoldNIC)
		if held, err := s.h.HeldAddresses(ctx); err != nil || len(held) != 1 {
			t.Fatalf("held for mail: %+v, %v", held, err)
		}
		endName := func() { s.pass(false); s.pass(true) }
		if mailFirst {
			s.must(s.h.FreeHeldAddress(ctx, "app-gateway"))
			is(HoldNIC)
			endName()
		} else {
			endName()
			is(mailHoldNIC)
			s.must(s.h.FreeHeldAddress(ctx, "app-gateway"))
		}
		is("")
	}
}

// Only a name that may stand in a zone of the portal holds its address.
func TestWhatHoldsAReleasedAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		zone    *oneZone // nil: the portal has no zones
		forward bool     // the name got as far as the DNS
		unnamed bool
		ended   bool // the deletion of the project ended its names before the address is released
		after   error
		held    bool
	}{
		"in a zone":                     {zone: &oneZone{}, forward: true, held: true},
		"of a deleted project":          {zone: &oneZone{}, forward: true, ended: true, held: true},
		"the zone cannot be read":       {zone: &oneZone{}, forward: true, after: errors.New("away"), held: true},
		"only wished for":               {zone: &oneZone{}},
		"no name":                       {zone: &oneZone{}, unnamed: true},
		"at the provider":               {forward: true},
		"at the provider, zones beside": {zone: &oneZone{network: "low"}, forward: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := newReverseSite(t), t.Context()
			s.h.reverseDNS.Holds = s.h.publicIPs
			if tc.zone != nil {
				s.zone(tc.zone)
			}
			if s.forward = tc.forward; tc.forward {
				s.public = []string{"a.example.org"}
			}
			if !tc.unnamed {
				s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
			}
			if tc.zone != nil {
				tc.zone.err = tc.after
			}
			if tc.ended {
				s.must(s.h.reverseDNS.EndProject(ctx, "p1"))
			}
			s.must(s.h.publicIPs.ReleaseProject(ctx, "svc", "p1"))
			if a := s.address(); (a != nil) != tc.held || a != nil && !a.IsHold() {
				t.Errorf("held %t, want %t: %+v", a != nil, tc.held, a)
			}
			if tc.zone == nil { // the provider must take it out even before the next pass
				var n reversedns.Name
				if found, err := s.h.reverseDNS.Names.Get(ctx, "svc/"+reverseIP, &n); !found || err != nil || len(n.Remove) != 1 || n.ProjectID != "" {
					t.Errorf("%+v, %v", n, err)
				}
			}
		})
	}
}

// The sync found the server of an address gone.
func TestOrphanAddressWaitsForItsName(t *testing.T) {
	for _, named := range []bool{true, false} {
		s, ctx := newReverseSite(t), t.Context()
		s.zone(&oneZone{})
		s.forward = true
		if named {
			s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
		}
		rows, made := cloud.NewRepo(s.db), time.Now().UTC().Truncate(time.Microsecond)
		server, err := rows.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", ExternalID: "101", Type: cloud.TypeServer,
			CreatedAt: &made, Data: map[string]any{"pveUUID": "u"}})
		s.must(err)
		server, err = rows.FindByID(ctx, server.ID)
		s.must(err)
		if gone, err := rows.DeleteAndArchiveIfUnchanged(ctx, server, time.Now().UTC()); !gone || err != nil {
			t.Fatalf("%t, %v", gone, err)
		}
		if removed, err := s.h.publicIPs.ReleaseIfUnchanged(ctx, *s.address(), server); !removed || err != nil {
			t.Errorf("named %t: released %t, %v", named, removed, err)
		}
		if a := s.address(); (a != nil) != named || named && (!a.IsHold() || a.ProjectID != "") {
			t.Errorf("named %t: %+v", named, a)
		}
	}
}

// waits runs a release and says that it has to wait for what goes on now.
func (s *reverseSite) waits() (done chan error) {
	s.Helper()
	done = make(chan error, 1)
	go func() { done <- s.h.publicIPs.ReleaseServer(context.WithoutCancel(s.Context()), "svc", "101") }()
	select {
	case err := <-done:
		s.Errorf("released meanwhile (%v)", err)
		done <- err
	case <-time.After(200 * time.Millisecond):
	}
	return done
}

// A release between the last look at the allocation and the note of the write would find no name, and the name would be written after it.
func TestReleaseWaitsForTheNoteOfAWrite(t *testing.T) {
	s := newReverseSite(t)
	z := s.zone(&oneZone{})
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	names := s.h.reverseDNS
	var released chan error
	names.Held = func(ctx context.Context, a reversedns.Address) (bool, error) {
		ok, err := s.h.publicIPs.HoldsAddress(ctx, a)
		released = s.waits()
		return ok, err
	}
	z.during = func() { // the write itself keeps nobody waiting
		select {
		case err := <-released:
			s.must(err)
		case <-time.After(10 * time.Second):
			t.Error("the release waits for the DNS server")
		}
	}
	s.forward = true
	s.pass(false)
	if a := s.address(); released == nil || a == nil || !a.IsHold() || z.live != "a.example.org" {
		t.Errorf("the zone has %q, the address is %+v", z.live, a)
	}
}

// The name is found gone while its address is released: whoever is first, no hold is left without a name that ends it.
func TestReleaseWaitsForTheEndOfAName(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.zone(&oneZone{})
	s.forward = true
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	var released chan error
	s.must(s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.h.reverseDNS.Names.DeleteByID(ctx, "svc/"+reverseIP); err != nil {
			return err
		}
		released = s.waits()
		return s.h.publicIPs.Lift(ctx, reversedns.Address{ServiceID: "svc", NetworkID: "wan", IP: reverseIP})
	}))
	s.must(<-released)
	if a := s.address(); a != nil {
		t.Errorf("nothing ends the hold %+v", a)
	}
}

// The operator moves the pool to another bridge while one of its addresses is held.
func TestHeldAddressOfAMovedPool(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.zone(&oneZone{})
	s.forward = true
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	ips := s.h.publicIPs
	s.must(ips.ReleaseServer(ctx, "svc", "101"))
	_, err := s.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": map[string]any{"provider": "proxmox", "network": map[string]any{"publicNetworks": []any{
		map[string]any{"id": "moved", "name": "WAN", "cidr": "203.0.113.0/24"}}}}}, nil)
	s.must(err)

	pool := externalservice.PVEPublicNetwork{ID: "moved", CIDR: "203.0.113.0/24", Ranges: []string{"203.0.113.7-203.0.113.8"}}
	if a, err := ips.Allocate(ctx, "svc", "p2", "202", publicNIC, pool); err != nil || a.IP != "203.0.113.8" {
		t.Errorf("%+v, %v", a, err)
	}
	if a, err := ips.Allocate(ctx, "svc", "p2", "203", publicNIC, pool); err == nil {
		t.Errorf("another project got %s", a.IP)
	}
	if err := ips.stillOffered(ctx, "svc", "moved", reverseIP); !errors.Is(err, errTakenElsewhere) { // held after the allocator chose it
		t.Errorf("the held address is offered: %v", err)
	}
	claim := PublicIP{ServiceID: "svc", NetworkID: "moved", IP: reverseIP, ProjectID: "p2", ServerID: "204", NIC: publicNIC}
	if claimed, holder, err := ips.Claim(ctx, claim, nil); claimed || holder == nil || !holder.IsHold() || err != nil {
		t.Errorf("claimed %t, holder %+v, %v", claimed, holder, err)
	}
	private := pool
	private.ID = "v1"
	if a, err := ips.Allocate(ctx, "svc", "p2", "202", privateNIC, private); err != nil || a.IP != reverseIP {
		t.Errorf("a private network has its own addresses: %+v, %v", a, err)
	}

	s.must(ips.Lift(ctx, reversedns.Address{ServiceID: "svc", NetworkID: "wan", IP: reverseIP}))
	if a, err := ips.Allocate(ctx, "svc", "p2", "203", publicNIC, pool); err != nil || a.IP != reverseIP {
		t.Errorf("%+v, %v", a, err)
	}
}

// The pool has moved, and the address is released on the old bridge while somebody asks for one on the new: it is taken before, during and
// after that.
func TestMovedPoolDuringARelease(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.zone(&oneZone{})
	s.forward = true
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	ips := s.h.publicIPs
	networks := func(ids ...string) {
		var list []any
		for _, id := range ids {
			list = append(list, map[string]any{"id": id, "cidr": "203.0.113.0/24"}, map[string]any{"id": "lan-" + id, "cidr": "10.1.0.0/24"})
		}
		_, err := s.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": map[string]any{"provider": "proxmox", "network": map[string]any{"publicNetworks": list}}}, nil)
		s.must(err)
	}
	networks("moved")
	claim := func(server, project string) (bool, *PublicIP) {
		t.Helper()
		claimed, holder, err := ips.Claim(ctx, PublicIP{ServiceID: "svc", NetworkID: "moved", IP: reverseIP, ProjectID: project, ServerID: server, NIC: publicNIC},
			func(context.Context) (bool, error) { return true, nil })
		s.must(err)
		return claimed, holder
	}
	if claimed, holder := claim("204", "p2"); claimed || holder == nil || holder.ServerID != "101" {
		t.Errorf("claimed %t, holder %+v", claimed, holder)
	}

	// The allocator has chosen .8 when that is taken on the old bridge, and .7 becomes a hold.
	pool := externalservice.PVEPublicNetwork{ID: "moved", CIDR: "203.0.113.0/24", Ranges: []string{"203.0.113.7-203.0.113.8", "203.0.113.10-203.0.113.10"}}
	type answer struct {
		a   *PublicIP
		err error
	}
	got := make(chan answer, 1)
	s.must(s.db.WithTx(ctx, func(tx context.Context) error {
		if _, err := s.db.C("externalService").GetForUpdate(tx, "svc", &externalservice.ExternalService{}); err != nil {
			return err
		}
		go func() {
			a, err := ips.Allocate(ctx, "svc", "p2", "202", publicNIC, pool)
			got <- answer{a, err}
		}()
		select {
		case g := <-got:
			t.Fatalf("did not wait for the provider: %+v, %v", g.a, g.err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := ips.ReleaseServer(ctx, "svc", "101"); err != nil {
			return err
		}
		s.holds("p1", "wan", "203.0.113.8", "102")
		return nil
	}))
	if g := <-got; g.err != nil || g.a.IP != "203.0.113.10" {
		t.Errorf("%+v, %v", g.a, g.err)
	}
	if claimed, holder := claim("204", "p2"); claimed || holder == nil || !holder.IsHold() {
		t.Errorf("claimed %t, holder %+v", claimed, holder)
	}

	// A server that moved with the pool is no conflict with itself, and addresses that are not of the internet are free on each network.
	s.must(ips.Lift(ctx, reversedns.Address{ServiceID: "svc", NetworkID: "wan", IP: reverseIP}))
	s.holds("p1", "wan", reverseIP, "101")
	if claimed, holder := claim("101", "p1"); !claimed || holder != nil {
		t.Errorf("claimed %t, holder %+v", claimed, holder)
	}
	s.holds("p1", "lan-wan", "10.1.0.2", "103")
	lan := externalservice.PVEPublicNetwork{ID: "lan-moved", CIDR: "10.1.0.0/24", Ranges: []string{"10.1.0.2-10.1.0.9"}}
	if a, err := ips.Allocate(ctx, "svc", "p2", "205", publicNIC, lan); err != nil || a.IP != "10.1.0.2" {
		t.Errorf("%+v, %v", a, err)
	}
}

// The sync finds one more address of a server while that is released, and the customer names it at once.
func TestReleaseLeavesAnAddressClaimedMeanwhile(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.zone(&oneZone{})
	s.forward = true
	ips := s.h.publicIPs
	_, err := ips.col.InsertOne(ctx, &PublicIP{ID: "svc/v1/10.0.0.5", ServiceID: "svc", NetworkID: "v1", IP: "10.0.0.5", ProjectID: "p1", ServerID: "101", NIC: privateNIC})
	s.must(err)
	hold := ips.hold
	ips.hold = func(ctx context.Context, a PublicIP) (bool, error) {
		if a.IP == reverseIP {
			s.holds("p1", "wan", "203.0.113.8", "101")
			s.send("alice", 200, "PUT", "p1/public-addresses/svc/203.0.113.8/reverse", `{"name":"b.example.org"}`)
		}
		return hold(ctx, a)
	}
	s.must(ips.ReleaseServer(ctx, "svc", "101"))
	left := func() *PublicIP {
		t.Helper()
		rows, err := ips.find(ctx, pgdoc.M{"$or": []pgdoc.M{{"serverId": "101"}, {"nic": HoldNIC}}})
		s.must(err)
		if len(rows) != 1 || rows[0].IP != "203.0.113.8" {
			t.Fatalf("%+v", rows)
		}
		return &rows[0]
	}
	if a := left(); !a.IsPublic() || a.ProjectID != "p1" {
		t.Errorf("released without a look at its name: %+v", a)
	}
	s.must(ips.ReleaseServer(ctx, "svc", "101"))
	if a := left(); !a.IsHold() {
		t.Errorf("not held: %+v", a)
	}
}

// releasedMeanwhile runs then once, right after a pass has read that the address is not held.
type releasedMeanwhile struct {
	*PublicIPRepo
	then func()
}

func (r *releasedMeanwhile) Holding(ctx context.Context, a reversedns.Address) (bool, error) {
	held, err := r.PublicIPRepo.Holding(ctx, a)
	if then := r.then; then != nil {
		r.then = nil
		then()
	}
	return held, err
}

// An address can be on two networks of a provider, and its name is that of one holder. The release of the other does not end it.
func TestReleaseLeavesTheNameOfAnotherHolder(t *testing.T) {
	s, ctx := newReverseSite(t), t.Context()
	s.zone(&oneZone{})
	s.forward = true
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	s.holds("p2", "moved", reverseIP, "202")
	s.must(s.h.publicIPs.ReleaseServer(ctx, "svc", "202"))
	var n reversedns.Name
	if _, err := s.h.reverseDNS.Names.Get(ctx, "svc/"+reverseIP, &n); err != nil || n.Name != "a.example.org" || n.ProjectID != "p1" {
		t.Errorf("%+v, %v", n, err)
	}
	if a := s.address(); a == nil || !a.IsPublic() {
		t.Errorf("%+v", a)
	}
}

// Without the zone nobody knows when the names left it, but the caches of others have them all the same.
func TestZoneRemovedWhileItsNameIsCached(t *testing.T) {
	named := func(t *testing.T) (*reverseSite, *oneZone) {
		s := newReverseSite(t)
		z := s.zone(&oneZone{})
		s.forward, s.public = true, []string{"a.example.org"}
		s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
		return s, z
	}
	release := func(s *reverseSite) {
		s.Helper()
		s.must(s.h.publicIPs.ReleaseServer(s.Context(), "svc", "101"))
	}
	isHeld := func(s *reverseSite, want bool, when string) {
		s.Helper()
		if a := s.address(); (a != nil) != want || want && !a.IsHold() {
			s.Fatalf("%s: %+v, want held %t", when, a, want)
		}
	}

	t.Run("after the name was taken out", func(t *testing.T) {
		s, z := named(t)
		release(s)
		s.pass(false)
		z.removed, s.public = true, nil
		s.pass(false)
		isHeld(s, true, "before the TTL is over")
		s.pass(true)
		isHeld(s, false, "after it")
	})
	t.Run("before that", func(t *testing.T) {
		s, z := named(t)
		z.down = true
		release(s)
		s.pass(false)
		z.removed = true
		s.pass(true)
		isHeld(s, true, "while the public DNS shows the name")
		s.public = nil
		s.pass(false)
		isHeld(s, true, "when it is gone for the first time")
		s.pass(false)
		isHeld(s, true, "before the TTL is over")
		s.pass(true)
		isHeld(s, false, "after it")
	})
	t.Run("before the release", func(t *testing.T) {
		s, z := named(t)
		s.send("alice", 200, "DELETE", reverseMine, "")
		z.removed, s.public = true, nil
		s.pass(false)
		release(s)
		isHeld(s, true, "before the TTL is over")
		s.pass(true)
		isHeld(s, false, "after it")
	})
	t.Run("while a pass that saw no hold is at work", func(t *testing.T) {
		s, z := named(t)
		z.down = true
		s.send("alice", 200, "DELETE", reverseMine, "")
		z.removed, s.public = true, nil
		late := &releasedMeanwhile{PublicIPRepo: s.h.publicIPs, then: func() {
			z.removed = false
			release(s)
			z.removed = true
		}}
		s.h.reverseDNS.Holds = late
		s.pass(false)
		if late.then != nil {
			t.Fatal("the pass did not ask whether the address is held")
		}
		isHeld(s, true, "after the pass that saw no hold")
		s.pass(false)
		isHeld(s, true, "before the TTL is over")
		s.pass(true)
		isHeld(s, false, "after it")
	})
	t.Run("and the provider serves the name now", func(t *testing.T) {
		s, z := named(t)
		z.removed = true
		s.pass(false)
		release(s)
		isHeld(s, false, "a name that only the provider can take out")
	})
}
