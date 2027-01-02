package metal

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ImageISO is what an order names instead of an image of the site file: the customer brings an installer that answers its
// own questions. The order holds machine and address, for the answer file needs them. The installation starts with the ISO.
const ImageISO = "iso"

// The installer is the customer's code. It never sees the service network, and the engine installs nothing: its record of
// the machine stays manageable until the installed system has shown itself, and is then adopted.
const (
	installingISO     = installing + "iso_"
	stepISOOff        = installingISO + "power_off"
	stepISOClear      = installingISO + "clear"
	stepISODisconnect = installingISO + "disconnect"
	stepISOAttach     = installingISO + "attach"
	stepISOInsert     = installingISO + "insert"
	stepISOBoot       = installingISO + "boot"
	stepISORun        = installingISO + "run"
	stepISOEnd        = installingISO + "end"
	stepISOEject      = installingISO + "eject"
	stepISOStart      = installingISO + "start"
	stepISOFirstBoot  = installingISO + "first_boot"
	stepISOAdopt      = installingISO + "adopt"
)

// The steps are the whole life of the two tokens: a job that is cancelled, fails or goes on has left them, and what
// restarts with the process is read from the job again.
var (
	servingISO = []string{stepISOInsert, stepISOBoot, stepISORun, stepISOEnd}
	runningISO = []string{stepISOBoot, stepISORun}
)

// isoOrderHolds is how long an order may keep a machine out of stock without its ISO.
const isoOrderHolds = "24 hours"

// ISODeadline is when the portal stops waiting: for the ISO of an order that has none, then for the end of its
// installer. Nil at every other step.
func (r *Maintainer) ISODeadline(ctx context.Context, leaseID string) (at *time.Time, err error) {
	err = r.Store.db.Pool.QueryRow(ctx, `SELECT CASE WHEN h.step IS NULL AND l.assignment_state=$2 THEN l.created_at+$3::text::interval
WHEN h.step=$4 AND h.ended_at IS NULL THEN h.since+make_interval(secs => $5) END
FROM metal_leases l LEFT JOIN LATERAL (SELECT ended_at, progress->>'step' AS step, (progress->>'since')::timestamptz AS since
FROM metal_maintenance w WHERE w.lease_id=l.id ORDER BY generation DESC LIMIT 1) h ON true WHERE l.id=$1`,
		leaseID, Reserved, isoOrderHolds, stepISORun, machineSteps[stepISORun].limit.Seconds()).Scan(&at)
	return at, err
}

// InstallISO queues the installation of an order for an ISO from the project's media. Like Install it joins the
// transaction in ctx. created is false when the order has its ISO already.
func (r *Maintainer) InstallISO(ctx context.Context, leaseID, mediaID, actor string) (created bool, err error) {
	if mediaID == "" {
		return false, ErrInvalid
	}
	_, created, err = r.install(ctx, leaseID, mediaID, actor)
	return created, err
}

// ISOInUse says that the installation of the lease may still need the file of the media.
func (s *Store) ISOInUse(ctx context.Context, leaseID, mediaID string) (used bool, err error) {
	err = s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_maintenance WHERE lease_id=$1 AND ended_at IS NULL AND work->>'iso'=$2 AND starts_with(progress->>'step',$3))`,
		leaseID, mediaID, installing).Scan(&used)
	return used, err
}

// sweepISOOrders returns the machines of orders whose ISO never came. One that is still downloaded has its media row from
// the start (project/metal_iso.go): the recovery pass removes the row of a download that broke off.
func (r *Maintainer) sweepISOOrders(ctx context.Context) error {
	if r.Rows == nil {
		return nil
	}
	rows, err := r.Store.db.Pool.Query(ctx, `SELECT l.id,l.project_id FROM metal_leases l JOIN metal_machines m ON m.id=l.machine_id
