package platformlife

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// VaultGate is a check that keeps new data out of a Vault, and what it read:
// names, sizes and times of the platform's own objects, never a customer's path.
type VaultGate struct {
	Name string    `json:"gate"`
	Read string    `json:"read"`
	At   time.Time `json:"at"`
}

const (
	vaultGateBackup    = "backup"
	vaultGateStoreRoom = "store_room"
	vaultGateRaftRoom  = "raft_room"
	vaultGateWithdrawn = "withdrawn"
)

type vaultGateKey struct{}

// VaultGateOf is the gate that made growth false in a callback of
// WithVaultAccess. It is empty while the Vault takes new data.
func VaultGateOf(ctx context.Context) VaultGate {
	if g, _ := ctx.Value(vaultGateKey{}).(*VaultGate); g != nil {
		return *g
	}
	return VaultGate{}
}

// vaultSpaceRefusal is ErrVaultSpace with what was measured.
type vaultSpaceRefusal string

func (e vaultSpaceRefusal) Error() string      { return string(e) }
func (vaultSpaceRefusal) Is(target error) bool { return target == ErrVaultSpace }

func refuseSpace(format string, args ...any) error {
	return vaultSpaceRefusal(fmt.Sprintf(format, args...))
}

func vaultSize(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/vaultGiB) }

// backupGate is nil while the last snapshot allows new data.
func (r *vaultJobRecord) backupGate(now time.Time) *VaultGate {
	if r.backupAllowsGrowth(now) {
		return nil
	}
	h := r.health(now, true)
	return &VaultGate{vaultGateBackup, fmt.Sprintf("%s, last good snapshot at %s", h.Reason, h.LastGood.Format(time.RFC3339)), now}
}

// noteVaultRoom keeps the last measurement for Status, in memory. g is nil when
// there is room.
func (j *VaultJobs) noteVaultRoom(id string, g *VaultGate) {
	j.proofMu.Lock()
	defer j.proofMu.Unlock()
	if g == nil {
		delete(j.full, id)
		return
	}
	if j.full == nil {
		j.full = map[string]*VaultGate{}
	}
	j.full[id] = g
}

func (j *VaultJobs) vaultRoomGate(id string) *VaultGate {
	j.proofMu.Lock()
	defer j.proofMu.Unlock()
	return j.full[id]
}

// takesNoData tells the operator what the last measurement said. A late backup
// and a withdrawn Vault have a phase of their own.
func (s *VaultSiteStatus) takesNoData(g *VaultGate) {
	if g == nil || s.Phase != vaultPublished && s.Phase != vaultReady {
		return
	}
	s.NoNewData = g
	s.Next = strings.TrimSpace(fmt.Sprintf("%s The Vault takes no new data: %s (%s, measured at %s). Reads go on.", s.Next, g.Read, g.Name, g.At.Format(time.RFC3339)))
}

// vaultRefused logs which gate kept a Vault closed and returns the one answer
// for all of them. read is what the gate saw: never a secret or a customer's path.
func vaultRefused(id, gate string, read any) error {
	logVaultGate(id, gate, read)
	return ErrVaultAccessClosed
}

// serving is false, and says why in the log, while this process takes no Vault
// request for the installation.
func (j *VaultJobs) serving(id string) bool {
	switch {
	case !j.Enabled:
		logVaultGate(id, "maintenance", "Vault maintenance is off")
	case j.anchor() == nil:
		logVaultGate(id, "continuity", "this process has not opened the continuity storage")
	default:
		return true
	}
	return false
}

func logVaultGate(id, gate string, read any) {
	slog.Warn("vault: request refused", "installation", id, "gate", gate, "read", read)
}

// recordState names the state that ready did not accept.
func (r *vaultJobRecord) recordState(in *Installation, now time.Time) string {
	s := r.siteStatus(in, now, true, true)
	return fmt.Sprintf("installation %s, Vault %s", in.Status.Phase, s.Phase)
}
