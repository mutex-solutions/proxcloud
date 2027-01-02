package pve

// Seed artifacts have their own write-ahead journal: a failed active-seed save,
// replaced CD or removed project must not make a plaintext file unaccountable.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var (
	ErrSeedCleanupPending = errors.New("seed cleanup pending")
	// ErrSeedOperationPending: a write to a seed of the provider has no recorded end.
	ErrSeedOperationPending = fmt.Errorf("%w: unfinished seed operation requires reconciliation", ErrSeedCleanupPending)
	// errSeedClaimLeft: the claim of another operation is there while nobody has the provider's lock, so its holder is gone.
	// The sync or an operator ends it, much later than a build can wait.
	errSeedClaimLeft = fmt.Errorf("%w: its holder is gone", ErrSeedOperationPending)
)

// SeedArtifact contains identity and cleanup evidence, never seed payloads or credentials.
// Upload and attachment evidence is recorded once, never inferred from a cleanup scan.
type SeedArtifact struct {
	ID             string     `json:"id"`
	InstallationID string     `json:"installationId"`
	ServiceID      string     `json:"serviceId"`
	SeedID         string     `json:"seedId"`
	ProjectID      string     `json:"projectId"`
	ServerID       string     `json:"serverId"`
	InstanceID     string     `json:"instanceId"`
	Node           string     `json:"node"`
	Volume         string     `json:"volume"`
	Cluster        string     `json:"cluster"`
	Backing        string     `json:"backing"`
	CreatedAt      time.Time  `json:"createdAt"`
	State          string     `json:"state"`
	NoRefsAt       *time.Time `json:"noRefsAt,omitempty"`
	LastReason     string     `json:"lastReason,omitempty"`
	// A delayed PVE worker might still mutate the VM or file after an absence scan.
	MutationPending bool `json:"mutationPending,omitempty"`
	// A VM can come back under another number. Preserve its SMBIOS UUID for cleanup.
	VMUUID string `json:"vmUuid,omitempty"`
	// Only set while waiting for the original upload, never during attach or cleanup.
	UploadTask UPID `json:"uploadTask,omitempty"`
	// The last write to the VM's config for this CD, while its end is not recorded.
	ConfigTask UPID `json:"configTask,omitempty"`
	// The task that deletes or empties the CD, while its end is not recorded.
	RemoveTask UPID `json:"removeTask,omitempty"`
	// The seed operation that the pending write belongs to: settle ends it together with that write.
	Claim string `json:"claim,omitempty"`
	// The file observed when the upload task completed, not just its reusable path.
	ISOSize   int64  `json:"isoSize,omitempty"`
	ISOCTime  int64  `json:"isoCTime,omitempty"`
	ISOSHA256 string `json:"isoSHA256,omitempty"`
	// What the files of the CD hash to, until it is attached: a later try of the same write takes this CD and no second one.
	Content string `json:"content,omitempty"`
}

// SeedArtifactRepo is services-side only. DB ownership plus an exact 128-bit
// random name is the authority; a file found by prefix is never adopted.
type SeedArtifactRepo struct {
	db                              *pgdoc.DB
	col, identity, pins, operations *pgdoc.Store
}

func NewSeedArtifactRepo(db *pgdoc.DB) *SeedArtifactRepo {
	return &SeedArtifactRepo{db: db, col: db.C("pveSeedArtifact"), identity: db.C("pveSeedIdentity"), pins: db.C("pveSeedRecoveryPin"), operations: db.C("pveSeedOperation")}
}

type seedLockKey struct{}
type seedClaimKey struct{}
type seedSweepLockKey struct{}

// TryCleanup skips a busy provider. The callback can check references and
// update cleanup evidence on the lock session without a durable claim.
func (r *SeedArtifactRepo) TryCleanup(ctx context.Context, service string, fn func(context.Context) error) error {
	return r.db.WithTryAdvisoryLock(ctx, "pve-seed:"+service, func(ctx context.Context) error {
		var old pgdoc.M
		found, err := r.operations.Get(ctx, service, &old)
		if err != nil {
			return err
		}
		if found {
			return ErrSeedOperationPending
		}
		return fn(context.WithValue(ctx, seedSweepLockKey{}, service))
	})
}

