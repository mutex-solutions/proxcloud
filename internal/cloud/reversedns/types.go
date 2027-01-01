// Package reversedns keeps the reverse names (PTR records) of public addresses: what a customer asked for, what the DNS says, and what
// is left to take out. A network whose operator has not switched reverse names on has none (Network).
package reversedns

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The states of a name.
const (
	Checking       = "CHECKING"        // nothing is known yet
	WaitingForward = "WAITING_FORWARD" // the name does not point at the address yet, so nothing was written or asked
	Asked          = "ASKED"           // the provider of the address has to set it
	Written        = "WRITTEN"         // it stands in a zone of the portal, and the public DNS does not show it yet
	Active         = "ACTIVE"
	Removing       = "REMOVING"
	Failed         = "FAILED"
)

// TTL is that of the records which a Writer writes, in seconds.
const TTL = 300

// Address is a public address that a project holds. Released and taken again it has another AllocatedAt.
type Address struct {
	ServiceID, NetworkID, IP, ProjectID string
	AllocatedAt                         time.Time
}

// Network is a row of dns_reverse_network: whether the addresses of a public network take reverse names. No row: they do not.
type Network struct {
	ID        string `json:"id"` // <serviceId>/<networkId>
	ServiceID string `json:"serviceId"`
	NetworkID string `json:"networkId"`
	On        bool   `json:"on"`
	// DNSServiceID is the PowerDNS provider whose resolvers are asked. "" asks the public ones.
	DNSServiceID string     `json:"dnsServiceId,omitempty"`
	ChangedAt    *time.Time `json:"changedAt,omitempty"`
}

// Pending is a change of a zone that was sent or was about to be. It is stored before the write and goes with its answer.
type Pending struct {
	Name     string `json:"name"` // "" takes From out
	From     string `json:"from"`
	Revision int64  `json:"revision"`
	// SentAt zero: another name than From stood there, so nothing was ever sent. From stays all that Name may replace.
	SentAt time.Time `json:"sentAt"`
}

// Name is a row of dns_ptr: one address, the name its holder wants, and the names that have to go.
type Name struct {
	ID        string `json:"id"` // <serviceId>/<ip>
	ServiceID string `json:"serviceId"`
	NetworkID string `json:"networkId"`
	IP        string `json:"ip"`
	// ProjectID and AllocatedAt are the holder's. Without a project the row is there only for what Remove still has, and AllocatedAt is of
	// the allocation that was released.
	ProjectID   string    `json:"projectId"`
	AllocatedAt time.Time `json:"allocatedAt"`
	Name        string    `json:"name"` // without the final dot; "" is none
	// Remove are names that stood there for the portal or may have, and have to go. A name that was only wished for is never one.
	Remove    []string `json:"remove"`
	Published string   `json:"published"` // what the zone or the provider had at last
	// Observed are the names of this row that the public DNS showed, Listed is all it showed, both as of ObservedAt. A name that never
	// pointed at the address is in Listed only: it was there without the portal.
	Observed   []string   `json:"observed"`
	Listed     []string   `json:"listed"`
	ObservedAt *time.Time `json:"observedAt"`
	// Before is the one name that the wish may replace beside Published: what the public DNS showed at its first definite answer, "" for
	// none or several. nil: there was no such answer yet. What comes to the address later is not the portal's to replace.
	Before  *string  `json:"before"`
	Pending *Pending `json:"pending"`
	Kept    bool     `json:"kept"` // it was there before the portal looked after it, so nothing is asked of it
	// Revision goes up with every change of the wish and when a request that was a removal alone ends or gets the wish as well (save). No
	// later row of the address has it again. A pass saves only on the revision it read.
	Revision      int64      `json:"revision"`
	State         string     `json:"state"`
	Message       string     `json:"message"`
	ForwardSeenAt *time.Time `json:"forwardSeenAt"` // when Name pointed at the address for the first time
	ForwardOK     *bool      `json:"forwardOk"`     // whether it did at the last look
	// At is where the record stands, behind the aliases. Zone holds it, NameServers serve that, and Contact is the mailbox of its SOA.
	At          string     `json:"at"`
	Zone        string     `json:"zone"`
	Contact     string     `json:"contact"`
	NameServers []string   `json:"nameServers"`
	AskedAt     *time.Time `json:"askedAt"` // when the operator passed the request on
	// GoneAt is when the names of Remove had left the portal's zone, or for a held address whose zone was removed before that, when the
	// public DNS had them no more. DNS servers may answer with them for TTL seconds more: the longest that
	// a record of this row had or may have had, 0 when none was read or sent yet.
	GoneAt    *time.Time `json:"goneAt"`
	TTL       int        `json:"ttl"`
	CreatedAt time.Time  `json:"createdAt"` // of the wish
	// CheckedAt is the time of the last save of a pass, which the next save has to find: of two passes over one row one gives way.
	CheckedAt *time.Time `json:"checkedAt"`

	removal bool // as stored, the row asks the provider for what Remove has and not for Name (onlyRemoves)
}

