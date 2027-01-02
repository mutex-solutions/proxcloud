package reversedns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// requestLimit is how long the DNS has while a person waits for the answer. What is open then, the next pass does.
const requestLimit = 8 * time.Second

func New(db *pgdoc.DB) *Service {
	return &Service{Names: db.C("dns_ptr"), Networks: db.C("dns_reverse_network"), Zones: db.C("dns_reverse_zone"),
		Look: dnsnames.LookupReverse, Points: dnsnames.PointsAt}
}

// EnsureTables makes the tables: inside a transaction a missing one is an error.
func (s *Service) EnsureTables(ctx context.Context) error {
	return errors.Join(s.Names.Ensure(ctx), s.Networks.Ensure(ctx), s.Zones.Ensure(ctx),
		s.Names.EnsureIndex(ctx, "project", false, pgdoc.F("projectId")))
}

// NameID is the id of the row of an address.
func NameID(serviceID, ip string) string { return serviceID + "/" + ip }

// lockOf is the advisory lock on an address: of every change of the wish, and of a write to a zone.
func lockOf(id string) string { return "dns-ptr:" + id }

// HeldBy says whether a holds the address for which the row was written: the same project, and not after a release.
func (n *Name) HeldBy(a Address) bool {
	return n.ProjectID != "" && n.ProjectID == a.ProjectID && n.NetworkID == a.NetworkID && n.AllocatedAt.Equal(a.AllocatedAt)
}

// address is the allocation that the row was written for.
func (n *Name) address() Address {
	return Address{ServiceID: n.ServiceID, NetworkID: n.NetworkID, IP: n.IP, ProjectID: n.ProjectID, AllocatedAt: n.AllocatedAt}
}

// drop puts names on the list of what has to go.
func (n *Name) drop(names ...string) {
	for _, name := range names {
		if name != "" && !slices.Contains(n.Remove, name) {
			n.Remove, n.GoneAt = append(n.Remove, name), nil
		}
	}
}

// wish starts again with another name, "" for none.
func (n *Name) wish(name string) {
	if n.Pending != nil && n.Pending.Name != name && !n.Pending.SentAt.IsZero() {
		n.drop(n.Pending.Name) // it may have arrived
	}
	// Behind a name that has to go first, only what was there before that one may be replaced.
	if len(n.Remove) == 0 {
		n.Before = nil
	} else if n.Before == nil {
		n.Before = new("")
	}
	n.Name, n.Kept, n.Pending, n.State, n.Message = name, false, nil, Checking, ""
	n.ForwardSeenAt, n.ForwardOK, n.AskedAt, n.CheckedAt, n.CreatedAt = nil, nil, nil, nil, time.Now().UTC()
}

// clear ends the wish, and every name that stands for it has to go.
func (n *Name) clear() {
	n.drop(n.Published)
	n.drop(n.Observed...)
	n.wish("")
	n.Observed, n.State = nil, Removing
}

// release is clear for a holder that has the address no more.
func (n *Name) release() {
	n.clear()
	n.ProjectID = ""
}

// change is the one way to another wish. The lock is on the address, so that two first writes make one row; fn says whether it changed
// the row.
func (s *Service) change(ctx context.Context, id string, fn func(n *Name) bool) (*Name, error) {
	var n Name
	err := s.Names.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := s.Names.DB().LockXact(ctx, lockOf(id)); err != nil {
			return err
		}
		n = Name{}
		_, found, err := s.Names.FindOneForUpdate(ctx, pgdoc.M{"_id": id}, &n)
		if err != nil {
			return err
		}
		if !fn(&n) {
			return nil
		}
		n.ID = id
		n.Revision++
		if found {
			_, err = s.Names.Replace(ctx, id, &n)
		} else {
			n.Revision = time.Now().UnixMicro() // past every revision of a row that was here before: a pass may still be at that one
			_, err = s.Names.InsertOne(ctx, &n)
		}
		return err
	})
	if err != nil || n.ID == "" {
		return nil, err
	}
	return &n, nil
}

