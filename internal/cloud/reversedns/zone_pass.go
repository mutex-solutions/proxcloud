package reversedns

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (s *Zones) get(ctx context.Context, id string) (z Zone, err error) {
	found, err := s.Service.Zones.Get(ctx, id, &z)
	if err == nil && !found {
		err = httpx.NotFound("Reverse zone not found")
	}
	return z, err
}

func (s *Zones) Pass(ctx context.Context) {
	var rows []Zone
	if err := s.Service.Zones.Find(ctx, pgdoc.M{}, &rows); err != nil {
		return
	}
	g := new(errgroup.Group)
	g.SetLimit(4)
	for _, z := range rows {
		every := 10 * time.Minute
		if z.State == Live {
			every = time.Hour
		}
		if z.CopiedAt == nil || time.Since(at(z.CheckedAt)) < every {
			continue
		}
		g.Go(func() error { _, _ = s.checkNow(ctx, z.ID, false); return nil })
	}
	_ = g.Wait()
}

func (s *Zones) CheckNow(ctx context.Context, id string) (ZoneView, error) {
	return s.checkNow(ctx, id, true)
}

func (s *Zones) checkNow(ctx context.Context, id string, view bool) (out ZoneView, err error) {
	ctx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()
	db := s.Service.Zones.DB()
	err = db.WithAdvisoryLockWait(ctx, ZonesLock, true, 5*time.Second, func(ctx context.Context) error {
		return db.WithAdvisoryLockWait(ctx, "dns-reverse-check:"+id, false, time.Second, func(ctx context.Context) error {
			z, err := s.get(ctx, id)
			if err != nil {
				return err
			}
			if z.CopiedAt == nil {
				return zoneConflict("Finish creating the reverse zone before checking delegation")
			}
			s.checkDelegation(ctx, &z)
			now := time.Now().UTC()
			z.CheckedAt = &now
			if _, err := s.Service.Zones.SetFieldsOne(ctx, pgdoc.M{"_id": z.ID}, pgdoc.M{
				"checkedAt": now, "state": z.State, "liveAt": z.LiveAt, "message": z.Message, "delegated": z.Delegated,
			}, nil); err != nil {
				return err
			}
			if view {
				out, err = s.View(ctx, z)
			}
			return err
		})
	})
	return out, err
}

func (s *Zones) checkDelegation(ctx context.Context, z *Zone) {
	block, _ := netip.ParsePrefix(z.Block)
	ips := blockIPs(block)
	z.Message, z.Delegated = "", 0
	ds, _, err := s.Server(ctx, z.DNSServiceID)
	if err != nil {
		z.Message = msgServer
		return
	}
	api, cancel := context.WithTimeout(ctx, 4*time.Second)
	live, err := ds.ReverseZone(api, dnsnames.Site, z.Zone)
	cancel()
	if err != nil || live == nil {
		z.Message = msgServer
		return
	}
	ours := apexNS(live)
	resolvers, _ := s.Resolvers(ctx, z.DNSServiceID)
	d, err := delegationOf(ctx, *z, ds, resolvers, ours, ips)
	z.Delegated = d.count
	switch {
	case err != nil:
		z.Message = errDelegation.Error()
	case d.ds:
		z.Message = "Remove the DS record at the parent before delegating this unsigned zone"
	case !d.ready:
		z.Message = "Waiting for the parent NS and reverse aliases to point to this zone"
		if z.State == Live && !d.pointsHere {
			z.State, z.LiveAt = Waiting, nil
			return
		}
	}
	if err != nil || d.ds {
		d.ready = false
	}
	if z.State == Live {
		if d.ready {
			if directZone(ctx, ds, *z, ips, live.RRSets, d.ns) != nil {
				z.Message = "Not every delegated name server confirms the reverse zone"
			} else if err := s.copyInventory(ctx, z, ips, nil, ds, false, ours); err != nil {
				z.Message = "A leftover PTR could not be removed safely"
			}
		}
		return
	}
	if !d.ready && time.Since(at(z.CopiedAt)) < time.Hour {
		return
	}

	// Check the complete public inventory again before handoff. If it now points
	// here, also ask the old authorities while they still have the original PTRs.
	inv, incomplete := s.inventory(ctx, *z, ips, ds)
	if len(incomplete) != 0 {
		z.Message = "The complete public PTR inventory could not be confirmed"
		return
	}
	if err := s.copyInventory(ctx, z, ips, inv, ds, d.ready, ours); err != nil {
		switch {
		case errors.Is(err, ErrOther):
			z.Message = "Some PTR records differ from the last copied values; resolve the conflicts before cutover"
		case errors.Is(err, errDelegation):
			z.Message = "The previous PTR inventory could not be verified at the provider"
		default:
			z.Message = "The reverse zone could not be synchronized"
		}
		return
	}
	if !d.ready {
		return
	}
	api, cancel = context.WithTimeout(ctx, 4*time.Second)
	live, err = ds.ReverseZone(api, dnsnames.Site, z.Zone)
	cancel()
	if err != nil || live == nil || directZone(ctx, ds, *z, ips, live.RRSets, d.ns) != nil {
		z.Message = "Not every delegated name server confirms the reverse zone"
		return
	}
	now := time.Now().UTC()
	z.State, z.LiveAt, z.Message = Live, &now, ""
}

