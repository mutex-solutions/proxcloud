// Package peering keeps the connections between two private networks: who asked, what the other side accepted, and how
// far the rules are. It writes no rule itself. An ACTIVE row whose networks are still what was agreed is a grant, and
// pve.Service.Peers turns a grant into a firewall rule.
package peering

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A peering that ended has no row.
const (
	Pending  = "PENDING"
	Active   = "ACTIVE"
	Removing = "REMOVING"
)

// Problems of an ACTIVE peering.
const (
	TunnelDown  = "tunnel_down"
	Unconfirmed = "unconfirmed"
)

const (
	maxLive = 10 // live peerings of one network
	MaxOpen = 20 // outstanding requests from one network, or incoming requests shown at once
	// requestTTL is how long a request waits for an answer.
	requestTTL = 7 * 24 * time.Hour
	// FinishAfter leaves the nodes time to end connections that were open when the rules went.
	FinishAfter = 3 * time.Minute
)

var (
	ErrNotFound  = errors.New("peering: not found")
	ErrState     = errors.New("peering: not possible in this state")
	ErrExpired   = errors.New("peering: the request has expired")
	ErrChanged   = errors.New("peering: a network changed after the request")
	ErrLimit     = errors.New("peering: the network has too many live peerings")
	ErrOpenLimit = errors.New("peering: the network has too many open requests")
)

// Side is one end. NetworkID is the ID of the network's row, VNet its name in Proxmox.
type Side struct {
	ProjectID string   `json:"projectId"`
	ServiceID string   `json:"serviceId,omitempty"`
	NetworkID string   `json:"networkId"`
	VNet      string   `json:"vnet,omitempty"`
	CIDRs     []string `json:"cidrs,omitempty"` // sorted
}

func (s Side) sorted() Side {
	s.CIDRs = slices.Sorted(slices.Values(s.CIDRs))
	return s
}

func (s Side) equal(o Side) bool {
	return s.ProjectID == o.ProjectID && s.ServiceID == o.ServiceID && s.NetworkID == o.NetworkID && s.VNet == o.VNet && slices.Equal(s.CIDRs, o.CIDRs)
}

func (s Side) complete() bool {
	return s.ProjectID != "" && s.ServiceID != "" && s.NetworkID != "" && s.VNet != "" && len(s.CIDRs) > 0
}

