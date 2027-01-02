package reversedns

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	rowsPerPass = 200
	rowsAtOnce  = 16
	rowLimit    = 20 * time.Second // what one row may take of the DNS in a pass
	// unknownTTL is how long an old name may still be answered when its record was gone before anybody read its TTL.
	unknownTTL = 24 * 60 * 60
)

// What a customer reads. The text of a DNS server never gets here.
const (
	msgUnclear = "No clear answer from the DNS"
	msgServer  = "The DNS server is unavailable"
	msgOther   = "Another name stands at this address in its reverse zone. Ask your operator"
	msgOld     = "The name from before is on its way out of the DNS. The new one is set after that"
	msgHeld    = "The name is gone. The address could not be given back yet"
)

var (
	// errMoved: the row was changed or another pass is at it, so this one stops.
	errMoved = errors.New("the row was changed meanwhile")
	// errServer is a write of which nobody knows whether it arrived. Pending has it.
	errServer = errors.New("the DNS server did not answer")
)

// Pass ends the names of addresses that were released, and goes on with every row that is due. Without rows it asks nothing.
func (s *Service) Pass(ctx context.Context) {
	var rows []Name
	if err := s.Names.Find(ctx, pgdoc.M{}, &rows); err != nil {
		slog.Error("reverse names: read the rows", "err", err)
		return
	}
	if len(rows) > 0 {
		s.endReleased(ctx, rows)
		now := time.Now()
		rows = slices.DeleteFunc(rows, func(n Name) bool { return !n.due(now) })
		slices.SortStableFunc(rows, func(a, b Name) int { return at(a.CheckedAt).Compare(at(b.CheckedAt)) })
		var wg sync.WaitGroup
		free := make(chan struct{}, rowsAtOnce)
		for _, n := range rows[:min(len(rows), rowsPerPass)] {
			if ctx.Err() != nil {
				break
			}
			free <- struct{}{}
			wg.Go(func() {
				defer func() { <-free }()
				if _, err := s.settle(ctx, n.ID, rowLimit); err != nil {
					slog.Error("reverse names: store what the DNS said", "err", err)
				}
			})
		}
		wg.Wait()
	}
	if s.Writer != nil {
		s.Writer.Pass(ctx)
	}
}