// changeHeld is change for the holder of an address, while he has it: a release waits until the change is stored, and the next pass finds it.
func (s *Service) changeHeld(ctx context.Context, a Address, fn func(n *Name) bool) (n *Name, err error) {
	id := NameID(a.ServiceID, a.IP)
	err = s.Names.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := s.Names.DB().LockXact(ctx, lockOf(id)); err != nil {
			return err
		}
		held, err := s.Held(ctx, a)
		if err != nil {
			return err
		}
		if !held {
			return ErrNotHeld
		}
		n, err = s.change(ctx, id, fn)
		return err
	})
	if err != nil {
		return nil, err
	}
	return n, nil
}

// take makes a the holder of the row. What stood there for the one before has to go.
func (n *Name) take(a Address) {
	if !n.HeldBy(a) {
		n.release()
	}
	n.ServiceID, n.NetworkID, n.IP, n.ProjectID, n.AllocatedAt = a.ServiceID, a.NetworkID, a.IP, a.ProjectID, a.AllocatedAt
}

// Set stores the name that the holder of an address wants, in the form of dnsnames.CleanHost, and goes as far with it as the DNS
// answers now. ErrNotHeld: a does not hold the address any more.
func (s *Service) Set(ctx context.Context, a Address, name string) (*Name, error) {
	n, err := s.changeHeld(ctx, a, func(n *Name) bool {
		if n.HeldBy(a) && n.Name == name {
			return false
		}
		n.take(a)
		n.wish(name)
		return true
	})
	return s.settled(ctx, n, err)
}

// Clear takes the name of an address out. It answers nil when nothing of it is left.
func (s *Service) Clear(ctx context.Context, a Address) (*Name, error) {
	n, _, err := s.ClearName(ctx, a)
	return n, err
}

// ClearName is Clear that also answers the name which it took out, "" when the holder wanted none.
func (s *Service) ClearName(ctx context.Context, a Address) (left *Name, was string, err error) {
	mine := false
	n, err := s.change(ctx, NameID(a.ServiceID, a.IP), func(n *Name) bool {
		if mine = n.HeldBy(a); !mine || n.Name == "" {
			return false
		}
		was = n.Name
		n.clear()
		return true
	})
	if err != nil || !mine { // the row is somebody else's, and the pass ends it
		return nil, "", err
	}
	left, err = s.settled(ctx, n, nil)
	return left, was, err
}

// settled is a stored change with what the DNS says to it. The change stands, whatever becomes of that.
func (s *Service) settled(ctx context.Context, n *Name, err error) (*Name, error) {
	if err != nil || n == nil {
		return nil, err
	}
	// A request that is given up must not leave a write without its answer.
	now, err := s.settle(context.WithoutCancel(ctx), n.ID, requestLimit)
	if err != nil {
		slog.Error("reverse name: store what the DNS said", "err", err)
		return n, nil
	}
	return now, nil
}

// Keep notes a name that the holder's address had before the portal served its zone. One that the holder set himself stays, and one
// that is being taken out does not come back.
func (s *Service) Keep(ctx context.Context, a Address, name string) error {
	_, err := s.changeHeld(ctx, a, func(n *Name) bool {
		if n.HeldBy(a) && n.Name != "" || slices.Contains(n.Remove, name) || !n.HeldBy(a) && (n.Published == name || slices.Contains(n.Observed, name)) {
			return false
		}
		n.take(a)
		n.wish(name)
		n.Kept, n.Published = true, name
		return true
	})
	return err
}

// Redate moves a matching name with a legacy allocation in the same transaction. The new revision keeps a pass
// that read the old date from treating the change as a release (endReleased).
func (s *Service) Redate(ctx context.Context, a Address, at time.Time) error {
	_, err := s.changeHeld(ctx, a, func(n *Name) bool {
		if !n.HeldBy(a) {
			return false
		}
		n.AllocatedAt = at
		return true
	})
	return err
}

