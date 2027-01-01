package metal

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// From a reserved machine to a delivered rental. The machine is off, by an answer of its BMC to a request of this job,
// from the end of the installation until its port VM is open to the project's network. Only then one power-on leaves.
const (
	installing            = "install_"
	stepInstallEnroll     = installing + "enroll"
	stepInstallManage     = installing + "manage"
	stepInstallConnect    = installing + "connect"
	stepInstallInspect    = installing + "inspect"
	stepInstallProvide    = installing + "provide"
	stepInstallDeploy     = installing + "deploy"
	stepInstallOff        = installing + "power_off"
	stepInstallEject      = installing + "eject"
	stepInstallDisconnect = installing + "disconnect"
	stepInstallAttach     = installing + "attach"
	stepInstallStart      = installing + "start"
	stepInstallBoot       = installing + "first_boot"
	stepInstallGPU        = installing + "gpu_check"
	stepDelivered         = "delivered"
)

const systemActor = "system:metal"

var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHostName: an order may use the name.
func ValidHostName(s string) bool { return hostName.MatchString(s) }

// Install queues the installation of a reserved rental whose address is bound. It makes no remote call and joins the
// transaction in ctx, so that an order holds machine, address and job together or nothing. A repeat answers the same
// work, also after its end.
func (r *Maintainer) Install(ctx context.Context, leaseID, actor string) (m Maintenance, created bool, err error) {
	return r.install(ctx, leaseID, "", actor)
}

