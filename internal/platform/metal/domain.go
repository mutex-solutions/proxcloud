// Package metal records bare-metal inventory, assignments and their holds.
package metal

import (
	"errors"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrInvalid  = errors.New("invalid Metal request")
	ErrNotFound = errors.New("Metal record or project not found")
	ErrConflict = errors.New("Metal ownership or state conflict")
)

// Identity is the record that an operator must match in the field. Only CorrectIdentity changes it.
// No BMC URL, secret, tenant IP, or command belongs in this ledger.
type Identity struct {
	Site        string   `json:"site"`
	Serial      string   `json:"serial"`
	SystemID    string   `json:"system_id"`
	DataMAC     string   `json:"data_mac"`
	DiskSerials []string `json:"disk_serials"`
	Switch      string   `json:"switch"`
	SwitchPort  string   `json:"switch_port"`
	WireVLAN    int      `json:"wire_vlan"`
	ProxmoxNode string   `json:"proxmox_node"`
}

type Enrollment struct {
	Identity         Identity `json:"identity"`
	QualificationRef string   `json:"qualification_ref"`
}

type Machine struct {
	ID string `json:"id"`
	Enrollment
	EnrolledAt  time.Time  `json:"enrolled_at"`
	EnrolledBy  string     `json:"enrolled_by"`
	Class       string     `json:"class,omitempty"`
	NodeUUID    string     `json:"node_uuid,omitempty"`
	RootDisk    string     `json:"root_disk,omitempty"`
	StockState  StockState `json:"stock_state"`
	StockReason string     `json:"stock_reason,omitempty"`
}

type StockState string

const (
	StockEnrolled    StockState = "enrolled"
	StockPreparing   StockState = "preparing"
	StockAvailable   StockState = "available"
	StockLeased      StockState = "leased"
	StockCleaning    StockState = "cleaning"
	StockQuarantined StockState = "quarantined"
	StockRetired     StockState = "retired"
)

type AssignmentMode string

const (
	Dedicated AssignmentMode = "dedicated"
	Rental    AssignmentMode = "rental"
)

type State string

const (
	Reserved         State = "reserved"
	HandoverVerified State = "offline_handover_verified"
	Returning        State = "returning"
	Quarantined      State = "quarantined"
	Retired          State = "retired"
	Returned         State = "returned"
)

type Reservation struct {
	ProjectID   string `json:"project_id"`
	MachineID   string `json:"machine_id"`
	RequestID   string `json:"request_id"`
	ApprovalRef string `json:"approval_ref"`
}

type Lease struct {
	ID string `json:"id"`
	Reservation
	Generation  int64          `json:"generation"`
	Revision    int64          `json:"revision"`
	State       State          `json:"state"`
	Mode        AssignmentMode `json:"assignment_mode"`
	CreatedAt   time.Time      `json:"created_at"`
	CreatedBy   string         `json:"created_by"`
	rentalOrder *RentalSelection
}

type Action string

const (
	VerifyHandover Action = "verify_offline_handover"
	BeginReturn    Action = "begin_return"
	Quarantine     Action = "quarantine"
	Retire         Action = "retire"
	// ReconcileIronic is emitted only by the read-only operator controller,
	// never accepted by the generic transition endpoint.
	ReconcileIronic Action = "reconcile_ironic"
)

// Observation is an operator attestation, never a live probe. An omitted or
// negative assertion is not proof. SanitizationRefs is keyed by disk serial.
type Observation struct {
	Identity         Identity          `json:"identity"`
	PoweredOff       bool              `json:"powered_off"`
	ForwardingClosed bool              `json:"forwarding_closed"`
	PreviousPathGone bool              `json:"previous_path_gone"`
	SanitizationRefs map[string]string `json:"sanitization_refs,omitempty"`
}

type Transition struct {
	ProjectID   string       `json:"project_id"`
	Generation  int64        `json:"generation"`
	Revision    int64        `json:"revision"`
	Action      Action       `json:"action"`
	EvidenceRef string       `json:"evidence_ref"`
	Observation *Observation `json:"observation,omitempty"`
}

type Receipt struct {
	Revision    int64             `json:"revision"`
	State       State             `json:"state"`
	Action      Action            `json:"action"`
	EvidenceRef string            `json:"evidence_ref"`
	Observation *Observation      `json:"observation,omitempty"`
	RecordedAt  time.Time         `json:"recorded_at"`
	RecordedBy  string            `json:"recorded_by"`
	Ironic      *IronicEvidence   `json:"ironic,omitempty"`
	Delivery    *DeliveryEvidence `json:"delivery,omitempty"`
}

// References are opaque non-secret identifiers in an operator's ticket/evidence
// system, not URLs, arbitrary notes, file paths, or embedded report content.
var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func validID(s string) bool { return identifier.MatchString(s) && !strings.Contains(s, "://") }

func dataMAC(s string) (string, error) {
	mac, err := net.ParseMAC(s)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return "", ErrInvalid
	}
	return mac.String(), nil
}

func (i Identity) canonical() (Identity, error) {
	for _, s := range []string{i.Site, i.Serial, i.SystemID, i.Switch, i.SwitchPort, i.ProxmoxNode} {
		if !validID(s) {
			return i, ErrInvalid
		}
	}
	mac, err := dataMAC(i.DataMAC)
	if err != nil ||
		i.WireVLAN <= 0 || i.WireVLAN >= 4095 || len(i.DiskSerials) == 0 || len(i.DiskSerials) > 64 {
		return i, ErrInvalid
	}
	i.DataMAC = mac
	i.DiskSerials = slices.Clone(i.DiskSerials)
	slices.Sort(i.DiskSerials)
	for j, disk := range i.DiskSerials {
		if !validID(disk) || j > 0 && disk == i.DiskSerials[j-1] {
			return i, ErrInvalid
		}
	}
	return i, nil
}

func (i Identity) equal(other Identity) bool {
	return i.Site == other.Site && i.Serial == other.Serial && i.SystemID == other.SystemID &&
		i.DataMAC == other.DataMAC && slices.Equal(i.DiskSerials, other.DiskSerials) &&
		i.Switch == other.Switch && i.SwitchPort == other.SwitchPort && i.WireVLAN == other.WireVLAN && i.ProxmoxNode == other.ProxmoxNode
}

func decide(state State, t Transition, identity Identity) (State, error) {
	switch t.Action {
	case VerifyHandover, Retire:
		if t.Action == VerifyHandover && state != Reserved || t.Action == Retire && state != Returning {
			return "", ErrConflict
		}
		o := t.Observation
		if o == nil || !o.PoweredOff || !o.ForwardingClosed || !o.PreviousPathGone || !identity.equal(o.Identity) {
			return "", ErrConflict
		}
		if t.Action == VerifyHandover {
			return HandoverVerified, nil
		}
		if len(o.SanitizationRefs) != len(identity.DiskSerials) {
			return "", ErrConflict
		}
		for _, disk := range identity.DiskSerials {
			if !validID(o.SanitizationRefs[disk]) {
				return "", ErrConflict
			}
		}
		return Retired, nil
	case BeginReturn:
		if state == Reserved || state == HandoverVerified || state == Quarantined {
			return Returning, nil
		}
	case Quarantine:
		if state == Reserved || state == HandoverVerified || state == Returning {
			return Quarantined, nil
		}
	default:
		return "", ErrInvalid
	}
	return "", ErrConflict
}