func directZone(ctx context.Context, ds *powerdns.Service, z Zone, ips []netip.Addr, sets []powerdns.RRSet, ns []string) error {
	ctx, cancel := context.WithTimeout(ctx, zoneBudget)
	defer cancel()
	block, _ := netip.ParsePrefix(z.Block)
	var entries []string
	for _, ip := range ips {
		owner := powerdns.NameInZone(z.Zone, block, ip)
		set, _ := powerdns.Find(sets, powerdns.NormalizeZone(owner), "PTR")
		entries = append(entries, strings.Join(append([]string{owner}, ptrValues(set)...), " "))
	}
	check := *ds
	check.Nameservers = ns
	return check.AuthoritativeCheck(ctx, z.Zone, entries)
}

func unionNames(a, b []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(a, b))))
}

func (s *Zones) copyInventory(ctx context.Context, z *Zone, ips []netip.Addr, inv map[string]dnsnames.Reverse, ds *powerdns.Service, final bool, ours []string) error {
	block, _ := netip.ParsePrefix(z.Block)
	seen := sourcesOf(inv)
	own := func(ip netip.Addr, src ZoneSource) bool {
		return here(*z, ip, dnsnames.Reverse{Confirmed: true, Name: src.Name, Zone: src.Zone, NameServers: src.NameServers}, ours)
	}
	if final {
		// The resolver may still see the old provider on one address, even if the
		// parent has switched. Either view must agree with its authoritative NS.
		ask, cancel := context.WithTimeout(ctx, zoneBudget)
		defer cancel()
		updates := make([]*ZoneSource, len(ips))
		failed := make([]bool, len(ips))
		eachIP(ask, ips, func(i int, ip netip.Addr) {
			key := ip.String()
			old := z.Sources[key]
			if own(ip, seen[key]) && old.Name != "" && !own(ip, old) {
				names, answered, err := previousPTR(ask, ds, old, powerdns.NameInZone(z.Zone, block, ip)+".", ours)
				failed[i] = err != nil
				if answered {
					old.Pointers = names
					updates[i] = &old
				}
			}
		})
		// Without an old answer the public one stays. Answers from our own zone
		// use the old snapshot below.
		for i, ip := range ips {
			if failed[i] {
				return errDelegation
			}
			if updates[i] != nil {
				seen[ip.String()] = *updates[i]
			}
		}
	}

	// Once a path is ours, its own data cannot authorize dropping a record from
	// the previous provider's snapshot. Nor can a provider that empties its zone
	// to retire it: a missing name is a removal only while another copied name
	// still stands in the same zone.
	stands := map[string]bool{}
	for _, ip := range ips {
		key := ip.String()
		old, src := z.Sources[key], seen[key]
		if own(ip, src) {
			seen[key] = old
		} else if len(old.Pointers) > 0 && len(src.Pointers) > 0 {
			stands[src.Zone] = true
		}
	}
	for key, src := range seen {
		old := z.Sources[key]
		if len(src.Pointers) == 0 && len(old.Pointers) > 0 && src.Name == old.Name && src.Zone == old.Zone && !stands[old.Zone] {
			seen[key] = old
		}
	}

	next := *z
	next.Sources = maps.Clone(z.Sources)
	conflict := false
	err := s.edit(ctx, *z, func(ctx context.Context, p dnsnames.PowerDNS) error {
		// A customer may have removed a copied PTR while we were checking DNS.
		current, err := s.get(ctx, z.ID)
		if err != nil {
			return err
		}
		next.Prior = current.Prior
		return s.Service.Zones.DB().WithTx(ctx, func(ctx context.Context) error {
			var rows []Name
			// Address locks keep a customer wish ahead of any copy. Always take
			// these after the zone lock, including when there is no row yet.
			for _, ip := range ips {
				if err := s.Service.Zones.DB().LockXact(ctx, lockOf(NameID(z.ServiceID, ip.String()))); err != nil {
					return err
				}
			}
			if err := s.Names.Find(ctx, pgdoc.M{"serviceId": z.ServiceID, "networkId": z.NetworkID}, &rows); err != nil {
				return err
			}
			by := make(map[string]Name, len(rows))
			for _, n := range rows {
				by[n.IP] = n
			}
			held, err := s.holders(ctx, *z)
			if err != nil {
				return err
			}
			var keep []ZoneName
			err = p.Service.EditReverse(ctx, dnsnames.Site, p.Zone, func(sets []powerdns.RRSet) ([]powerdns.RRSet, error) {
				var patches []powerdns.RRSet
				for _, ip := range ips {
					key := ip.String()
					n, hasRow := by[key]
					if inv == nil && (hasRow || held[key].ProjectID == "") {
						continue // a live zone only clears leftovers at newly allocated addresses
					}
					before, known := next.Prior[key]
					old, src := z.Sources[key], seen[key]
					if inv == nil {
						src = old
					}
					owner := powerdns.NormalizeZone(powerdns.NameInZone(z.Zone, block, ip))
					set, _ := powerdns.Find(sets, owner, "PTR")
					got := ptrValues(set)
					if len(src.Pointers) == 0 && len(old.Pointers) != 0 && (src.Name != old.Name || src.Zone != old.Zone) {
						conflict = true // a negative from another zone is not proof that the former provider removed its set
						continue
					}
					if hasRow && (!n.Kept || len(n.Remove) > 0 || n.Pending != nil || !n.HeldBy(held[key])) {
						if final && !slices.Equal(src.Pointers, old.Pointers) && n.Published == "" && len(n.Remove) == 0 {
							conflict = true // the customer's wish has not superseded the provider's change yet
						}
						continue
					}
					extra := slices.DeleteFunc(slices.Clone(before), func(v string) bool { return slices.Contains(old.Pointers, v) })
					want := unionNames(src.Pointers, extra)
					if known {
						// Don't re-import a copied name that the portal removed.
						want = slices.DeleteFunc(want, func(v string) bool { return slices.Contains(old.Pointers, v) && !slices.Contains(before, v) })
					}
					// A release locks the allocation, not the advisory key. Keep it
					// locked until both the PTR and the holder's row are updated.
					if held[key].ProjectID != "" && (!hasRow || !slices.Equal(before, want)) {
						stillHeld, err := s.Held(ctx, held[key])
						if err != nil {
							return nil, err
						}
						if !stillHeld {
							return nil, ErrChanged
						}
						if !hasRow {
							// A provider addition does not transfer the old names to the new holder.
							want = slices.DeleteFunc(want, func(v string) bool { return slices.Contains(before, v) })
						}
					}
					if !slices.Equal(got, want) {
						if !known || !slices.Equal(got, before) || len(set.Records) != len(got) {
							conflict = true
							continue
						}
						patches = append(patches, ptrSet(owner, want))
					}
					next.Prior[key], next.Sources[key] = want, src
					if !hasRow && held[key].ProjectID != "" && len(want) > 0 {
						// A late provider addition belongs in the same inventory as at setup.
						if err := s.Keep(ctx, held[key], want[0]); err != nil {
							return nil, err
						}
					}
					if n.Kept && !slices.Contains(want, n.Name) {
						keep = append(keep, ZoneName{IP: key, Names: want})
					}
				}
				return patches, nil
			})
			if err != nil {
				return err
			}
			for _, k := range keep {
				a := held[k.IP]
				if _, err := s.change(ctx, NameID(a.ServiceID, a.IP), func(n *Name) bool {
					if !n.Kept || !n.HeldBy(a) {
						return false
					}
					name := ""
					if len(k.Names) > 0 {
						name = k.Names[0]
					}
					n.wish(name)
					n.Kept, n.Published = name != "", name
					return true
				}); err != nil {
					return err
				}
			}
			now := time.Now().UTC()
			next.CopiedAt = &now
			_, err = s.Service.Zones.Replace(ctx, z.ID, &next)
			return err
		})
	})
	if err == nil {
		*z = next
		if conflict {
			return ErrOther
		}
	}
	return err
}

