//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/miekg/dns"
	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type reverseTransport func(*http.Request) (*http.Response, error)

func (f reverseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type reverseDNSStage struct{ unclear, delegated, signed, changed, renamed, retired, emptied, dropped atomic.Bool }

func reverseProviderDNS(t *testing.T, zone, parent, target string, stage *reverseDNSStage) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		ask := q.Question[0]
		m := new(dns.Msg).SetReply(q)
		m.Authoritative = true
		h := dns.RR_Header{Name: ask.Name, Rrtype: ask.Qtype, Class: dns.ClassINET, Ttl: 300}
		legacy := parent
		if zone != parent {
			legacy = "legacy." + parent
		}
		label, tail, _ := strings.Cut(ask.Name, ".")
		soa := &dns.SOA{Hdr: dns.RR_Header{Name: parent, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 300},
			Ns: "127.0.0.1.", Mbox: "dns.example.org.", Serial: 1}
		if tail == legacy || ask.Name == legacy {
			soa.Hdr.Name = legacy
			if stage.dropped.Load() {
				soa.Hdr.Name = parent
			}
		}
		switch {
		case ask.Qtype == dns.TypePTR && stage.unclear.Load() && label == "31":
			m.Rcode = dns.RcodeServerFailure
		case ask.Name == zone && !q.RecursionDesired && ask.Qtype == dns.TypeNS && zone != parent:
			if stage.delegated.Load() {
				m.Authoritative = false
				m.Ns = []dns.RR{&dns.NS{Hdr: h, Ns: "127.0.0.1."}}
			} else {
				m.Ns = []dns.RR{soa}
			}
		case ask.Name == zone && zone != parent && ask.Qtype == dns.TypeDS:
			m.Ns = []dns.RR{soa}
			if stage.signed.Load() {
				m.Answer = []dns.RR{&dns.DS{Hdr: h, KeyTag: 1, Algorithm: 8, DigestType: 2, Digest: strings.Repeat("11", 32)}}
			}
		case zone != parent && (ask.Name == zone || tail == zone) && stage.delegated.Load():
			if reply, _, err := (&dns.Client{Net: "tcp"}).Exchange(q, target); err == nil {
				m = reply
			} else {
				m.Rcode = dns.RcodeServerFailure
			}
		case ask.Qtype == dns.TypeSOA && (ask.Name == parent || ask.Name == legacy):
			m.Answer = []dns.RR{soa}
		case ask.Qtype == dns.TypeNS && (ask.Name == parent || ask.Name == legacy):
			m.Answer = []dns.RR{&dns.NS{Hdr: h, Ns: "127.0.0.1."}}
		case zone != parent && tail == parent && (ask.Qtype == dns.TypePTR || ask.Qtype == dns.TypeCNAME):
			child := legacy
			if stage.delegated.Load() {
				child = zone
			}
			h.Rrtype = dns.TypeCNAME
			m.Answer = []dns.RR{&dns.CNAME{Hdr: h, Target: label + "." + child}}
		case ask.Qtype == dns.TypePTR && tail == legacy:
			if stage.retired.Load() {
				m.Authoritative = false
				m.Rcode = dns.RcodeRefused
				break
			}
			var ptrs []string
			switch label {
			case "2":
				ptrs = []string{"gateway.example.org.", "node.example.org."}
				if stage.changed.Load() {
					ptrs = []string{"gateway.example.org.", "renamed.example.org."}
				}
			case "7":
				ptrs = []string{"mail.example.org."}
				if stage.renamed.Load() {
					ptrs = []string{"late.example.org."}
				}
			case "8":
				if stage.changed.Load() {
					ptrs = []string{"added.example.org."}
				}
			}
			if stage.emptied.Load() || stage.dropped.Load() {
				ptrs = nil
			}
			for _, p := range ptrs {
				m.Answer = append(m.Answer, &dns.PTR{Hdr: h, Ptr: p})
			}
			if len(ptrs) == 0 {
				m.Ns = []dns.RR{soa}
			}
		default:
			m.Ns = []dns.RR{soa}
		}
		_ = w.WriteMsg(m)
	})}
	go s.ActivateAndServe()
	t.Cleanup(func() { _ = s.Shutdown() })
	return listener.Addr().String()
}