func (r *SeedArtifactRepo) Locked(ctx context.Context, service string, fn func(context.Context) error) error {
	return r.LockedBy(ctx, service, "", fn)
}

// LockedBy is Locked for a durable operation. The next run of the same owner takes over the claim of one that died:
// mutation refuses the first run from then on, and fn has to settle what that run started (SettleSeed).
func (r *SeedArtifactRepo) LockedBy(ctx context.Context, service, owner string, fn func(context.Context) error) error {
	if ctx.Value(seedLockKey{}) == service {
		return fn(ctx)
	}
	if ctx.Value(seedSweepLockKey{}) == service {
		return r.withClaim(ctx, service, owner, fn)
	}
	if err := r.operations.Ensure(ctx); err != nil {
		return err
	}
	_, err := r.db.WithAdvisoryLock(ctx, "pve-seed:"+service, false, func() error {
		return r.withClaim(ctx, service, owner, fn)
	})
	return err
}

// DropClaim ends the claim that a dead run of the owner left, once nothing of that run is to be settled any more.
func (r *SeedArtifactRepo) DropClaim(ctx context.Context, service, owner string) error {
	left, err := r.operations.Exists(ctx, pgdoc.M{"serviceId": service, "owner": owner})
	if err != nil || !left {
		return err
	}
	return r.LockedBy(ctx, service, owner, func(context.Context) error { return nil })
}

// LockedRows is Locked for a change of seed rows alone. Nothing in it writes to Proxmox, so it neither leaves a claim
// behind nor waits for one that was left.
func (r *SeedArtifactRepo) LockedRows(ctx context.Context, service string, fn func(context.Context) error) error {
	_, err := r.db.WithAdvisoryLock(ctx, "pve-seed:"+service, false, func() error { return fn(ctx) })
	return err
}

func (r *SeedArtifactRepo) withClaim(ctx context.Context, service, owner string, fn func(context.Context) error) error {
	// A session lock can disappear with its connection while PVE work is
	// still running. A non-expiring durable claim prevents a new holder
	// entering until this exact callback ends or an operator reconciles it.
	claim, err := seedRandomID()
	if err != nil {
		return err
	}
	err = r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, "pve-seed-claim:"+service); err != nil {
			return err
		}
		var old pgdoc.M
		found, err := r.operations.Get(ctx, service, &old)
		if err != nil {
			return err
		}
		if found && (owner == "" || old["owner"] != owner) {
			return errSeedClaimLeft
		}
		return r.operations.Upsert(ctx, service, pgdoc.M{"claim": claim, "owner": owner, "serviceId": service, "startedAt": time.Now().UTC(), "state": "running-or-reconciliation-required"})
	})
	if err != nil {
		return err
	}
	// The committed claim now fences the callback. Keep recording its progress
	// through the pool even if the advisory-lock session dies.
	work := context.WithValue(pgdoc.WithoutAdvisoryLockSession(ctx), seedLockKey{}, service)
	result := fn(context.WithValue(work, seedClaimKey{}, claim))
	// A guarded destroy without a confirmed outcome must not release its
	// write-ahead claim or another request could repeat an issued mutation.
	// Journaled holder deletes normally use their own pending-operation record;
	// this is the fail-closed fallback for the non-journaled destroy path.
	if errors.Is(result, ErrGuardedDestroyUncertain) {
		return result
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = r.db.WithTx(cleanup, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, "pve-seed-claim:"+service); err != nil {
			return err
		}
		var row pgdoc.M
		found, err := r.operations.Get(ctx, service, &row)
		if err != nil {
			return err
		}
		if !found || row["claim"] != claim {
			return fmt.Errorf("seed operation claim changed")
		}
		_, err = r.operations.DeleteByID(ctx, service)
		return err
	})
	if err != nil {
		return fmt.Errorf("%w: seed operation completion requires reconciliation", ErrSeedCleanupPending)
	}
	return result
}

func seedRandomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func (r *SeedArtifactRepo) installation(ctx context.Context) (string, error) {
	var out struct {
		ID    string `json:"id"`
		Owner string `json:"owner"`
	}
	if err := r.identity.Ensure(ctx); err != nil {
		return "", err
	}
	err := r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, "pve-seed-installation"); err != nil {
			return err
		}
		found, err := r.identity.Get(ctx, "installation", &out)
		if err != nil {
			return err
		}
		if found {
			if !seedIDRE.MatchString(out.Owner) {
				return fmt.Errorf("invalid seed installation identity")
			}
			return nil
		}
		out.ID = "installation"
		out.Owner, err = seedRandomID()
		if err != nil {
			return err
		}
		_, err = r.identity.InsertOne(ctx, &out)
		return err
	})
	return out.Owner, err
}

var seedIDRE = regexp.MustCompile(`^[a-f0-9]{32}$`)
var ownedSeedRE = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]*):iso/(pcseed-v1-([a-f0-9]{32})-([a-f0-9]{32})\.iso)$`)

func ownedSeedVolume(vol string) (store, name, installation, id string, ok bool) {
	m := ownedSeedRE.FindStringSubmatch(vol)
	if m == nil {
		return "", "", "", "", false
	}
	return m[1], m[2], m[3], m[4], true
}

// Prepare commits the exact filename before any PVE upload. Backing identity
// is captured now, so remapping the storage cannot authorize deleting a new file.
func (r *SeedArtifactRepo) Prepare(ctx context.Context, c *Client, a SeedArtifact, storage string) (*SeedArtifact, error) {
	owner, err := r.installation(ctx)
	if err != nil {
		return nil, err
	}
	id, err := seedRandomID()
	if err != nil {
		return nil, err
	}
	a.ID = id
	a.InstallationID = owner
	a.Volume = storage + ":iso/pcseed-v1-" + owner + "-" + id + ".iso"
	if _, _, _, _, ok := ownedSeedVolume(a.Volume); !ok {
		return nil, fmt.Errorf("invalid seed storage")
	}
	// Insufficient identity read must not break a formerly working create.
	// Missing identity only removes automatic cleanup authority, never journaling.
	// The reason is logged: without both the artifact can never be cleaned up automatically.
	var cerr, berr error
	a.Cluster, cerr = c.seedClusterIdentity(ctx, a.Node)
	a.Backing, berr = c.seedBacking(ctx, a.Node, storage)
	if cerr != nil || berr != nil {
		slog.Warn("seed artifact: the cluster or storage identity could not be read; this artifact will need a cleanup by hand",
			"artifact", a.ID, "storage", storage, "cluster", cerr, "backing", berr)
	}
	a.CreatedAt = time.Now().UTC()
	a.ISOSize, a.ISOCTime, a.ISOSHA256, a.NoRefsAt = 0, 0, "", nil
	a.State = "prepared"
	_, err = r.col.InsertOne(ctx, &a)
	return &a, err
}
func (r *SeedArtifactRepo) artifact(ctx context.Context, service, volume string) (*SeedArtifact, error) {
	_, _, owner, id, ok := ownedSeedVolume(volume)
	if !ok {
		return nil, fmt.Errorf("%w: legacy or invalid seed filename; operator inspection required", ErrSeedCleanupPending)
	}
	var identity struct {
		Owner string `json:"owner"`
	}
	found, err := r.identity.Get(ctx, "installation", &identity)
	if err != nil {
		return nil, err
	}
	if !found || identity.Owner != owner {
		return nil, fmt.Errorf("%w: seed installation ownership is not proven", ErrSeedCleanupPending)
	}
	var a SeedArtifact
	found, err = r.col.Get(ctx, id, &a)
	if err != nil {
		return nil, err
	}
	if !found || a.ID != id || a.InstallationID != owner || a.ServiceID != service || a.Volume != volume {
		return nil, fmt.Errorf("%w: no matching seed artifact journal entry", ErrSeedCleanupPending)
	}
	return &a, nil
}

// status records why a CD waits. It writes nothing if another replica, after this one lost its lock, recorded how the
// removal ended: a CD that is gone stays gone, and a write that is over needs no operator.
func (r *SeedArtifactRepo) status(ctx context.Context, a *SeedArtifact, state, reason string, absent *time.Time) error {
	_, err := r.col.SetFieldsOne(ctx, pgdoc.M{"_id": a.ID, "state": pgdoc.M{"$nin": []string{"deleted", "emptied"}}, "mutationPending": pgdoc.M{"$ne": !a.MutationPending}},
		pgdoc.M{"state": state, "lastReason": reason, "noRefsAt": absent}, nil)
	return err
}

// backingSeen replaces the hash of the store's definition by the one of today's form, which SeedReferences proved equal.
func (r *SeedArtifactRepo) backingSeen(ctx context.Context, a *SeedArtifact) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"backing": a.Backing}, nil)
	return err
}
func (r *SeedArtifactRepo) deferRemoval(ctx context.Context, a *SeedArtifact, reason string, absent *time.Time) error {
	if err := r.status(ctx, a, "cleanup-pending", reason, absent); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", ErrSeedCleanupPending, reason)
}

// mutation records that a write to Proxmox is about to begin, or that its end is known. None begins under a claim
// that another run took over (LockedBy). The task of an earlier write goes with it: it says nothing about this one.
// The VM is recorded with the write: one without an end holds that VM alone, and not the next one with its number.
func (r *SeedArtifactRepo) mutation(ctx context.Context, a *SeedArtifact, pending bool) error {
	set, unset := pgdoc.M{"mutationPending": pending}, []string{"uploadTask", "configTask", "removeTask"}
	if pending && a.VMUUID != "" {
		set["vmUuid"] = a.VMUUID
	}
	claim := ctx.Value(seedClaimKey{})
	if pending && claim != nil {
		set["claim"] = claim
	} else {
		unset = append(unset, "claim")
	}
	err := r.db.WithTx(ctx, func(ctx context.Context) error {
		if pending && claim != nil {
			if err := r.db.LockXact(ctx, "pve-seed-claim:"+a.ServiceID); err != nil {
				return err
			}
			var row pgdoc.M
			if _, err := r.operations.Get(ctx, a.ServiceID, &row); err != nil {
				return err
			}
			if row["claim"] != claim {
				return fmt.Errorf("seed operation claim changed")
			}
		}
		_, err := r.col.SetByID(ctx, a.ID, set, unset)
		return err
	})
	if err == nil {
		a.MutationPending = pending
	}
	return err
}

// deadClaimAfter is how long a claim is left alone before EndDeadClaim looks at it: longer than one seed takes.
const deadClaimAfter = createTimeout

// EndDeadClaim ends the claim that a process left when it died, so that the provider's seeds do not wait for an operator.
// The claim is dead when nobody holds the provider's lock, it is older than a seed write takes, and no write to a CD that
// it began is without a known end: settle ends that one with its write, or an operator does. A holder that lost the lock
// but still runs begins no write from then on (mutation). Versions before v0.20.0 held a claim during a complete backup,
// restore or server delete. Such a claim ends here too: a backup or restore had its recovery pin before it began, and
// Proxmox and the server's own admission guard the VM. The claim of a durable operation (LockedBy) waits for its next run.
func (r *SeedArtifactRepo) EndDeadClaim(ctx context.Context, service string) error {
	if err := r.operations.Ensure(ctx); err != nil {
		return err
	}
	_, err := r.db.WithAdvisoryLock(ctx, "pve-seed:"+service, true, func() error {
		return r.db.WithTx(ctx, func(ctx context.Context) error {
			if err := r.db.LockXact(ctx, "pve-seed-claim:"+service); err != nil {
				return err
			}
			var row struct {
				Claim     string    `json:"claim"`
				Owner     string    `json:"owner"`
				StartedAt time.Time `json:"startedAt"`
			}
			found, err := r.operations.Get(ctx, service, &row)
			if err != nil || !found || row.Owner != "" || time.Since(row.StartedAt) < deadClaimAfter {
				return err
			}
			var a SeedArtifact
			if open, err := r.col.FindOne(ctx, pgdoc.M{"serviceId": service, "mutationPending": true, "claim": row.Claim}, &a); err != nil || open {
				return err
			}
			slog.Warn("seed artifact: ended the claim of an operation whose process is gone", "service", service, "startedAt", row.StartedAt)
			_, err = r.operations.DeleteByID(ctx, service)
			return err
		})
	})
	return err
}

// settle records that the write a names is over, which the caller proved, and ends the claim of the operation that began
// it. A holder that still runs without its lock begins no write from then on (mutation); one that began another write
// since the proof keeps both. A durable operation (LockedBy) keeps its claim, which its next run takes over.
// state is that of the CD from then on ("" = as it was).
func (r *SeedArtifactRepo) settle(ctx context.Context, a *SeedArtifact, state, reason string) error {
	if err := r.operations.Ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, "pve-seed-claim:"+a.ServiceID); err != nil {
			return err
		}
		var now SeedArtifact
		if found, err := r.col.Get(ctx, a.ID, &now); err != nil || !found || !now.MutationPending ||
			now.UploadTask != a.UploadTask || now.ConfigTask != a.ConfigTask || now.RemoveTask != a.RemoveTask || now.Claim != a.Claim {
			return err
		}
		if a.Claim != "" {
			if _, err := r.operations.DeleteMany(ctx, pgdoc.M{"serviceId": a.ServiceID, "claim": a.Claim, "owner": ""}); err != nil {
				return err
			}
		}
		return r.ended(ctx, a, cmp.Or(state, now.State), reason)
	})
}

func (r *SeedArtifactRepo) ended(ctx context.Context, a *SeedArtifact, state, reason string) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"mutationPending": false, "state": state, "lastReason": reason},
		[]string{"uploadTask", "configTask", "removeTask", "claim", "noRefsAt"})
	return err
}

// SettleSeed ends the writes that a dead run left to the CDs of a seed, where Proxmox shows how they ended. The caller
// holds the claim, saw no task at work on the VM and took over the CD its config names. A CD that is uploaded but not
// in the config was not attached: the write of the config carried a digest, so it cannot land after the next one.
// unknown: an upload whose answer was lost, or another seed's write, to the VM of uuid. An operator has to look at that.
func (r *SeedArtifactRepo) SettleSeed(ctx context.Context, c *Client, service, server, uuid, seedID string) (unknown bool, err error) {
	var rows []SeedArtifact
	if err := r.col.Find(ctx, pgdoc.M{"serviceId": service, "serverId": server, "seedId": seedID, "mutationPending": true}, &rows); err != nil {
		return false, err
	}
	for i := range rows {
		a := &rows[i]
		if a.State != "uploaded" {
			if a.UploadTask == "" {
				continue
			}
			st, err := c.TaskStatus(ctx, a.UploadTask)
			if err != nil {
				return false, err
			}
			if st.Status != "stopped" || st.ExitStatus == "" {
				return false, ErrRebuildUnsettled
			}
		}
		if err := r.mutation(ctx, a, false); err != nil {
			return false, err
		}
	}
	return r.ServerMutationUnknown(ctx, service, server, uuid)
}
func (r *SeedArtifactRepo) uploadStarted(ctx context.Context, a *SeedArtifact, up UPID) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"uploadTask": up, "vmUuid": a.VMUUID}, nil)
	return err
}

func (r *SeedArtifactRepo) configStarted(ctx context.Context, a *SeedArtifact, up UPID) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"configTask": up}, nil)
	return err
}

func (r *SeedArtifactRepo) removeStarted(ctx context.Context, a *SeedArtifact, up UPID) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"removeTask": up}, nil)
	return err
}

// Record what the store can verify later. Failure to list the upload costs cleanup
// authority, not a working create or rebuild. Never adopt a file on a later scan.
func (r *SeedArtifactRepo) uploaded(ctx context.Context, c *Client, a *SeedArtifact, store string, iso []byte) error {
	set := pgdoc.M{"state": "uploaded"}
	if a.Cluster != "" && a.Backing != "" {
		f, err := c.seedISO(ctx, a, store)
		if err == nil && f.Size == int64(len(iso)) && (f.SHA256 == "" || f.SHA256 == fmt.Sprintf("%x", sha256.Sum256(iso))) {
			set["isoSize"], set["isoCTime"], set["isoSHA256"] = f.Size, f.CTime, f.SHA256
		} else {
			slog.Warn("seed artifact: upload identity unavailable; operator inspection required", "artifact", a.ID, "storage", store, "err", err)
		}
	}
	_, err := r.col.SetByID(ctx, a.ID, set, []string{"uploadTask"})
	return err
}

func (r *SeedArtifactRepo) Attached(ctx context.Context, a *SeedArtifact) error {
	_, err := r.col.SetByID(ctx, a.ID, pgdoc.M{"mutationPending": false, "state": "attached", "vmUuid": a.VMUUID, "lastReason": "", "noRefsAt": nil}, []string{"configTask", "claim", "content"})
	return err
}

// unattached is the CD that an earlier try of the same write left: these files, for this VM on this storage, never attached,
// and no write to it without a known end. nil = none.
func (r *SeedArtifactRepo) unattached(ctx context.Context, a SeedArtifact, storage string) (*SeedArtifact, error) {
	rows, err := r.ForSeed(ctx, a.ServiceID, a.SeedID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if store, _, _, _, _ := ownedSeedVolume(row.Volume); store == storage && row.Content == a.Content && !row.MutationPending &&
			row.State != "deleted" && row.State != "emptied" && row.Node == a.Node && row.ServerID == a.ServerID &&
			(a.VMUUID == "" || row.VMUUID == a.VMUUID) {
			return r.artifact(ctx, a.ServiceID, row.Volume)
		}
	}
	return nil, nil
}

// Pending also returns the exact CDs still named by active sources. A previous
// pass may have finished a removal but not retired the source.
func (r *SeedArtifactRepo) Pending(ctx context.Context, service string, active ...string) ([]SeedArtifact, error) {
	var out []SeedArtifact
	err := r.col.Find(ctx, pgdoc.M{"serviceId": service, "$or": []pgdoc.M{
		{"state": pgdoc.M{"$nin": []string{"deleted", "emptied"}}},
		{"volume": pgdoc.M{"$in": active}},
	}}, &out)
	return out, err
}

// ServerMutationUnknown vetoes every generation of a VM while any asynchronous seed mutation of it may still finish. No
// expiry guesses task completion. A write for an earlier VM of the number says nothing about this one: a config write
// carries the digest of the config it read, and an upload or a removal touches only its own CD. An entry without a UUID
// vetoes every VM of the number, and so does a question without one (uuid "").
func (r *SeedArtifactRepo) ServerMutationUnknown(ctx context.Context, service, server, uuid string) (bool, error) {
	var rows []SeedArtifact
	err := r.col.Find(ctx, pgdoc.M{"serviceId": service, "serverId": server, "mutationPending": true, "state": pgdoc.M{"$nin": []string{"deleted", "emptied"}}}, &rows)
	return slices.ContainsFunc(rows, func(a SeedArtifact) bool {
		return uuid == "" || a.VMUUID == "" || strings.EqualFold(a.VMUUID, uuid)
	}), err
}

// PinRecovery commits before a backup or restore can resurrect an older CD. It waits for a cleanup under way, which
// asked for the pin before it, and holds the provider's lock for this row alone: the backup itself runs without it.
// Intentionally persists across VMID reuse and DELETE_BACKUP: clearing requires
// operator proof that all archives and in-flight tasks are gone, not a local list.
func (r *SeedArtifactRepo) PinRecovery(ctx context.Context, service, server string) error {
	return r.LockedRows(ctx, service, func(ctx context.Context) error {
		return r.pins.Upsert(ctx, service+":"+server, pgdoc.M{"serviceId": service, "serverId": server, "reason": "backup/restore may reference a previous seed; operator archive/task reconciliation required"})
	})
}
func (r *SeedArtifactRepo) recoveryPinned(ctx context.Context, service, server string) (bool, error) {
	var pin pgdoc.M
	return r.pins.FindOne(ctx, pgdoc.M{"serviceId": service, "serverId": server}, &pin)
}

// ForSeed includes every generation and superseded file. Active ServerSeed.ISO
// can be empty/old after a crash, so it is never the cleanup authority by itself.
func (r *SeedArtifactRepo) ForSeed(ctx context.Context, service, seedID string) ([]SeedArtifact, error) {
	out := []SeedArtifact{}
	err := r.col.Find(ctx, pgdoc.M{"serviceId": service, "seedId": seedID}, &out)
	return out, err
}

// Returned says whether the seed CD in cfg, which is not the current one, is an older CD of the same seed, as after a restore
// or a rollback, and of which instance. "" = not known: a CD from before the journal, when current proves that the seed is
// this VM's.
func (r *SeedArtifactRepo) Returned(ctx context.Context, service, seedID, current string, cfg VMConfig) (instance string, ours bool, err error) {
	volume, uuid := cfg.SeedCDVolume(), vmConfigUUID(cfg)
	if volume == "" {
		return "", false, nil
	}
	rows, err := r.ForSeed(ctx, service, seedID)
	if err != nil {
		return "", false, err
	}
	for _, a := range rows {
		if a.Volume == volume {
			return a.InstanceID, a.VMUUID == "" || strings.EqualFold(a.VMUUID, uuid), nil
		}
		ours = ours || a.Volume == current && uuid != "" && strings.EqualFold(a.VMUUID, uuid)
	}
	return "", ours && legacySeedVolumeRE.MatchString(volume), nil
}

// SeedCleanupReport is an operator-facing, secret-free read of durable cleanup
// status. Attached files are separate: they still hold the live seed by design.
func (r *SeedArtifactRepo) Report(ctx context.Context, service string) (map[string]any, error) {
	var all []SeedArtifact
	if err := r.col.Find(ctx, pgdoc.M{"serviceId": service}, &all); err != nil {
		return nil, err
	}
	pending := []SeedArtifact{}
	attached, emptied, deleted := 0, 0, 0
	for _, a := range all {
		switch a.State {
		case "attached":
			attached++
		case "deleted":
			deleted++
		case "emptied":
			emptied++
		default:
			// Internal evidence, not part of the operator response.
			a.VMUUID, a.UploadTask, a.ConfigTask, a.RemoveTask, a.Claim, a.ISOSize, a.ISOCTime, a.ISOSHA256, a.Content = "", "", "", "", "", 0, 0, "", ""
			pending = append(pending, a)
		}
	}
	var pins []pgdoc.M
	if err := r.pins.Find(ctx, pgdoc.M{"serviceId": service}, &pins); err != nil {
		return nil, err
	}
	var operation pgdoc.M
	_, err := r.operations.Get(ctx, service, &operation)
	if err != nil {
		return nil, err
	}
	delete(operation, "claim") // claim is not a credential, but no caller needs the fencing nonce.
	return map[string]any{"operation": operation, "attached": attached, "pendingCount": len(pending), "emptied": emptied, "deleted": deleted, "pending": pending, "recoveryPins": pins, "warning": "Live seed CDs retain plaintext user-data; incomplete reference visibility blocks removal. Legacy files are not adopted."}, nil
}