// install does it from the image of the order, or from the customer's media that its order for an ISO waited for.
func (r *Maintainer) install(ctx context.Context, leaseID, iso, actor string) (m Maintenance, created bool, err error) {
	if r.Rows == nil {
		return m, false, errors.New("Metal rentals have no billing rows")
	}
	if actor == "" {
		return m, false, ErrInvalid
	}
	s := r.Store
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		l, mc, _, status, err := s.lockRental(ctx, leaseID)
		if err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		if m, err = scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE lease_id=$1 ORDER BY generation LIMIT 1`, leaseID)); !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.admit(ctx); err != nil {
			return err
		}
		if len(r.Disagreements()) > 0 {
			return ErrOnHold
		}
		if status != "ENABLED" || l.State != Reserved || mc.StockState != StockLeased || mc.NodeUUID == "" || mc.Identity.Site != r.Wiring.Site {
			return fmt.Errorf("%w: only a new reservation of an enabled project can be installed", ErrConflict)
		}
		b, err := scanBinding(tx.QueryRow(ctx, `SELECT binding FROM metal_network_bindings WHERE lease_id=$1`, leaseID))
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: the rental has no address yet", ErrConflict)
		}
		if err != nil {
			return err
		}
		if b.Generation != l.Generation || b.ServiceID != r.Wiring.ServiceID {
			return fmt.Errorf("%w: the address belongs to another assignment or provider", ErrConflict)
		}
		o := l.rentalOrder
		if (o.Image == ImageISO) != (iso != "") || iso != "" && r.ISO == nil {
			return fmt.Errorf("%w: an order for an ISO is installed from one, and no other order", ErrInvalid)
		}
		image, ok := r.Images[o.Image]
		if iso == "" {
			if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(o.SSHKey)); err != nil || !hostName.MatchString(o.Name) {
				return fmt.Errorf("%w: the order needs a host name and a public SSH key", ErrInvalid)
			}
			if !ok {
				return fmt.Errorf("%w: the site file has no image %.64q", ErrInvalid, o.Image)
			}
		}
		i, err := cardInventory(ctx, tx, mc.ID)
		if err != nil {
			return err
		}
		if len(i.Cards) > 0 && !image.GPU { // nor is a customer's ISO: its path has no check of the cards
			return fmt.Errorf("%w: image %.64q is not approved for machines with GPU cards", ErrInvalid, o.Image)
		}
		m, err = s.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, Maintenance{MachineID: mc.ID, LeaseID: l.ID, StartedBy: actor, Progress: Progress{Step: stepInstallEnroll}, work: maintenanceWork{ISO: iso}})
		created = err == nil
		return err
	})
	if err != nil {
		return Maintenance{}, false, writeError(err)
	}
	return m, created, nil
}

// installInspect also finds the recorded cards again: one may have dropped out or been exchanged in stock.
func (r *machineRun) installInspect(ctx context.Context) error {
	if err := r.inspect(ctx); err != nil {
		return err
	}
	i, err := cardInventory(ctx, r.Store.db.Pool, r.mc.ID)
	if err != nil || len(i.Cards) == 0 {
		return err
	}
	seen, err := r.Engine.Hardware(ctx, r.mc.NodeUUID)
	if err != nil {
		return err
	}
	if wrong := observe(seen).differs(i); wrong != "" {
		return refuse("the machine is not as recorded: %s", wrong)
	}
	return nil
}

// provide makes the node ready for an installation. The inspection has just matched, and the package erases nothing here.
func (r *machineRun) provide(ctx context.Context) error {
	if r.m.work.ISO != "" {
		return goTo(stepISOOff) // the engine installs nothing: its record stays as it is until the machine is taken over
	}
	n, err := r.record(ctx)
	switch {
	case err != nil:
		return err
	case n.Provision == "available" && !n.Pending:
		return nil
	case n.Provision != "manageable" && n.Provision != "available" && n.Provision != "cleaning" && n.Provision != "clean wait":
		return refuse("the engine's record went to state %q", n.Provision)
	case n.Provision == "manageable" && !n.Pending && !n.Maintenance:
		if err := r.again(ctx, 3, "the engine does not make the machine ready for an installation"); err != nil {
			return err
		}
		if err := r.Engine.Provide(ctx, n.UUID); err != nil {
			return err
		}
	}
	return waiting("the engine to make the machine ready")
}

// deploy writes the image and the config drive to the root disk of the machine that was just inspected. An end that
// this job cannot tell from a failure is a failure.
func (r *machineRun) deploy(ctx context.Context) error {
	w := &r.m.work
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	if w.Sent == nil {
		switch {
		case n.Provision != "available":
			return refuse("the engine's record went to state %q", n.Provision)
		case n.Pending || n.Maintenance:
			return waiting("the engine is busy with the machine or cannot reach its BMC")
		case n.Power != isOff:
			return refusal("the machine was switched on before its installation")
		case time.Since(w.InspectedAt) > inspectionHolds || n.Inspected != w.Inspected:
			if n.Instance != "" {
				if err := r.Engine.Unassign(ctx, n.UUID); err != nil {
					return err
				}
				return waiting("the engine to release the machine for another inspection")
			}
			return goTo(stepInstallEnroll)
		}
		if err := r.connected(ctx); err != nil {
			return err
		}
		o := r.l.rentalOrder
		image, ok := r.Images[o.Image]
		if !ok {
			return refuse("the site file no longer has the image %.64q", o.Image)
		}
		b, err := r.Store.Network(ctx, r.l.ID)
		if err != nil {
			return err
		}
		image.RootDisk = r.mc.RootDisk
		if err := r.Engine.Assign(ctx, n.UUID, r.instance(), image); err != nil {
			return err
		}
		if err := r.ask(ctx, ""); err != nil {
			return err
		}
		if err := r.Engine.Deploy(ctx, n.UUID, configDrive(r.instance(), *o, b, r.mc.Identity.DataMAC, r.DNS, r.Wiring.MTU)); err != nil {
			return err
		}
		return waiting("the installation")
	}
	switch n.Provision {
	case "deploying", "wait call-back":
		return waiting("the installation")
	case "active":
		if n.Pending || n.Maintenance {
			return waiting("the engine is busy with the machine or cannot reach its BMC")
		}
		_, err := r.installed(ctx)
		return err
	case "deploy failed", "error":
		return r.failed(ctx, "the installation failed")
	case "available": // it never began: one that began and broke off is "deploy failed"
		if !n.Pending {
			if err := r.again(ctx, 3, "the engine does not start the installation"); err != nil {
				return err
			}
		}
		return waiting("the installation")
	}
	return refuse("the engine's record went to state %q", n.Provision)
}

// installed checks the engine's assignment. A host never gets one; a rental installed from
// an ISO gets one only at adoption.
func (r *machineRun) installed(ctx context.Context) (ironic.Record, error) {
	n, err := r.record(ctx)
	state, instance := "active", r.instance()
	if r.host != nil || strings.HasPrefix(r.m.Step, installingISO) && r.m.Step != stepISOAdopt {
		state, instance = "manageable", ""
	}
	if err == nil && (n.Provision != state || n.Instance != instance) {
		err = refuse("the engine's record is in state %q or serves another assignment", n.Provision)
	}
	if err == nil && r.host != nil {
		if n.Inspected != r.m.work.Inspected {
			return n, refusal("the inspection of the server changed during installation")
		}
		if n.Pending || n.Maintenance {
			return n, waiting("the engine is busy with the machine or cannot reach its BMC")
		}
	}
	return n, err
}

// quiet checks that nothing switched the machine on before a network or boot change.
func (r *machineRun) quiet(ctx context.Context) error {
	n, err := r.installed(ctx)
	switch {
	case err != nil:
		return err
	case n.Switching:
		return waiting("the engine is busy with the machine")
	case n.Power != isOff:
		if r.host != nil {
			return refusal("the server is not off before the boot device change")
		}
		return refusal("the machine is on before its network was ready")
	}
	return nil
}

func (r *machineRun) installOff(ctx context.Context) error {
	if r.m.work.Sent == nil {
		if err := r.quiet(ctx); err != nil {
			return err
		}
	}
	return r.off(ctx)
}

// off sends a power-off and waits until the engine has carried it out. The engine then asks the BMC, also when its own
// record says off already: after an interruption that record can be wrong either way.
func (r *machineRun) off(ctx context.Context) error {
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	events, err := r.Engine.History(ctx, n.UUID)
	if err != nil {
		return err
	}
	w := &r.m.work
	if w.Sent == nil {
		if err := r.Engine.PowerOff(ctx, n.UUID); err != nil {
			return err // also while the engine is busy with the machine
		}
		mark := "" // saved once the engine took the request: one that got lost is sent again
		if len(events) > 0 {
			mark = events[0].ID
		}
		if err := r.ask(ctx, mark); err != nil {
			return err
		}
		return waiting("the machine to switch off")
	}
	if n.Switching {
		return waiting("the machine to switch off")
	}
	done := n.Power == isOff
	for _, e := range events {
		if e.ID == w.Mark {
			break
		}
		done = done && !e.Failed()
	}
	if !done {
		w.Sent = nil // ask again, for as long as the step may take
		if err := r.save(ctx); err != nil {
			return err
		}
		return waiting("the machine to switch off. The engine's node history says why the last try failed")
	}
	w.OffRef = r.ref("bmc_off")
	return nil
}

// eject empties the virtual drives, by what the BMC says.
func (r *machineRun) eject(ctx context.Context) error {
	inserted, err := r.Engine.MediaInserted(ctx, r.mc.NodeUUID)
	if err != nil || !inserted {
		return err
	}
	if err := r.Engine.EjectMedia(ctx, r.mc.NodeUUID); err != nil {
		return err
	}
	return waiting("the BMC to eject its virtual media")
}

// ejectInstall leaves the disk as the only thing the machine can start from.
func (r *machineRun) ejectInstall(ctx context.Context) error {
	if err := r.eject(ctx); err != nil {
		return err
	}
	device, err := r.Engine.BootDevice(ctx, r.mc.NodeUUID)
	if err == nil && device != "" && device != "disk" {
		err = refuse("the BMC would start the machine from %.32q, not from its disk", device)
	}
	return err
}

// handOver records that the installed machine is off, by its BMC, and that its port VM on the service network is gone.
func (r *machineRun) handOver(ctx context.Context) error {
	w := r.m.work
	_, err := r.Store.rentalStep(ctx, r.l.ID, PrepareHandoff, "verified", r.ref("hand_over"), &DeliveryProof{PowerOffRef: w.OffRef, IsolationRef: w.WireRef, WirePolicyRef: w.WireRef}, systemActor)
	return err
}

func (r *machineRun) customer(ctx context.Context) (CustomerPort, NetworkBinding, error) {
	b, err := r.Store.Network(ctx, r.l.ID)
	if err != nil {
		return nil, b, err
	}
	p, err := r.Customer(ctx, r.mc, b, r.quiet)
	return p, b, err
}

// attach opens the port VM of the lease to the project's network, from a closed port and with the machine off.
func (r *machineRun) attach(ctx context.Context) error {
	if err := r.quiet(ctx); err != nil {
		return err
	}
	p, _, err := r.customer(ctx)
	if err != nil {
		return err
	}
	if err := p.SetStage(ctx, pve.PortClosed); err != nil {
		return err
	}
	if err := p.EnsurePort(ctx); err != nil {
		return err
	}
	return p.SetStage(ctx, pve.PortCustomer)
}

// attached refuses a port VM that is not as attach left it, or whose policy differs now.
func (r *machineRun) attached(ctx context.Context) (CustomerPort, NetworkBinding, error) {
	p, b, err := r.customer(ctx)
	if err != nil {
		return nil, b, err
	}
	o, err := p.Observe(ctx)
	var changed *pve.ConflictError
	if errors.As(err, &changed) {
		return nil, b, refuse("the port VM of the rental changed: %s", changed)
	}
	if err == nil && (o.Stage != pve.PortCustomer || !o.Running || !o.Forwarding) {
		err = refusal("the port VM of the rental is no longer open to its network")
	}
	return p, b, err
}

// start sends the one power-on.
func (r *machineRun) start(ctx context.Context) error {
	if r.m.work.Sent == nil {
		if err := r.quiet(ctx); err != nil {
			return err
		}
		if r.host != nil {
			// Also on a retry after a lost disk start, never boot with the ISO still in the drive.
			if err := r.eject(ctx); err != nil {
				return err
			}
		} else if _, _, err := r.attached(ctx); err != nil {
			return err
		}
	}
	return r.switchOn(ctx)
}

// switchOn sends a power-on and waits until the machine is on. The caller has checked that it may.
func (r *machineRun) switchOn(ctx context.Context) error {
	if r.m.work.Sent == nil {
		if err := r.ask(ctx, ""); err != nil {
			return err
		}
		if err := r.Engine.PowerOn(ctx, r.mc.NodeUUID); err != nil {
			return err
		}
		return waiting("the machine to switch on. If that takes long, the engine's node history says why")
	}
	n, err := r.installed(ctx)
	switch {
	case err != nil:
		return err
	case n.Switching:
	case n.Power == "power on":
		if r.m.Step == stepHostInstallBoot {
			r.m.work.InstallerStarted = *r.m.work.Sent
		}
		return nil
	case r.m.Step == stepHostInstallBoot:
		// Off can also mean the installer finished while we were away. Never send this start twice.
		if n.Power == isOff && time.Since(*r.m.work.Sent) >= minInstallTime {
			return refusal("it is not known whether the installer ran: check again")
		}
	default: // the request got lost, or the BMC refused it
		r.m.work.Sent = nil
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	return waiting("the machine to switch on. If that takes long, the engine's node history says why")
}

// firstBoot waits for the installed system on the project's network. Its proof is the leased address: the system has it
// from the config drive on its disk, the agent never had it, and no other medium was left to start from. An answer of
// the gateway shows that the path works both ways. None of this is a login.
func (r *machineRun) firstBoot(ctx context.Context) error {
	n, err := r.installed(ctx)
	if err != nil {
		return err
	}
	p, _, err := r.attached(ctx)
	if err != nil {
		return err
	}
	const what = waiting("the installed system to use its address and its gateway to answer it")
	if n.Switching || n.Power != "power on" {
		return what
	}
	w := &r.m.work
	for range 4 { // each sample is short, and a system that has nothing to say is silent for most of the time
		machine, gateway, err := p.Seen(ctx)
		if err != nil {
			return err
		}
		if machine && !w.Machine || gateway && !w.Gateway {
			w.Machine, w.Gateway = w.Machine || machine, w.Gateway || gateway
			if err := r.save(ctx); err != nil {
				return err
			}
		}
		if w.Machine && w.Gateway {
			if inserted, err := r.Engine.MediaInserted(ctx, n.UUID); err != nil || inserted {
				if err == nil {
					err = refusal("a virtual medium was inserted during the first boot")
				}
				return err
			}
			if _, _, err := r.attached(ctx); err != nil {
				return err
			}
			w.WireRef = r.ref("customer_port_open")
			i, err := cardInventory(ctx, r.Store.db.Pool, r.mc.ID)
			if err == nil && len(i.Cards) > 0 {
				err = goTo(stepInstallGPU)
			}
			return err
		}
	}
	return what
}

// gpuCheck waits for the operator's comparison of every card, measured in the system that has just started. The portal has
// no way into that system. A comparison from before this step says nothing about this start, and the newest one counts.
func (r *machineRun) gpuCheck(ctx context.Context) error {
	n, err := r.installed(ctx)
	if err != nil {
		return err
	}
	if n.Power == isOff && !n.Switching {
		return refusal("the machine was switched off before its cards were checked")
	}
	if _, _, err := r.attached(ctx); err != nil {
		return err
	}
	c, err := gpuRecord[ProfileComparison](r.Store.db.Pool.QueryRow(ctx, newestComparisonSQL, r.mc.ID))
	if errors.Is(err, ErrNotFound) || err == nil && c.RecordedAt.Before(r.m.Since) {
		return waiting("a GPU comparison of the installed system, recorded since this step began")
	}
	if err != nil {
		return err
	}
	b, err := scanBIOS(r.Store.db.Pool.QueryRow(ctx, biosRows, r.mc.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	q := c.Data.Check
	if p := b.Profile; p != nil && (p.Name != q.Name || p.Version != q.Version) {
		return waiting(fmt.Sprintf("a GPU comparison with profile %s version %d, which the machine is kept at", p.Name, p.Version))
	}
	if bad := c.Data.Result.unhealthy(); bad != "" {
		return waiting(fmt.Sprintf("a GPU comparison in which every card passes. The newest one, %s, says %s", q.EvidenceRef, bad))
	}
	return nil
}

// deliver records the delivery and starts the charge. From this commit on the port controller watches the open port.
func (r *machineRun) deliver(ctx context.Context) error {
	b, err := r.Store.Network(ctx, r.l.ID)
	if err != nil {
		return err
	}
	done, err := r.Store.rentalStep(ctx, r.l.ID, ConfirmDelivery, "verified", r.ref("delivered"),
		&DeliveryProof{BootAccessRef: r.ref("first_boot"), WirePolicyRef: r.m.work.WireRef, IP: b.IP, Gateway: b.Gateway}, systemActor)
	if err != nil {
		return err
	}
	if err := r.Store.maintenanceExec(ctx, `INSERT INTO metal_ports (lease_id,wanted,seen,checked_at) VALUES ($1,'customer','customer',$2)`, r.l.ID, done.RecordedAt); err != nil {
		return err
	}
	return r.Rows.WriteRow(ctx, r.l, r.mc, b, done.RecordedAt)
}
