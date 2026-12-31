package metal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"
)

// Wiring is the part of the site file that carries a machine's frames.
type Wiring struct {
	Site         string `json:"site"`
	ServiceID    string `json:"service_id"`
	Bridge       string `json:"bridge"`
	MTU          int    `json:"mtu"`
	PortTemplate string `json:"port_template"`
	PortStorage  string `json:"port_storage"`
}

// Setup is what a node was tested with. Nothing the caller sends is in it.
type Setup struct {
	Wiring
	ProviderRevision string            `json:"provider_revision"`  // of the saved provider: every address, the login, the trust settings
	ClusterCA        string            `json:"cluster_ca"`         // of the cluster that answered at those addresses
	BridgeConfig     map[string]string `json:"bridge_config"`      // null when Proxmox does not list the wire bridge
	BridgeOptionsMAC string            `json:"bridge_options_mac"` // keyed, of its free lines: a hook command may hold a password
	Packages         map[string]string `json:"packages"`
	BootedAt         time.Time         `json:"booted_at"` // by the clock of the node
}

// bootJitter covers the whole seconds and the delay between the two reads behind BootedAt. No node restarts faster.
const bootJitter = 10 * time.Second

const nodeRestarted = "the node was restarted"

// Drift is what makes a node tested with was untested now, or "".
func (was Setup) Drift(now Setup) string {
	switch {
	case was.ProviderRevision != now.ProviderRevision || was.ClusterCA != now.ClusterCA:
		return "the Proxmox provider changed"
	case was.Wiring != now.Wiring:
		return "the wire settings of the site file changed"
	case !maps.Equal(was.BridgeConfig, now.BridgeConfig) || was.BridgeOptionsMAC != now.BridgeOptionsMAC:
		return "the wire bridge on the node changed"
	case !maps.Equal(was.Packages, now.Packages):
		return "the Proxmox packages on the node changed"
	case now.BootedAt.Sub(was.BootedAt).Abs() > bootJitter:
		return nodeRestarted
	}
	return ""
}

type QualificationRequest struct {
	Node        string `json:"node"`
	EvidenceRef string `json:"evidence_ref"`
}

func (r QualificationRequest) Validate() error {
	if !validID(r.Node) || !validID(r.EvidenceRef) {
		return ErrInvalid
	}
	return nil
}

// Qualification is the operator's word that the node passed the wire tests with this setup. The first check that sees
// another setup, or a restart of the node, ends it for good, also when the old setup comes back.
type Qualification struct {
	QualificationRequest
	Setup       Setup     `json:"setup"`
	QualifiedAt time.Time `json:"qualified_at"`
	QualifiedBy string    `json:"qualified_by"`
	Ended       string    `json:"ended,omitempty"` // why
}

// Qualify saves the newest qualification of a node in place of the one before.
func (s *Store) Qualify(ctx context.Context, in QualificationRequest, setup Setup, actor string) (Qualification, error) {
	if in.Validate() != nil || !validID(setup.Site) || !validID(setup.ServiceID) || setup.ProviderRevision == "" || setup.ClusterCA == "" || len(setup.Packages) == 0 || setup.BootedAt.IsZero() || actor == "" {
		return Qualification{}, ErrInvalid
	}
	q := Qualification{QualificationRequest: in, Setup: setup, QualifiedAt: time.Now().UTC(), QualifiedBy: actor}
	_, err := s.db.Pool.Exec(ctx, `INSERT INTO metal_qualifications (site,node,record) VALUES ($1,$2,$3)
ON CONFLICT (site,node) DO UPDATE SET record=EXCLUDED.record`, setup.Site, in.Node, q)
	return q, err
}

func (s *Store) Qualifications(ctx context.Context) ([]Qualification, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT record FROM metal_qualifications ORDER BY site,node`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[Qualification])
}

// CheckQualified refuses a node that was never qualified or whose setup is no longer the tested one, and ends the
// qualification it refuses. Read now right before the call. A port that was already open there (delivered) may open again
// after a restart of the node: the guard on the node loads its rule before the wire comes up, or keeps the wire down.
func (s *Store) CheckQualified(ctx context.Context, node string, now Setup, delivered bool) error {
	var q Qualification
	var read string
	err := s.db.Pool.QueryRow(ctx, `SELECT record,record::text FROM metal_qualifications WHERE site=$1 AND node=$2`, now.Site, node).Scan(&q, &read)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: node %s is not qualified for Metal", ErrConflict, node)
	}
	if err != nil {
		return err
	}
	if delivered {
		q.Setup.BootedAt = now.BootedAt
		if q.Ended == nodeRestarted {
			q.Ended = ""
		}
	}
	why := cmp.Or(q.Ended, q.Setup.Drift(now))
	if why == "" {
		return nil
	}
	// Only the record that was read: another replica may have saved a newer one.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE metal_qualifications SET record=record||jsonb_build_object('ended',$4::text)
WHERE site=$1 AND node=$2 AND record=$3::jsonb`, now.Site, node, read, why); err != nil {
		return err
	}
	return fmt.Errorf("%w: node %s must be qualified again: %s", ErrConflict, node, why)
}