// Zone is a row of dns_reverse_zone: a reverse zone that the portal serves for a block of one public network.
type Zone struct {
	ID           string     `json:"id"` // <first address>-<prefix length>
	ServiceID    string     `json:"serviceId"`
	NetworkID    string     `json:"networkId"`
	Block        string     `json:"block"`
	Zone         string     `json:"zone"`
	DNSServiceID string     `json:"dnsServiceId"`
	State        string     `json:"state"` // WAITING, LIVE
	Delegated    int        `json:"delegated"`
	Total        int        `json:"total"`
	Message      string     `json:"message,omitempty"`
	CreatedAt    *time.Time `json:"createdAt,omitempty"`
	LiveAt       *time.Time `json:"liveAt,omitempty"`
	CheckedAt    *time.Time `json:"checkedAt,omitempty"`
	CopiedAt     *time.Time `json:"copiedAt,omitempty"`
	// Prior is the last copied inventory plus confirmed portal edits, keyed by IP.
	// A missing entry cannot authorize replacing or removing a live RRset.
	Prior map[string][]string `json:"prior"`
	// Sources locate the previous provider's records even after recursive resolvers follow the new delegation.
	Sources map[string]ZoneSource `json:"sources"`
}

var (
	// ErrOther is the answer of Writer.Set when something else than from stands at the address. Nothing was written.
	ErrOther = errors.New("another name stands at the address")
	// ErrChanged is its answer when still said no. Nothing was written.
	ErrChanged = errors.New("the name was changed meanwhile")
	// ErrAmbiguous is the answer of AddressZone for an address in the blocks of two zones.
	ErrAmbiguous = errors.New("the address is in more than one reverse zone")
	// ErrNotHeld is the answer to a wish for an address that its holder has no more. Nothing was changed.
	ErrNotHeld = errors.New("the address is not held any more")
)

// Writer writes the reverse zones of the portal. Service.Writer nil: there are none.
type Writer interface {
	// Zone is the one zone for the address, nil when there is none. It asks the database only: the release of an address waits for it.
	Zone(ctx context.Context, serviceID string, ip netip.Addr) (*Zone, error)
	// Set puts name in the place of from, or where nothing stands; when name alone stands there already, that is a success, and anything
	// else there is ErrOther. With name "" it takes from out when that alone stands there. A success then proves that from is not in the
	// set, whatever else is; from beside other names is ErrOther.
	//
	// still is asked once, under the lock of the zone, after the set was read and right before the write, with the TTL of the record that the
	// write takes away, 0 when it takes none. It locks the address until Set has returned: who has that lock must not wait for a zone.
	//
	// ttl is the one the record really has or had, 0 when that is not known. After any other error it is open whether the write arrived.
	Set(ctx context.Context, z *Zone, ip netip.Addr, name, from string, still func(ctx context.Context, ttl int) (bool, error)) (ttl int, err error)
	// Here says whether the public answer came from this zone.
	Here(z *Zone, ip netip.Addr, r dnsnames.Reverse) bool
	Pass(ctx context.Context)
}

// Service keeps the names. Everything but Names, Networks, Zones, Look and Points is for the caller of New to fill in.
type Service struct {
	Names, Networks, Zones *pgdoc.Store
	// Addresses are all public addresses that projects hold.
	Addresses func(ctx context.Context) ([]Address, error)
	// Held says whether exactly this allocation is there. In a transaction it stays there until the end of that.
	Held func(ctx context.Context, a Address) (bool, error)
	// Resolvers are those of a PowerDNS provider, for "" the public ones.
	Resolvers func(ctx context.Context, dnsServiceID string) ([]string, error)
	Look      func(ctx context.Context, resolvers []string, ip netip.Addr) (dnsnames.Reverse, error)
	Points    func(ctx context.Context, resolvers []string, host string, ip netip.Addr) (bool, error)
	Writer    Writer
	// Holds keeps a released address from the next project. Hold runs in the transaction of the release, and Lift in the one that removes
	// the row of the name. Holding says whether the address is held. Both are for the address, whatever network of the provider it was
	// released from. nil: no address is held.
	Holds interface {
		Hold(ctx context.Context, a Address) error
		Holding(ctx context.Context, a Address) (bool, error)
		Lift(ctx context.Context, a Address) error
	}
}