func at(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// due: every minute on the first day of a wish and while a DNS server is away, then every ten minutes. A name that is there, every hour.
func (n *Name) due(now time.Time) bool {
	every := 10 * time.Minute
	switch {
	case n.State == Active && n.Pending == nil && len(n.Remove) == 0:
		every = time.Hour
	case n.State == Failed || n.Pending != nil || now.Sub(n.CreatedAt) < 24*time.Hour:
		every = time.Minute
	}
	return now.Sub(at(n.CheckedAt)) >= every-30*time.Second // the run of a minute ago saved later than it began
}

// endReleased ends each row whose holder has the address no more. rows were read before the addresses: a wish stored after that has
// another revision, and is left alone.
func (s *Service) endReleased(ctx context.Context, rows []Name) {
	if !slices.ContainsFunc(rows, func(n Name) bool { return n.ProjectID != "" }) {
		return
	}
	held, err := s.Addresses(ctx)
	if err != nil { // says nothing about any address
		slog.Error("reverse names: read the public addresses", "err", err)
		return
	}
	by := map[string][]Address{}
	for _, a := range held {
		id := NameID(a.ServiceID, a.IP)
		by[id] = append(by[id], a)
	}
	for i := range rows {
		read := rows[i]
		if read.ProjectID == "" || slices.ContainsFunc(by[read.ID], read.HeldBy) {
			continue
		}
		now, err := s.change(ctx, read.ID, func(n *Name) bool {
			if n.Revision != read.Revision {
				return false
			}
			n.release()
			return true
		})
		if err != nil {
			slog.Error("reverse names: end the name of a released address", "err", err)
		} else if now != nil {
			rows[i] = *now
		}
	}
}

// settle brings one row as far as the DNS answers now, and answers it as it is then: nil when nothing of it is left. An error is one of
// the database.
func (s *Service) settle(ctx context.Context, id string, limit time.Duration) (*Name, error) {
	var n Name
	if found, err := s.Names.Get(ctx, id, &n); err != nil || !found {
		return nil, err
	}
	n.removal = n.onlyRemoves()
	gone, err := s.work(ctx, &n, limit)
	if errors.Is(err, errMoved) {
		n = Name{}
		found, err := s.Names.Get(ctx, id, &n)
		if err != nil || !found {
			return nil, err
		}
		return &n, nil
	}
	if gone || err != nil {
		return nil, err
	}
	return &n, nil
}

func (s *Service) work(ctx context.Context, n *Name, limit time.Duration) (gone bool, err error) {
	if n.Name == "" && len(n.Remove) == 0 {
		return s.finish(ctx, n, nil)
	}
	ip, err := netip.ParseAddr(n.IP)
	if err != nil {
		return false, err
	}
	network, err := s.Network(ctx, n.ServiceID, n.NetworkID)
	if err != nil {
		return false, err
	}
	ask, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	failed := false // the DNS server with our zone
	zone, err := s.zoneOf(ask, n, ip)
	if err != nil {
		logFailure(err)
		failed = true
	}
	resolvers, noResolver := s.Resolvers(ask, network.DNSServiceID)

	// What has to go comes first: it waits neither for the new name nor for the answers about that.
	stuck := false // one of them stands in our zone beside names that are not ours
	// The wanted name was sent after its old record was gone, and the answer got lost: what stands there now is the new record, and the
	// write below looks for it. The name stays on the list until that has its answer.
	sent := n.Pending != nil && n.Pending.Name == n.Name && !n.Pending.SentAt.IsZero() && slices.Equal(n.Remove, []string{n.Name})
	if len(n.Remove) > 0 && zone != nil && !sent {
		for _, name := range slices.Clone(n.Remove) {
			err := s.write(ctx, ask, n, zone, ip, "", name)
			if errors.Is(err, errServer) {
				failed = true
				break
			}
			if errors.Is(err, ErrOther) {
				stuck = true
				continue
			}
			if err != nil {
				return false, err
			}
		}
		if stuck || failed {
			n.GoneAt = nil
		} else if n.GoneAt == nil {
			now := time.Now().UTC()
			n.GoneAt = &now
		}
	}

	var seen dnsnames.Reverse
	clear := false
	if noResolver == nil {
		if seen, err = s.Look(ask, resolvers, ip); err == nil && seen.Confirmed {
			clear = true
			n.saw(seen)
			if n.Before == nil {
				n.Before = new("")
				if len(n.Listed) == 1 {
					*n.Before = n.Listed[0]
				}
			}
		} else if seen.Zone != "" { // the resolvers differ in the pointers alone
			n.stands(seen)
		}
	}
	// Out of our zone a name can come back for as long as a write without an answer is under way, and out of the caches of others for its
	// TTL: until both are over it stays on the list, and every pass takes it out again. That the zone is removed ends no such wait. Of an
	// address that is held since before that, the wait begins when the public DNS has the names no more: who answers for them now is not known.
	held := false
	if zone == nil && len(n.Remove) > 0 && s.Holds != nil {
		if held, err = s.Holds.Holding(ctx, n.address()); err != nil {
			return false, err
		}
	}
	if held && clear && !failed {
		if slices.ContainsFunc(n.Remove, func(name string) bool { return slices.Contains(n.Listed, name) }) {
			n.GoneAt = nil
		} else if n.GoneAt == nil {
			now := time.Now().UTC()
			n.GoneAt = &now
		}
	}
	over := !n.leaving() && (n.GoneAt != nil || zone == nil && !held)
	remove := slices.Clone(n.Remove)
	if len(n.Remove) > 0 && !failed && !stuck && clear && over {
		n.Remove = slices.DeleteFunc(n.Remove, func(name string) bool { return !slices.Contains(n.Listed, name) })
		if zone == nil && !slices.Contains(n.Listed, n.Published) {
			n.Published = ""
		}
	}

	// The name has to point at the address once before anything is written or asked.
	ready, unclear := n.Kept || n.ForwardSeenAt != nil, false
	if n.Name != "" {
		points, err := false, noResolver
		if err == nil {
			points, err = s.Points(ask, resolvers, n.Name, ip)
		}
		switch {
		case err != nil:
			unclear = true
		case points && !ready:
			now := time.Now().UTC()
			n.ForwardSeenAt, n.ForwardOK, ready = &now, &points, true
		case ready:
			n.ForwardOK = &points
		}
		if ready {
			// Wanted again. Until an answer says whether it is there, it is known only as one that has to go. In our zone it is that until it is
			// written again (write).
			if zone == nil && !failed && clear {
				n.Remove = slices.DeleteFunc(n.Remove, func(r string) bool { return r == n.Name })
			}
			if clear && slices.Contains(n.Listed, n.Name) && !slices.Contains(n.Observed, n.Name) {
				n.Observed = append(n.Observed, n.Name)
			}
		}
	}

	shown := clear && (n.Kept && slices.Contains(n.Listed, n.Name) || slices.Equal(n.Listed, []string{n.Name}))
	// For the names before it. That it was taken out itself is no reason to wait.
	waits := zone != nil && !n.Kept && (stuck || slices.ContainsFunc(n.Remove, func(r string) bool { return r != n.Name }))
	other := waits && stuck
	if n.Name != "" && ready && !n.Kept && zone != nil && !failed && !waits && (n.Published != n.Name || n.Pending != nil || !shown) {
		// A write without an answer, or one that was refused, is tried again for what it was allowed to replace and for nothing that came
		// since. The first write may replace what the portal wrote, or else the one name from before the wish.
		from, again := n.Published, n.Pending != nil && n.Pending.Name == n.Name
		if again {
			from = n.Pending.From
		} else if from == "" && n.Before != nil {
			from = *n.Before
		}
		err := s.write(ctx, ask, n, zone, ip, n.Name, from)
		switch {
		case errors.Is(err, errServer):
			failed = true
		case errors.Is(err, ErrOther):
			other = true
			if !again && n.Published == "" && n.Before == nil { // nobody has seen yet what was there before the wish
				n.Pending = nil
			}
		case err != nil:
			return false, err
		}
	}

	n.Message = ""
	switch {
	case n.Name == "":
		n.State = Removing
		if failed {
			n.Message = msgServer
		} else if stuck {
			n.Message = msgOther
		} else if !clear {
			n.Message = msgUnclear
		}
	case !ready && !unclear:
		n.State = WaitingForward
	case !ready:
		n.Message = msgUnclear
	case failed:
		n.State, n.Message = Failed, msgServer
	case other:
		n.State, n.Message = Failed, msgOther
	case waits:
		n.State, n.Message = Checking, msgOld
	case !clear:
		n.Message = msgUnclear
		switch {
		case n.State == Active:
		// A live zone says nothing about one address that the resolvers find at the provider: its alias may have moved back.
		case zone != nil && (seen.Zone == "" && zone.State == Live || s.Writer.Here(zone, ip, seen)):
			n.State = Written // the zone has the name, and the address provider has nothing to do
		case seen.Zone != "":
			n.State = Asked
		case n.State == WaitingForward || n.State == Failed:
			n.State = Checking
		}
	case shown:
		n.State = Active
		if zone == nil {
			n.Published, n.Before = n.Name, new("")
		}
	case zone != nil && s.Writer.Here(zone, ip, seen):
		n.State = Written
	default:
		n.State = Asked
	}
	if n.Name == "" && len(n.Remove) == 0 {
		return s.finish(ctx, n, remove)
	}
	return false, s.save(ctx, n)
}

// saw notes a definite public answer.
func (n *Name) saw(r dnsnames.Reverse) {
	n.Listed = nil
	for _, p := range r.Pointers {
		n.Listed = append(n.Listed, strings.TrimSuffix(strings.ToLower(p), "."))
	}
	n.ObservedAt = new(time.Now().UTC())
	n.stands(r)
	n.Observed = slices.DeleteFunc(n.Observed, func(name string) bool { return !slices.Contains(n.Listed, name) })
}

// stands notes where the records are, which says who has to change them.
func (n *Name) stands(r dnsnames.Reverse) {
	n.At, n.Zone, n.Contact, n.NameServers = r.Name, r.Zone, r.Contact, r.NameServers
}

// write changes the zone. The intent is stored right before that, so that a lost answer leaves a trace. From then until the answer is
// stored the address is locked: a change of the wish comes before that, and stops the write, or after it.
func (s *Service) write(ctx, ask context.Context, n *Name, z *Zone, ip netip.Addr, name, from string) error {
	was := n.Pending
	var unlock func()
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	ttl, err := s.Writer.Set(ask, z, ip, name, from, func(ctx context.Context, ttl int) (ok bool, err error) {
		if unlock, ok, err = s.Names.DB().TryAdvisoryLock(ctx, lockOf(n.ID)); err != nil || !ok {
			return false, err
		}
		// A release waits for the end of this transaction, and finds Pending then (Release).
		err = s.Names.DB().WithTx(ctx, func(ctx context.Context) error {
			if name != "" {
				if held, err := s.Held(ctx, n.address()); err != nil {
					return err
				} else if !held {
					return errMoved
				}
			}
			n.Pending = &Pending{Name: name, From: from, Revision: n.Revision, SentAt: time.Now().UTC()}
			if name == "" && ttl > 0 { // from stands there alone, so nothing else that the row knows of does
				n.Published, n.Before = "", new("")
			} else if name != "" {
				if ttl == 0 && n.TTL == 0 && (n.Published != "" || len(n.Observed) > 0) {
					ttl = unknownTTL // a name was there, and is gone
				}
				ttl = max(ttl, TTL) // that of the new record: its answer may get lost
			}
			if ttl > 0 { // once the record is gone, nobody can ask for its TTL
				n.TTL, n.GoneAt = max(n.TTL, ttl), nil
			}
			return s.save(ctx, n)
		})
		if errors.Is(err, errMoved) {
			return false, nil
		}
		return err == nil, err
	})
	switch {
	case errors.Is(err, ErrChanged):
		return errMoved
	case errors.Is(err, ErrOther) && name == "":
		n.Pending = nil
		return ErrOther
	case errors.Is(err, ErrOther):
		n.Pending = &Pending{Name: name, From: from, Revision: n.Revision}
		if was != nil && was.Name == name {
			n.Pending.SentAt = was.SentAt // that may still arrive
		}
		return ErrOther
	case err != nil:
		logFailure(err)
		return errServer
	}
	n.Pending, n.TTL = nil, max(n.TTL, ttl)
	if name != "" {
		n.Published, n.Before = name, new("")
		n.Remove = slices.DeleteFunc(n.Remove, func(r string) bool { return r == name })
	} else { // proves that from is gone, and says nothing of another name
		if n.Published == from {
			n.Published = ""
		}
		if n.Before != nil && *n.Before == from {
			n.Before = new("")
		}
	}
	return s.save(ctx, n)
}

// logFailure names the call that failed and nothing that the server said.
func logFailure(err error) {
	f, _ := errors.AsType[powerdns.Failure](err)
	slog.Warn("reverse names: the DNS server failed", "op", f.Op, "providerId", f.ProviderID, "status", f.Status)
}

// asRead finds the row only as n was read or saved last.
func (n *Name) asRead() pgdoc.M {
	filter := pgdoc.M{"_id": n.ID, "revision": n.Revision, "checkedAt": nil}
	if n.CheckedAt != nil {
		filter["checkedAt"] = *n.CheckedAt
	}
	return filter
}

// onlyRemoves says whether the provider is asked to take names out, and not to set the wanted one yet.
func (n *Name) onlyRemoves() bool { return n.State != Asked && len(n.Remove) > 0 }

// save stores what a pass found out, unless the wish was changed or another pass saved meanwhile. AskedAt of a removal alone says nothing
// of the wish: when the removal is done or the wish is asked for too, it goes, and another revision keeps a text copied before that from
// marking the wish. Every other save leaves AskedAt alone, which may have been set since the row was read.
func (s *Service) save(ctx context.Context, n *Name) error {
	now := time.Now().UTC().Truncate(time.Microsecond) // PostgreSQL compares no finer
	if !now.After(at(n.CheckedAt)) {
		now = n.CheckedAt.Add(time.Microsecond)
	}
	set := pgdoc.M{"remove": n.Remove, "published": n.Published, "observed": n.Observed,
		"listed": n.Listed, "observedAt": n.ObservedAt, "before": n.Before, "pending": n.Pending, "state": n.State, "message": n.Message,
		"forwardSeenAt": n.ForwardSeenAt, "forwardOk": n.ForwardOK, "at": n.At, "zone": n.Zone, "contact": n.Contact,
		"nameServers": n.NameServers, "goneAt": n.GoneAt, "ttl": n.TTL, "checkedAt": now}
	ended := n.removal && !n.onlyRemoves()
	if ended {
		set["revision"], set["askedAt"] = n.Revision+1, nil
	}
	saved, err := s.Names.SetFieldsOne(ctx, n.asRead(), set, nil)
	if err != nil {
		return err
	}
	if !saved {
		return errMoved
	}
	if ended {
		n.Revision, n.AskedAt = n.Revision+1, nil
	}
	n.CheckedAt, n.removal = &now, n.onlyRemoves()
	return nil
}

// finish removes the row and gives the address back, both or neither: nothing stands for it any more. removed are the names that were just
// found gone. When the address cannot be given back they stay on the list, and the next pass looks for them again.
func (s *Service) finish(ctx context.Context, n *Name, removed []string) (gone bool, err error) {
	var held error
	err = s.Names.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := s.Names.DB().LockXact(ctx, lockOf(n.ID)); err != nil {
			return err
		}
		if gone, err := s.Names.DeleteOne(ctx, n.asRead()); err != nil {
			return err
		} else if !gone {
			return errMoved
		}
		if s.Holds != nil {
			held = s.Holds.Lift(ctx, n.address())
		}
		return held
	})
	if held != nil {
		slog.Error("reverse names: give a held address back", "err", held)
		n.Remove, n.State, n.Message = removed, Removing, msgHeld
		return false, s.save(ctx, n)
	}
	return err == nil, err
}