func TestPreparedReverseZoneOnPowerDNS(t *testing.T) {
	for version, image := range powerDNSImages {
		t.Run(version, func(t *testing.T) {
			ds, _ := startPowerDNS(t, image)
			for _, tc := range []struct {
				block, zone, parent, node, customer string
				lostPOST, retire                    bool
				scenario                            string
			}{
				{"192.0.2.0/24", "2.0.192.in-addr.arpa.", "2.0.192.in-addr.arpa.", "192.0.2.2", "192.0.2.7", false, false, ""},
				{"198.51.100.0/27", "0/27.100.51.198.in-addr.arpa.", "100.51.198.in-addr.arpa.", "198.51.100.2", "198.51.100.7", true, false, ""},
				{"203.0.113.0/27", "0/27.113.0.203.in-addr.arpa.", "113.0.203.in-addr.arpa.", "203.0.113.2", "203.0.113.7", false, true, ""},
				{"198.51.100.0/27", "0/27.100.51.198.in-addr.arpa.", "100.51.198.in-addr.arpa.", "198.51.100.2", "198.51.100.7", false, false, "allocated while waiting"},
				{"198.51.100.0/27", "0/27.100.51.198.in-addr.arpa.", "100.51.198.in-addr.arpa.", "198.51.100.2", "198.51.100.7", false, false, "emptied while waiting"},
				{"198.51.100.0/27", "0/27.100.51.198.in-addr.arpa.", "100.51.198.in-addr.arpa.", "198.51.100.2", "198.51.100.7", false, false, "emptied after delegation"},
				{"203.0.113.0/27", "0/27.113.0.203.in-addr.arpa.", "113.0.203.in-addr.arpa.", "203.0.113.2", "203.0.113.7", false, false, "dropped after delegation"},
				{"192.0.2.0/24", "2.0.192.in-addr.arpa.", "2.0.192.in-addr.arpa.", "192.0.2.2", "192.0.2.7", false, false, "emptied after a release"},
			} {
				t.Run(strings.TrimSpace(tc.block+" "+tc.scenario), func(t *testing.T) {
					ctx := t.Context()
					t.Cleanup(func() { _ = ds.Delete(context.Background(), dnsnames.Site, tc.zone) })
					f := newDNSFixture(t)
					var stage reverseDNSStage
					resolver := reverseProviderDNS(t, tc.zone, tc.parent, net.JoinHostPort("127.0.0.1", ds.DNSPort), &stage)
					_, oldPort, _ := net.SplitHostPort(resolver)
					s := reversedns.New(f.db)
					if err := s.EnsureTables(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := s.Networks.InsertOne(ctx, reversedns.Network{ID: "pve/net", ServiceID: "pve", NetworkID: "net", On: true}); err != nil {
						t.Fatal(err)
					}
					a := reversedns.Address{IP: tc.customer, ProjectID: "p1", ServiceID: "pve", NetworkID: "net", AllocatedAt: time.Now().UTC()}
					allocated := true
					s.Addresses = func(context.Context) ([]reversedns.Address, error) {
						if allocated {
							return []reversedns.Address{a}, nil
						}
						return nil, nil
					}
					s.Held = func(_ context.Context, want reversedns.Address) (bool, error) { return allocated && want == a, nil }
					s.Resolvers = func(context.Context, string) ([]string, error) { return []string{resolver}, nil }
					s.Points = func(context.Context, []string, string, netip.Addr) (bool, error) { return true, nil }
					client := *ds
					client.DNSPort = oldPort
					var cut atomic.Bool
					client.HTTP = &http.Client{Transport: reverseTransport(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/zones") && cut.Swap(false) {
							if tc.lostPOST {
								if res, err := http.DefaultTransport.RoundTrip(r); err == nil {
									_ = res.Body.Close()
								}
							}
							return nil, errors.New("lost provider reply with sentinel text")
						}
						return http.DefaultTransport.RoundTrip(r)
					})}
					z := &reversedns.Zones{Service: s, Engine: f.h.DNSNames(), Place: f.h.ReverseZonePlace,
						Load: func(_ context.Context, id string) (*externalservice.ExternalService, error) {
							return &externalservice.ExternalService{ID: id, Config: map[string]any{"provider": "proxmox", "network": map[string]any{"publicNetworks": []any{map[string]any{"id": "net", "cidr": tc.block}}}}}, nil
						},
						OpenPowerDNS: func(context.Context, string) (*powerdns.Service, string, error) { return &client, "Site DNS", nil },
					}
					s.Writer = z
					f.h.SetReverseDNS(s)
					in := reversedns.ZoneInput{Block: tc.block, Zone: tc.zone, ServiceID: "pve", NetworkID: "net", DNSServiceID: "dns"}
					doors := func() map[string]dnsnames.Door {
						t.Helper()
						d, err := z.Engine.Doors(ctx, "p1", []string{"_acme-challenge.mail.example.org", "_acme-challenge." + strings.TrimSuffix(tc.zone, ".")}, 0)
						if err != nil {
							t.Fatal(err)
						}
						return d
					}
					before := doors()
					stage.unclear.Store(true)
					if _, err := z.Create(ctx, in); err == nil || httpStatus(err) != 409 {
						t.Fatalf("incomplete create: %v", err)
					}
					if n, err := s.Zones.Count(ctx, pgdoc.M{}); n != 0 || err != nil {
						t.Fatalf("incomplete inventory made a row: %d, %v", n, err)
					}
					stage.unclear.Store(false)
					cut.Store(true)
					if _, err := z.Create(ctx, in); err == nil || strings.Contains(err.Error(), "sentinel text") {
						t.Fatalf("cut did not return a safe error: %v", err)
					}
					view, err := z.Create(ctx, in)
					if err != nil || view.State != reversedns.Waiting || view.Error != "" || len(view.Names) != 2 || len(view.Names[0].Names) != 2 {
						t.Fatalf("resume: %+v, %v", view, err)
					}
					if !reflect.DeepEqual(before, doors()) {
						t.Fatal("adding a reverse zone changed the project's certificate doors")
					}
					var kept reversedns.Name
					if found, err := s.Names.Get(ctx, reversedns.NameID("pve", a.IP), &kept); !found || err != nil || !kept.Kept || kept.Name != "mail.example.org" {
						t.Fatalf("not kept: %+v, %v", kept, err)
					}
					block := netip.MustParsePrefix(in.Block)
					owner := func(ip string) string { return powerdns.NameInZone(view.Zone.Zone, block, netip.MustParseAddr(ip)) }
					verify := func(want string) {
						t.Helper()
						if err := ds.AuthoritativeCheck(ctx, view.Zone.Zone, []string{owner(tc.node) + " gateway.example.org node.example.org", want}); err != nil {
							t.Fatal(err)
						}
					}
					verify(owner(a.IP) + " mail.example.org")
					if tc.scenario == "emptied after a release" {
						ips := project.NewPublicIPRepo(f.db)
						f.h.SetPublicIPs(ips)
						s.Addresses, s.Held, s.Holds = ips.HeldAddresses, ips.HoldsAddress, ips
						mustInsert(t, f.db, "pvePublicIp", project.PublicIP{ID: "pve/net/" + a.IP, ServiceID: "pve", NetworkID: "net", IP: a.IP, Prefix: 24, ProjectID: "p1", ServerID: "101", NIC: "net1", CreatedAt: &a.AllocatedAt})
						if err := ips.ReleaseServer(ctx, "pve", "101"); err != nil {
							t.Fatal(err)
						}
						pass := func(held bool) {
							t.Helper()
							s.Pass(ctx)
							if got, err := ips.Holding(ctx, a); got != held || err != nil {
								t.Fatalf("held: %v, %v", got, err)
							}
							past := time.Now().UTC().Add(-25 * time.Hour)
							if _, err := s.Names.SetFields(ctx, pgdoc.M{"_id": kept.ID}, pgdoc.M{"goneAt": past, "checkedAt": past}, nil); err != nil {
								t.Fatal(err)
							}
						}
						pass(true)
						verify(owner(a.IP)) // out of our zone, and the TTL has begun
						pass(true)          // the TTL is over, and the provider before still answers with the name
						stage.emptied.Store(true)
						pass(false)
						if n, err := s.Names.Count(ctx, pgdoc.M{}); n != 0 || err != nil {
							t.Fatalf("the hold left %d rows: %v", n, err)
						}
						return
					}
					if tc.scenario != "" {
						check := func() reversedns.ZoneView {
							t.Helper()
							if _, err := s.Zones.SetByID(ctx, view.ID, pgdoc.M{"copiedAt": time.Now().UTC().Add(-2 * time.Hour)}, nil); err != nil {
								t.Fatal(err)
							}
							got, err := z.CheckNow(ctx, view.ID)
							if err != nil {
								t.Fatal(err)
							}
							return got
						}
						allocateAndCopy := func(b reversedns.Address, want string) {
							t.Helper()
							s.Addresses = func(context.Context) ([]reversedns.Address, error) { return []reversedns.Address{a, b}, nil }
							s.Held = func(_ context.Context, addr reversedns.Address) (bool, error) { return addr == a || addr == b, nil }
							stage.changed.Store(true)
							check()
							var added reversedns.Name
							if found, err := s.Names.Get(ctx, reversedns.NameID(b.ServiceID, b.IP), &added); err != nil || !found || !added.HeldBy(b) || !added.Kept || added.Name != want || added.Published != want {
								t.Fatalf("late provider name: %+v, %v", added, err)
							}
							if err := ds.AuthoritativeCheck(ctx, tc.zone, []string{owner(b.IP) + " " + want}); err != nil {
								t.Fatalf("copied PTRs for %s: %v", b.IP, err)
							}
						}
						if tc.scenario == "allocated while waiting" {
							// The provider replaced node but left gateway in the set.
							// Only the new name belongs to the new holder.
							b := a
							b.IP, b.ProjectID = tc.node, "p2"
							allocateAndCopy(b, "renamed.example.org")
							return
						}
						stand := func() {
							t.Helper()
							verify(owner(a.IP) + " mail.example.org")
							var now reversedns.Name
							if _, err := s.Names.Get(ctx, kept.ID, &now); err != nil || !now.Kept || now.Name != "mail.example.org" || now.Published != now.Name {
								t.Fatalf("the customer's kept name: %+v, %v", now, err)
							}
						}
						if tc.scenario == "emptied while waiting" {
							// The allocation can end after the inventory listed it. A late
							// provider change must not escape the old holder's cleanup.
							stage.renamed.Store(true)
							s.Held = func(context.Context, reversedns.Address) (bool, error) { return false, nil }
							check()
							stand()
							stage.renamed.Store(false)

							// A first PTR added at an allocated address during handoff
							// is inventory, not a leftover from a previous allocation.
							b := a
							b.IP = netip.MustParseAddr(a.IP).Next().String()
							allocateAndCopy(b, "added.example.org")
							if err := ds.AuthoritativeCheck(ctx, tc.zone, []string{owner(tc.node) + " gateway.example.org renamed.example.org"}); err != nil {
								t.Fatalf("copy of a change: %v", err)
							}
							stage.changed.Store(false)
							check()
							verify("8." + tc.zone) // one removal, while other names stand
							stage.emptied.Store(true)
							if got := check(); got.State != reversedns.Waiting {
								t.Fatalf("live without a delegation: %s", got.Message)
							}
							stand()
						}
						stage.delegated.Store(true)
						stage.emptied.Store(true)
						stage.dropped.Store(tc.scenario == "dropped after delegation")
						if got := check(); got.State != reversedns.Live || got.Delegated != 32 || got.Message != "" {
							t.Fatalf("cutover: %s %d %s", got.State, got.Delegated, got.Message)
						}
						stand()
						return
					}
					if _, err := z.Set(ctx, &view.Zone, netip.MustParseAddr(a.IP), "fenced.example.org", "mail.example.org", func(context.Context, int) (bool, error) { return false, nil }); !errors.Is(err, reversedns.ErrChanged) {
						t.Fatalf("write fence: %v", err)
					}
					verify(owner(a.IP) + " mail.example.org")
					if tc.zone == tc.parent {
						if _, err := s.Set(ctx, a, "new.example.org"); err != nil {
							t.Fatal(err)
						}
						verify(owner(a.IP) + " new.example.org")
					}
					if _, err := s.Clear(ctx, a); err != nil {
						t.Fatal(err)
					}
					verify(owner(a.IP))
					if tc.zone == tc.parent && version == "4.9.18" {
						otherService := *s
						other := *z
						other.Service, otherService.Writer = &otherService, &other
						other.Engine = dnsnames.NewEngine(z.Engine.Store, z.Engine.Places, z.Engine.Resolvers)
						var group errgroup.Group
						var entries []string
						for i := range 50 {
							ip := netip.AddrFrom4([4]byte{192, 0, 2, byte(100 + i)})
							name := fmt.Sprintf("server-%d.example.org", i)
							entries = append(entries, owner(ip.String())+" "+name)
							writer := []*reversedns.Zones{z, &other}[i%2]
							group.Go(func() error {
								_, err := writer.Set(ctx, &view.Zone, ip, name, "", func(context.Context, int) (bool, error) { return true, nil })
								return err
							})
						}
						if err := group.Wait(); err != nil {
							t.Fatal(err)
						}
						if err := ds.AuthoritativeCheck(ctx, tc.zone, entries); err != nil {
							t.Fatal(err)
						}
					}
					if tc.zone != tc.parent {
						allocated = false
						stage.changed.Store(!tc.retire)
						stage.delegated.Store(true)
						stage.signed.Store(true)
						blocked, err := z.CheckNow(ctx, view.ID)
						if err != nil || blocked.State != reversedns.Waiting || !strings.Contains(blocked.Message, "DS record") {
							t.Fatalf("DS did not block handoff: %s %s %v", blocked.State, blocked.Message, err)
						}
						stage.signed.Store(false)
						past := time.Now().UTC().Add(-25 * time.Hour)
						if _, err := s.Names.SetFieldsOne(ctx, pgdoc.M{"_id": kept.ID}, pgdoc.M{"goneAt": past, "checkedAt": past}, nil); err != nil {
							t.Fatal(err)
						}
						s.Pass(ctx)
						if rows, err := s.Names.Count(ctx, pgdoc.M{}); rows != 0 || err != nil {
							t.Fatalf("clear and release left %d rows: %v", rows, err)
						}
						if tc.retire {
							stage.retired.Store(true)
							live, err := z.CheckNow(ctx, view.ID)
							if err != nil || live.State != reversedns.Live || live.Delegated != 32 {
								t.Fatalf("cutover after old zone retired: %s %s %v", live.State, live.Message, err)
							}
							verify(owner(a.IP))
							// The recursive answer predates the write. A delegated PTR
							// must not become a request to the former provider.
							allocated = true
							n, err := s.Set(ctx, a, "new.example.org")
							if err != nil || n.State != reversedns.Written || len(n.Listed) != 0 {
								t.Fatalf("after delegated write: %+v, %v", n, err)
							}
							if n, err := s.Set(ctx, a, "new.example.org"); err != nil || n.State != reversedns.Active {
								t.Fatalf("after public confirmation: %+v, %v", n, err)
							}
							return
						}
						if err := z.Delete(ctx, view.ID); httpStatus(err) != 409 {
							t.Fatalf("deleted delegated waiting zone: %v", err)
						}
						node := owner(tc.node)
						setNode := func(names ...string) {
							t.Helper()
							if err := ds.SetRecord(ctx, dnsnames.Site, tc.zone, node, "PTR", 300, names, nil); err != nil {
								t.Fatal(err)
							}
						}
						setNode("operator-edit.example.org.")
						blocked, err = z.CheckNow(ctx, view.ID)
						if err != nil || blocked.State != reversedns.Waiting || !strings.Contains(blocked.Message, "conflicts") {
							t.Fatalf("unknown live PTR did not block handoff: %s %s %v", blocked.State, blocked.Message, err)
						}
						if err := ds.AuthoritativeCheck(ctx, tc.zone, []string{node + " operator-edit.example.org"}); err != nil {
							t.Fatal(err)
						}
						setNode("gateway.example.org.", "node.example.org.")
						live, err := z.CheckNow(ctx, view.ID)
						if err != nil || live.State != reversedns.Live || live.Delegated != 32 {
							t.Fatalf("cutover: %s %s %v", live.State, live.Message, err)
						}
						if err := ds.AuthoritativeCheck(ctx, tc.zone, []string{owner(tc.node) + " gateway.example.org renamed.example.org", "8." + tc.zone + " added.example.org", owner(a.IP)}); err != nil {
							t.Fatalf("cutover lost provider changes or restored the customer's removed name: %v", err)
						}
						if err := z.Delete(ctx, view.ID); httpStatus(err) != 409 {
							t.Fatalf("deleted live zone: %v", err)
						}
						stage.delegated.Store(false)
						moved, err := z.CheckNow(ctx, view.ID)
						if err != nil || moved.State != reversedns.Waiting {
							t.Fatalf("delegation did not move: %s, %v", moved.Message, err)
						}
						if err := z.Delete(ctx, view.ID); err != nil {
							t.Fatalf("delete after move: %v", err)
						}
					}
				})
			}
		})
	}
}