// Peering is one row. Until it is accepted, Accepter holds only the two IDs as the requester typed them.
type Peering struct {
	ID            string     `json:"id"`
	PairKey       string     `json:"pairKey"` // "<smaller networkId>|<larger networkId>"
	Requester     Side       `json:"requester"`
	Accepter      Side       `json:"accepter"`
	State         string     `json:"state"`
	CreatedBy     string     `json:"createdBy,omitempty"`
	AcceptedBy    string     `json:"acceptedBy,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	AcceptedAt    *time.Time `json:"acceptedAt,omitempty"`
	AppliedAt     *time.Time `json:"appliedAt,omitempty"`
	RemovingSince *time.Time `json:"removingSince,omitempty"`
	WithdrawnAt   *time.Time `json:"withdrawnAt,omitempty"`
	Problem       string     `json:"problem,omitempty"`
	LastError     string     `json:"lastError,omitempty"` // for the log and the operator, never in a customer's answer
}

func pairKey(a, b string) string { return min(a, b) + "|" + max(a, b) }

// Repo is the table networkPeering.
type Repo struct {
	db    *pgdoc.DB
	rows  *pgdoc.Store
	cloud *cloud.Repo
}

func NewRepo(db *pgdoc.DB) *Repo {
	return &Repo{db: db, rows: db.C("networkPeering"), cloud: cloud.NewRepo(db)}
}

func (r *Repo) Ensure(ctx context.Context) error {
	if err := r.rows.Ensure(ctx); err != nil {
		return err
	}
	return errors.Join(
		r.rows.EnsureIndex(ctx, "pair", true, pgdoc.F("pairKey")),
		r.rows.EnsureIndex(ctx, "requester", false, pgdoc.F("requester.projectId")),
		r.rows.EnsureIndex(ctx, "accepter", false, pgdoc.F("accepter.projectId")))
}

func (r *Repo) Get(ctx context.Context, id string) (Peering, error) {
	var p Peering
	ok, err := r.rows.Get(ctx, id, &p)
	if err == nil && !ok {
		err = ErrNotFound
	}
	return p, err
}

// now is the database's clock: all replicas judge an expiry by the same one.
func (r *Repo) now(ctx context.Context) (at time.Time, err error) {
	tx, err := r.db.Tx(ctx)
	if err == nil {
		err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&at)
	}
	return at.UTC(), err
}

// locked runs fn on the locked row, with the time read after the lock was had.
func (r *Repo) locked(ctx context.Context, id string, fn func(ctx context.Context, p *Peering, now time.Time) error) error {
	return r.db.WithTx(ctx, func(ctx context.Context) error {
		var p Peering
		ok, err := r.rows.GetForUpdate(ctx, id, &p)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		now, err := r.now(ctx)
		if err != nil {
			return err
		}
		return fn(ctx, &p, now)
	})
}

// keeps reports whether the row stands when p asks for its pair: Request replaces only a pending row that the requester
// may refresh or correct. p.Requester is sorted.
func (old Peering) keeps(p Peering, now time.Time) bool {
	same := old.Requester.equal(p.Requester) && old.Accepter.ProjectID == p.Accepter.ProjectID && now.Before(old.ExpiresAt)
	sameRequester := old.Requester.NetworkID == p.Requester.NetworkID && old.Requester.ProjectID == p.Requester.ProjectID
	misaddressed := old.Accepter.NetworkID == p.Requester.NetworkID && old.Accepter.ProjectID != p.Requester.ProjectID
	return old.State != Pending || same || (!sameRequester && !misaddressed)
}

// Standing answers what Request would without writing: the row that stays, or the limit that refuses a new one. It takes
// no lock, so found false is no promise.
func (r *Repo) Standing(ctx context.Context, p Peering) (row Peering, found bool, err error) {
	p.Requester = p.Requester.sorted()
	p.PairKey = pairKey(p.Requester.NetworkID, p.Accepter.NetworkID)
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		if found, err = r.rows.FindOne(ctx, pgdoc.M{"pairKey": p.PairKey}, &row); err != nil {
			return err
		}
		now, err := r.now(ctx)
		if err != nil {
			return err
		}
		if found = found && row.keeps(p, now); found {
			return nil
		}
		return r.checkRequestLimits(ctx, p, now)
	})
	if err != nil || !found {
		return Peering{}, false, err
	}
	return row, true, nil
}

// checkRequestLimits leaves out the pair's own row, which a new request replaces.
func (r *Repo) checkRequestLimits(ctx context.Context, p Peering, now time.Time) error {
	// A blind request must not depend on the other network, including its limits.
	if err := r.CheckLiveLimit(ctx, p.Requester.NetworkID); err != nil {
		return err
	}
	open, err := r.rows.Count(ctx, pgdoc.M{"state": Pending, "requester.networkId": p.Requester.NetworkID, "expiresAt": pgdoc.M{"$gt": now}, "pairKey": pgdoc.M{"$ne": p.PairKey}})
	if err == nil && open >= MaxOpen {
		return ErrOpenLimit
	}
	return err
}

// Request stores what the requester asks for. The requester is complete, the accepter has the project and network ID as
// typed. A pair has one row: the one that is there comes back with created false, also when the other side asked first.
// The requester can refresh or correct its own pending request. A pending request addressed to the requester's
// network under the wrong project cannot be accepted and must not block a request in the other direction.
func (r *Repo) Request(ctx context.Context, p Peering) (row Peering, created bool, err error) {
	p.Requester = p.Requester.sorted()
	if !p.Requester.complete() || p.Accepter.ProjectID == "" || p.Accepter.NetworkID == "" || p.Requester.NetworkID == p.Accepter.NetworkID {
		return Peering{}, false, errors.New("peering: a request needs two different networks and the requester's ranges")
	}
	p.PairKey = pairKey(p.Requester.NetworkID, p.Accepter.NetworkID)
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		// Serialize the limit checks with other requests from this network and with activation.
		if err := r.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		var old Peering
		id, found, err := r.rows.FindOneForUpdate(ctx, pgdoc.M{"pairKey": p.PairKey}, &old)
		if err != nil {
			return err
		}
		now, err := r.now(ctx)
		if err != nil {
			return err
		}
		if found {
			if old.keeps(p, now) {
				row = old
				return nil
			}
			if _, err := r.rows.DeleteByID(ctx, id); err != nil {
				return err
			}
		}
		if err := r.checkRequestLimits(ctx, p, now); err != nil {
			return err
		}
		row = Peering{ID: pgdoc.NewID(), PairKey: p.PairKey, Requester: p.Requester, State: Pending, CreatedBy: p.CreatedBy,
			Accepter:  Side{ProjectID: p.Accepter.ProjectID, NetworkID: p.Accepter.NetworkID},
			CreatedAt: now, ExpiresAt: now.Add(requestTTL)}
		created = true
		_, err = r.rows.InsertOne(ctx, &row)
		return err
	})
	if err != nil {
		return Peering{}, false, err
	}
	return row, created, nil
}

// Activate accepts a request for exactly these two sides. allowed runs first, under the lock that every change of a
// Proxmox provider takes: it locks the projects and compares them and the settings with what the caller checked.
func (r *Repo) Activate(ctx context.Context, id string, requester, accepter Side, by string, allowed func(ctx context.Context) error) (out Peering, err error) {
	requester, accepter = requester.sorted(), accepter.sorted()
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		if err := allowed(ctx); err != nil {
			return err
		}
		return r.locked(ctx, id, func(ctx context.Context, p *Peering, now time.Time) error {
			switch {
			case p.State != Pending:
				return ErrState
			case !now.Before(p.ExpiresAt):
				return ErrExpired
			case !p.Requester.equal(requester), !accepter.complete(), p.Accepter.ProjectID != accepter.ProjectID, p.Accepter.NetworkID != accepter.NetworkID:
				return ErrChanged
			}
			if err := r.CheckLiveLimit(ctx, requester.NetworkID, accepter.NetworkID); err != nil {
				return err
			}
			p.State, p.Accepter, p.AcceptedBy, p.AcceptedAt = Active, accepter, by, &now
			out = *p
			_, err := r.rows.Replace(ctx, id, p)
			return err
		})
	})
	if err != nil {
		return Peering{}, err
	}
	return out, nil
}

// CheckLiveLimit refuses when one of the networks has no room for another live peering. Activate checks it again.
func (r *Repo) CheckLiveLimit(ctx context.Context, networkIDs ...string) error {
	for _, id := range networkIDs {
		n, err := r.rows.Count(ctx, live("", id))
		if err != nil {
			return err
		}
		if n >= maxLive {
			return ErrLimit
		}
	}
	return nil
}

// Reject must not turn into an end if another caller just accepted the request.
func (r *Repo) Reject(ctx context.Context, id string) error {
	return r.locked(ctx, id, func(ctx context.Context, p *Peering, _ time.Time) error {
		if p.State != Pending {
			return ErrState
		}
		_, err := r.rows.DeleteByID(ctx, id)
		return err
	})
}

// End deletes a request that waits and answers it, and starts the removal of a live peering. Repeated, a removal
// answers the same.
func (r *Repo) End(ctx context.Context, id string) (out Peering, err error) {
	err = r.locked(ctx, id, func(ctx context.Context, p *Peering, now time.Time) error {
		var err error
		switch p.State {
		case Pending:
			_, err = r.rows.DeleteByID(ctx, id)
		case Active:
			p.State, p.RemovingSince, p.Problem, p.LastError = Removing, &now, "", ""
			_, err = r.rows.Replace(ctx, id, p)
		}
		out = *p
		return err
	})
	return out, err
}

// EndAll starts the removal of every live peering of a location, or of only those with another location. The caller
// holds externalservice.PVEProvidersLock in its transaction, so none is accepted meanwhile.
func (r *Repo) EndAll(ctx context.Context, serviceID string, betweenLocations bool) (n int, err error) {
	req, acc := pgdoc.M{"requester.serviceId": serviceID}, pgdoc.M{"accepter.serviceId": serviceID}
	if betweenLocations {
		req["accepter.serviceId"], acc["requester.serviceId"] = pgdoc.M{"$ne": serviceID}, pgdoc.M{"$ne": serviceID}
	}
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		now, err := r.now(ctx)
		if err != nil {
			return err
		}
		ended, err := r.rows.SetFields(ctx, pgdoc.M{"state": Active, "$or": []pgdoc.M{req, acc}},
			pgdoc.M{"state": Removing, "removingSince": now}, []string{"problem", "lastError"})
		n = int(ended)
		return err
	})
	return n, err
}

// Applied notes that the rules were read as written at every location. Only the first time counts.
func (r *Repo) Applied(ctx context.Context, id string) error {
	return r.stamp(ctx, id, Active, func(p *Peering) **time.Time { return &p.AppliedAt })
}

// Withdrawn notes that the rules were read as gone at every location. From then on the ranges are free again. Only the
// first time counts.
func (r *Repo) Withdrawn(ctx context.Context, id string) error {
	return r.stamp(ctx, id, Removing, func(p *Peering) **time.Time { return &p.WithdrawnAt })
}

func (r *Repo) stamp(ctx context.Context, id, state string, field func(*Peering) **time.Time) error {
	return r.locked(ctx, id, func(ctx context.Context, p *Peering, now time.Time) error {
		at := field(p)
		if p.State != state {
			return ErrState
		}
		if *at != nil {
			return nil
		}
		*at = &now
		_, err := r.rows.Replace(ctx, id, p)
		return err
	})
}

// ExpirePending deletes only a request that still waits and is expired on the database clock.
func (r *Repo) ExpirePending(ctx context.Context, id string) error {
	err := r.locked(ctx, id, func(ctx context.Context, p *Peering, now time.Time) error {
		if p.State != Pending || now.Before(p.ExpiresAt) {
			return nil
		}
		_, err := r.rows.DeleteByID(ctx, id)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// DropPendingProject removes requests from or to a deleted project without touching any live rule's row.
func (r *Repo) DropPendingProject(ctx context.Context, projectID string) error {
	filter := eitherSide(pgdoc.M{"projectId": projectID})
	filter["state"] = Pending
	_, err := r.rows.DeleteMany(ctx, filter)
	return err
}

// SweepTime lets marker removal and row removal use the same database clock.
func (r *Repo) SweepTime(ctx context.Context) (now time.Time, err error) {
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		now, err = r.now(ctx)
		return err
	})
	return now, err
}

// Finish deletes the row, three minutes after Withdrawn at the earliest. A row that is gone is finished.
func (r *Repo) Finish(ctx context.Context, id string) error {
	err := r.locked(ctx, id, func(ctx context.Context, p *Peering, now time.Time) error {
		if p.State != Removing || p.WithdrawnAt == nil || now.Before(p.WithdrawnAt.Add(FinishAfter)) {
			return ErrState
		}
		_, err := r.rows.DeleteByID(ctx, id)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// SetHealth stores what the last look at a peering found ("" = nothing wrong).
func (r *Repo) SetHealth(ctx context.Context, id, problem, lastError string) error {
	_, err := r.rows.SetByID(ctx, id, pgdoc.M{"problem": problem, "lastError": lastError}, nil)
	return err
}

func (r *Repo) find(ctx context.Context, filter pgdoc.M) ([]Peering, error) {
	out := []Peering{}
	err := r.rows.Find(ctx, filter, &out, pgdoc.Sort(pgdoc.AscK("createdAt", pgdoc.KTime), pgdoc.Asc("_id")))
	return out, err
}

// ForProject answers the rows that name the project on either side, oldest first. A waiting row names whatever
// project ID the requester typed.
func (r *Repo) ForProject(ctx context.Context, projectID string) ([]Peering, error) {
	return r.find(ctx, eitherSide(pgdoc.M{"projectId": projectID}))
}

// Live answers the peerings whose ranges may still be open, and so must not change: the ACTIVE ones, and those being
// removed until their rules were read as gone. An empty ID means any.
func (r *Repo) Live(ctx context.Context, serviceID, networkID string) ([]Peering, error) {
	return r.find(ctx, live(serviceID, networkID))
}

func live(serviceID, networkID string) pgdoc.M {
	filter := pgdoc.M{"$or": []pgdoc.M{{"state": Active}, {"state": Removing, "withdrawnAt": nil}}}
	side := pgdoc.M{}
	if serviceID != "" {
		side["serviceId"] = serviceID
	}
	if networkID != "" {
		side["networkId"] = networkID
	}
	if len(side) == 0 {
		return filter
	}
	return pgdoc.M{"$and": []pgdoc.M{filter, eitherSide(side)}}
}

// eitherSide is a filter for rows with one side that has all these fields.
func eitherSide(fields pgdoc.M) pgdoc.M {
	req, acc := pgdoc.M{}, pgdoc.M{}
	for k, v := range fields {
		req["requester."+k], acc["accepter."+k] = v, v
	}
	return pgdoc.M{"$or": []pgdoc.M{req, acc}}
}

// Open answers every row.
func (r *Repo) Open(ctx context.Context) ([]Peering, error) { return r.find(ctx, pgdoc.M{}) }

// Ending returns removals whose ACCEPT was carried by this project. An ordinary isolation repair must mark these
// before dropping the rules, even if it ran before the peering worker.
func (r *Repo) Ending(ctx context.Context, serviceID, projectID string) ([]Peering, error) {
	return r.find(ctx, pgdoc.M{"state": Removing, "withdrawnAt": nil, "$or": []pgdoc.M{
		{"requester.serviceId": serviceID, "requester.projectId": projectID},
		{"accepter.serviceId": serviceID, "accepter.projectId": projectID, "requester.serviceId": pgdoc.M{"$ne": serviceID}},
	}})
}

// Grants answers the peerings for which this project carries the firewall rule at this location. At one location that is
// the requester's project alone: a second copy of the rule would keep the path open after the first one went. Between
// locations each side carries its own. A peering of which a network is no longer what was agreed is left out. Zone and
// Gateway are the caller's to fill in.
func (r *Repo) Grants(ctx context.Context, serviceID, projectID string) ([]pve.PeerGrant, error) {
	filter := eitherSide(pgdoc.M{"projectId": projectID, "serviceId": serviceID})
	filter["state"] = Active
	rows, err := r.find(ctx, filter)
	if err != nil {
		return nil, err
	}
	var out []pve.PeerGrant
	var stale []string
	for _, p := range rows {
		here, other := p.Requester, p.Accepter
		oneLocation := here.ServiceID == other.ServiceID
		if here.ProjectID != projectID || here.ServiceID != serviceID {
			if oneLocation {
				continue
			}
			here, other = other, here
		}
		agreed, err := r.Agreed(ctx, here, other)
		if err != nil {
			return nil, err
		}
		if !agreed {
			stale = append(stale, p.ID)
			continue
		}
		g := pve.PeerGrant{ID: p.ID, Here: []pve.PeerEnd{{ProjectID: here.ProjectID, VNet: here.VNet, CIDRs: here.CIDRs}}}
		if oneLocation {
			g.Here = append(g.Here, pve.PeerEnd{ProjectID: other.ProjectID, VNet: other.VNet, CIDRs: other.CIDRs})
		} else {
			g.Remote = other.CIDRs
		}
		out = append(out, g)
	}
	if len(stale) > 0 {
		slog.WarnContext(ctx, "network peering: a network is no longer the one that was agreed, so no rule is written", "serviceId", serviceID, "projectId", projectID, "peerings", strings.Join(stale, ","))
	}
	return out, nil
}

// Agreed reports whether each side is still the same network row, with the same vnet, owner and ranges.
// A failed read is not evidence of a change, even if the other row already looks different.
func (r *Repo) Agreed(ctx context.Context, sides ...Side) (bool, error) {
	ok := true
	for _, s := range sides {
		row, err := r.cloud.FindByServiceIDAndExternalID(ctx, s.ServiceID, s.VNet)
		if err != nil {
			return false, err
		}
		if row == nil || row.Type != cloud.TypeNetwork || row.ID != s.NetworkID || row.ProjectID != s.ProjectID ||
			!slices.Equal(slices.Sorted(slices.Values(pve.NetworkCIDRs(row))), s.CIDRs) {
			ok = false
		}
	}
	return ok, nil
}