WHERE l.assignment_mode='rental' AND l.assignment_state='reserved' AND l.rental_order->>'image'=$1 AND m.identity->>'site'=$2
AND l.created_at < now()-$3::text::interval AND NOT EXISTS (SELECT 1 FROM metal_maintenance h WHERE h.lease_id=l.id)
AND NOT EXISTS (SELECT 1 FROM "pveCustomerMedia" f WHERE f.doc->'stagedFor' ? l.id) LIMIT 100`, ImageISO, r.Wiring.Site, isoOrderHolds)
	if err != nil {
		return err
	}
	old, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ID, ProjectID string }])
	if err != nil {
		return err
	}
	for _, l := range old {
		if _, _, err := r.Return(ctx, l.ID, l.ProjectID, "", systemActor); err != nil {
			return err
		}
	}
	return nil
}

func (r *machineRun) clearISO(ctx context.Context) error {
	if err := r.quiet(ctx); err != nil {
		return err
	}
	return r.eject(ctx)
}

// hostISOReady retries unread inventory without dropping approval; a confirmed conflict stops the job.
func (r *machineRun) hostISOReady(ctx context.Context) error {
	err := r.hostInstallReady(ctx, *r.host)
	if err != nil && !errors.Is(err, ErrUnread) {
		return refusal(err.Error())
	}
	return err
}

// A rental needs its customer port. A host needs the site's checked image, also after a change of replica.
func (r *machineRun) isoSource(ctx context.Context) (string, error) {
	if r.host != nil {
		if err := r.hostISOReady(ctx); err != nil {
			return "", err
		}
		return r.HostMedia.URL(r.mc.ID, r.m.Generation), nil
	}
	if _, _, err := r.attached(ctx); err != nil {
		return "", err
	}
	return r.ISO.mediaURL(r.l.ID), nil
}

// insertISO has the engine put the ISO into the empty drive. Only what the BMC shows counts: the engine can note an error
// and have inserted it, and its answer comes before it has read the first byte.
func (r *machineRun) insertISO(ctx context.Context) error {
	const what = waiting("the BMC to insert the ISO")
	if r.host == nil && r.ISO == nil { // switched off after the customer sent the ISO
		return refusal("installations from an ISO are switched off on this site")
	}
	if r.m.work.Sent == nil {
		if err := r.clearISO(ctx); err != nil {
			return err
		}
		source, err := r.isoSource(ctx)
		if err != nil {
			return err
		}
		if err := r.again(ctx, 3, "the BMC does not insert the ISO. The engine's log has the cause"); err != nil {
			return err
		}
		if err := r.ask(ctx, ""); err != nil {
			return err
		}
		if err := r.Engine.AttachISO(ctx, r.mc.NodeUUID, source); err != nil {
			return err
		}
		return what
	}
	n, err := r.installed(ctx)
	if err != nil {
		return err
	}
	if n.Switching { // held for as long as the engine or the BMC reads the ISO
		return what
	}
	inserted, err := r.Engine.MediaInserted(ctx, n.UUID)
	if err != nil || inserted {
		return err
	}
	r.m.work.Sent = nil
	if err := r.save(ctx); err != nil {
		return err
	}
	return what
}

// bootISO starts the installer, once. A restart of the machine then finds its disk first.
func (r *machineRun) bootISO(ctx context.Context) error {
	if r.m.work.Sent == nil {
		if err := r.quiet(ctx); err != nil {
			return err
		}
		if r.host != nil {
			if err := r.hostISOReady(ctx); err != nil {
				return err
			}
			if inserted, err := r.Engine.MediaInserted(ctx, r.mc.NodeUUID); err != nil {
				return err
			} else if !inserted {
				return refusal("the Proxmox install image is no longer in the drive")
			}
		} else if _, _, err := r.attached(ctx); err != nil {
			return err
		}
		if err := r.Engine.SetBootDevice(ctx, r.mc.NodeUUID, "cdrom", false); err != nil {
			return err
		}
	}
	return r.switchOn(ctx)
}

// runISO waits for the word of the installer or of its customer. Nothing else tells an installation that ended from one
// that hangs: the portal does not look into the machine. The customer's code does not go on for a project that is not
// enabled, and an installer that was cut off cannot be continued.
func (r *machineRun) runISO(ctx context.Context) error {
	var done bool
	if err := r.Store.db.Pool.QueryRow(ctx, `SELECT iso_finished_at IS NOT NULL FROM metal_maintenance WHERE generation=$1`, r.m.Generation).Scan(&done); err != nil || done {
		return err
	}
	if on, err := r.Store.projectEnabled(ctx, r.l.ProjectID); err != nil {
		return err
	} else if !on {
		return refusal("the project is not enabled any more, so its installer was stopped")
	}
	return waiting("the installer or its customer to report the end of the installation")
}

// ejectISO leaves the disk as the only thing the machine can start from. The machine is off, and the ISO is no longer
// served.
func (r *machineRun) ejectISO(ctx context.Context) error {
	if r.host != nil {
		if err := r.quiet(ctx); err != nil {
			return err
		}
	}
	if err := r.eject(ctx); err != nil {
		return err
	}
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	// Lenovo's generic "Hard Disk" entry goes past the boot loader (shim) of the installed system, and the machine restarts
	// for ever. The engine leaves this request out in its own installations, too: the machine then follows its UEFI boot
	// order. Every record of the portal is for UEFI, and the start from the ISO was for one time. A BMC may go on naming
	// the target of that one start, so there is nothing to wait for either.
	if strings.EqualFold(n.Vendor, "lenovo") {
		return nil
	}
	if err := r.Engine.SetBootDevice(ctx, n.UUID, "disk", true); err != nil {
		return err
	}
	device, err := r.Engine.BootDevice(ctx, r.mc.NodeUUID)
	if err == nil && device != "" && device != "disk" {
		err = waiting("the BMC to start the machine from its disk")
	}
	return err
}