// Release holds an address that is being released (Holds) while one of its names may stand in a zone of the portal, and says whether it
// does, or may still be answered out of one. Names that only the provider of the address can take out hold nothing. It runs in the
// transaction of the release, which has locked the allocation: no write for the old holder can begin then (write), and one that has begun
// is in Pending. The row of the name is locked as well, so finish comes before the hold, and there is none, or after it. With the hold the
// row gets another revision: a pass that read it before, when nothing was held, can neither save nor finish. No DNS server is asked.
func (s *Service) Release(ctx context.Context, a Address) (held bool, err error) {
	var n Name
	if _, found, err := s.Names.FindOneForUpdate(ctx, pgdoc.M{"_id": NameID(a.ServiceID, a.IP)}, &n); err != nil || !found {
		return false, err
	}
	was := n
	n.release()
	if len(n.Remove) > 0 && s.Holds != nil {
		ip, err := netip.ParseAddr(a.IP)
		if err != nil {
			return false, err
		}
		zone, err := s.zoneOf(ctx, &n, ip)
		held = err != nil || zone != nil || n.leaving()
	}
	// Retire even a manual SET before returning the address to the pool.
	// A copied request must not be markable for the previous holder.
	if !was.HeldBy(a) {
		if !held {
			return false, nil
		}
		n = was
	}
	n.Revision++
	if _, err := s.Names.Replace(ctx, n.ID, &n); err != nil || !held {
		return false, err
	}
	return true, s.Holds.Hold(ctx, a)
}

// leaving says whether DNS servers may still answer with names that have left the portal's zone.
func (n *Name) leaving() bool {
	return n.GoneAt != nil && time.Since(*n.GoneAt) < time.Duration(cmp.Or(n.TTL, unknownTTL))*time.Second
}

// zoneOf is the portal's zone for the address of a row, nil when there is none.
func (s *Service) zoneOf(ctx context.Context, n *Name, ip netip.Addr) (*Zone, error) {
	if s.Writer == nil {
		return nil, nil
	}
	z, err := s.Writer.Zone(ctx, n.ServiceID, ip)
	if err != nil || z == nil || z.ServiceID != n.ServiceID || z.NetworkID != n.NetworkID {
		return nil, err
	}
	return z, nil
}

// EndProject takes a deleted project out of the rows. The names that stand for it are taken out of the DNS afterwards.
func (s *Service) EndProject(ctx context.Context, projectID string) error {
	var rows []Name
	if err := s.Names.Find(ctx, pgdoc.M{"projectId": projectID}, &rows); err != nil {
		return err
	}
	var failed error
	for _, row := range rows {
		_, err := s.change(ctx, row.ID, func(n *Name) bool {
			if n.ProjectID != projectID {
				return false
			}
			n.release()
			return true
		})
		failed = errors.Join(failed, err)
	}
	return failed
}

// Network is the switch of a public network.
func (s *Service) Network(ctx context.Context, serviceID, networkID string) (Network, error) {
	id := serviceID + "/" + networkID
	n := Network{ID: id, ServiceID: serviceID, NetworkID: networkID}
	_, err := s.Networks.Get(ctx, id, &n)
	return n, err
}

// ProviderInUse says what needs a PowerDNS provider, "" for nothing.
func (s *Service) ProviderInUse(ctx context.Context, dnsServiceID string) (string, error) {
	of := pgdoc.M{"dnsServiceId": dnsServiceID}
	var z Zone
	if found, err := s.Zones.FindOne(ctx, of, &z); err != nil {
		return "", err
	} else if found {
		return "the reverse zone " + z.Zone, nil
	}
	var n Network
	if found, err := s.Networks.FindOne(ctx, of, &n); err != nil || !found {
		return "", err
	}
	return "the reverse names of the public network " + n.ID, nil
}

type zoneReadsKey struct{}

// ReadZonesOnce lets a request that only lists read the zones of each provider once, however many addresses it has.
func ReadZonesOnce(ctx context.Context) context.Context {
	return context.WithValue(ctx, zoneReadsKey{}, map[string][]Zone{})
}

// AddressZone is the zone whose block holds the address of a provider, nil when there is none.
func (s *Service) AddressZone(ctx context.Context, serviceID string, ip netip.Addr) (*Zone, error) {
	read, _ := ctx.Value(zoneReadsKey{}).(map[string][]Zone)
	rows, ok := read[serviceID]
	if !ok {
		if err := s.Zones.Find(ctx, pgdoc.M{"serviceId": serviceID}, &rows); err != nil {
			return nil, err
		}
		if read != nil {
			read[serviceID] = rows
		}
	}
	var of *Zone
	for i := range rows {
		block, err := netip.ParsePrefix(rows[i].Block)
		if err != nil {
			return nil, fmt.Errorf("the block of the reverse zone %s: %w", rows[i].ID, err)
		}
		if !block.Contains(ip) {
			continue
		}
		if of != nil {
			return nil, ErrAmbiguous
		}
		of = &rows[i]
	}
	return of, nil
}