func TestReverseProviderGuards(t *testing.T) {
	f := newDNSFixture(t)
	ctx := t.Context()
	const zone = "0-1.2.0.192.in-addr.arpa."
	const id = "zone-provider"
	const account = "proxcloud:site"
	const soa = "ns.example.org. hostmaster.example.org. 1 120 60 3600 300"
	provider := func(account, soa, node, customer string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/zones/"+zone) {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(powerdns.Zone{Name: zone, Account: account, RRSets: []powerdns.RRSet{
				{Name: zone, Type: "SOA", TTL: 300, Records: []powerdns.Record{{Content: soa}}},
				{Name: "0." + zone, Type: "PTR", TTL: 300, Records: []powerdns.Record{{Content: node}}},
				{Name: "1." + zone, Type: "PTR", TTL: 300, Records: []powerdns.Record{{Content: customer}}},
			}})
		}))
		t.Cleanup(s.Close)
		return s
	}
	old, same := provider(account, soa, "node.example.org.", "mail.example.org."), provider(account, soa, "node.example.org.", "mail.example.org.")
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "name": id, "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "powerdns", "apiUrl": old.URL, "region": "r1", "nameservers": []string{"ns.example.org"}}, "secret": pgdoc.M{"apiKey": "old-key"}})
	names := reversedns.New(f.db)
	if err := names.EnsureTables(ctx); err != nil {
		t.Fatal(err)
	}
	es := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key"))
	h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, nil, nil, nil, nil, es, "", "", "")
	h.SetReverseDNS(names)
	r := chi.NewRouter()
	h.Routes(r)
	request := func(method, path string, body any, code int) string {
		t.Helper()
		data, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/admin/service/"+id+path, bytes.NewReader(data))
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "operator"})))
		if w.Code != code || strings.Contains(w.Body.String(), "renewed-key") {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	mustInsert(t, f.db, "dns_reverse_network", reversedns.Network{ID: "pve/net", ServiceID: "pve", NetworkID: "net", On: true, DNSServiceID: id})
	request(http.MethodDelete, "", nil, 409)
	mustInsert(t, f.db, "dns_reverse_zone", reversedns.Zone{
		ID: "192.0.2.0-31", Block: "192.0.2.0/31", Zone: zone, DNSServiceID: id, ServiceID: "pve", NetworkID: "net",
		Prior: map[string][]string{"192.0.2.0": {"node.example.org"}, "192.0.2.1": nil},
	})
	mustInsert(t, f.db, "dns_ptr", reversedns.Name{
		ID: "pve/192.0.2.1", ServiceID: "pve", NetworkID: "net", IP: "192.0.2.1", Published: "mail.example.org",
	})
	if _, err := f.db.C("project").SetFields(ctx, pgdoc.M{"_id": "p1"}, pgdoc.M{"services": []any{pgdoc.M{"serviceId": id}}}, nil); err != nil {
		t.Fatal(err)
	}
	request(http.MethodDelete, "", nil, 409)
	update := func(url string, code int) string {
		return request(http.MethodPut, "/update", pgdoc.M{"config": pgdoc.M{"apiUrl": url}, "secret": pgdoc.M{"apiKey": "renewed-key"}}, code)
	}
	update(provider(account, strings.Replace(soa, "ns.example.org.", "ns.other.example.org.", 1), "node.example.org.", "mail.example.org.").URL, 409)
	update(same.URL, 200)
	same.Close()
	update(provider("proxcloud:other", soa, "node.example.org.", "mail.example.org.").URL, 409)
	update(provider(account, "not an soa", "node.example.org.", "mail.example.org.").URL, 409)
	if body := update(provider(account, soa, "node.example.org.", "different.example.org.").URL, 409); !strings.Contains(body, "192.0.2.1 ") {
		t.Fatalf("the refusal does not name the address: %s", body)
	}
	update(old.URL, 200)
	old.Close()
	update(provider(account, soa, "node-new.example.org.", "different.example.org.").URL, 409)
	final := provider(account, soa, "node-new.example.org.", "mail.example.org.")
	update(final.URL, 200) // the operator renamed the node

	// The address in use now redirects, for example to https: the final address can be saved, with the same checks.
	moved := httptest.NewServer(http.RedirectHandler(final.URL, http.StatusMovedPermanently))
	t.Cleanup(moved.Close)
	if ok, err := f.db.C("externalService").SetByID(ctx, id, pgdoc.M{"config.apiUrl": moved.URL}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	update(provider("proxcloud:other", soa, "node-new.example.org.", "mail.example.org.").URL, 409)
	update(provider(account, "not an soa", "node-new.example.org.", "mail.example.org.").URL, 409)
	if body := update(provider(account, soa, "node-new.example.org.", "different.example.org.").URL, 409); !strings.Contains(body, "192.0.2.1 ") {
		t.Fatalf("the refusal does not name the address: %s", body)
	}
	update(final.URL, 200)
}

func httpStatus(err error) int {
	if h, ok := errors.AsType[*httpx.HTTPError](err); ok {
		return h.Status
	}
	return 0
}