func (s *Zones) Delete(ctx context.Context, id string) error {
	return s.Service.Zones.DB().WithAdvisoryLockWait(ctx, ZonesLock, false, 5*time.Second, func(ctx context.Context) error {
		z, err := s.get(ctx, id)
		if err != nil {
			return err
		}
		if z.State == Live {
			return zoneConflict("This reverse zone is live. Move the delegation and check it again before deleting")
		}
		ds, _, err := s.Server(ctx, z.DNSServiceID)
		if err != nil {
			return err
		}
		live, err := ds.ReverseZone(ctx, dnsnames.Site, z.Zone)
		if err != nil {
			return err
		}
		ours := cleanNS(ds.Nameservers)
		if live != nil {
			ours = unionNames(ours, apexNS(live))
		}
		block, _ := netip.ParsePrefix(z.Block)
		ips := blockIPs(block)
		resolvers, _ := s.Resolvers(ctx, z.DNSServiceID)
		d, err := delegationOf(ctx, z, ds, resolvers, ours, ips)
		if err != nil || d.ds {
			return zoneConflict("The parent delegation or DS records could not be cleared for deletion")
		}
		if d.pointsHere {
			return zoneConflict("The parent still delegates this block to this DNS server")
		}
		inv, incomplete := s.inventory(ctx, z, ips, ds)
		if len(incomplete) != 0 {
			return incompleteError(incomplete)
		}
		for _, ip := range ips {
			if here(z, ip, inv[ip.String()], ours) {
				return zoneConflict("The public DNS still uses this reverse zone")
			}
		}
		if live != nil {
			if err := s.edit(ctx, z, func(ctx context.Context, p dnsnames.PowerDNS) error {
				if err := s.verifyDelete(ctx, z, p, ips, inv); err != nil {
					return err
				}
				return p.Service.Delete(ctx, dnsnames.Site, z.Zone)
			}); err != nil {
				return err
			}
		}
		_, err = s.Service.Zones.DeleteOne(ctx, pgdoc.M{"_id": id})
		return err
	})
}

func (s *Zones) verifyDelete(ctx context.Context, z Zone, p dnsnames.PowerDNS, ips []netip.Addr, inv map[string]dnsnames.Reverse) error {
	sets, err := p.Records(ctx)
	if err != nil {
		return err
	}
	block, _ := netip.ParsePrefix(z.Block)
	inside := map[string]string{}
	for _, ip := range ips {
		inside[powerdns.NormalizeZone(powerdns.NameInZone(z.Zone, block, ip))] = ip.String()
	}
	for _, set := range sets {
		if set.Type != "PTR" {
			continue
		}
		key := inside[powerdns.NormalizeZone(set.Name)]
		var n Name
		if _, err := s.Names.Get(ctx, NameID(z.ServiceID, key), &n); err != nil {
			return err
		}
		if n.NetworkID != z.NetworkID {
			n = Name{}
		}
		for _, name := range ptrValues(set) {
			if !slices.Contains(inv[key].Pointers, name) && n.Published != name && !slices.Contains(n.Remove, name) {
				return zoneConflict("Copy the node PTR records to their new provider before deleting this zone")
			}
		}
	}
	return nil
}
