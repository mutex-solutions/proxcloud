package metal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// From an enrolled or quarantined machine to stock. No step trusts "available" or a finished request as an erase: only
// the engine's own end of the erase, between two inspections that find exactly the enrolled disks, makes stock.
const (
	stepEnroll      = "enroll"
	stepManage      = "manage"
	stepConnect     = "connect"
	stepInspect     = "inspect"
	stepErase       = "erase"
	stepVerify      = "verify"
	stepOff         = "power_off"
	stepDisconnect  = "disconnect"
	stepPublish     = "publish"
	stepAvailable   = "available"
	stepFailOff     = "quarantine_power_off"
	stepFailPort    = "quarantine_isolate"
	stepQuarantined = "quarantined"
)

var machineSteps = map[string]machineStep{
	stepHostEnroll:  {run: (*machineRun).enrollHost, next: stepHostManage, limit: 45 * time.Minute},
	stepHostManage:  {run: (*machineRun).manage, next: stepHostInspect, limit: 15 * time.Minute},
	stepHostInspect: {run: (*machineRun).inspectHost, next: stepHostChecked, limit: 90 * time.Minute, commit: (*machineRun).checkedHost},
	stepHostStop:    {run: (*machineRun).failOff, next: stepQuarantined, opt: always, commit: (*machineRun).quarantine},

	stepHostInstallEnroll:  {run: (*machineRun).enrollHost, next: stepHostInstallManage, limit: 45 * time.Minute},
	stepHostInstallManage:  {run: (*machineRun).manage, next: stepHostInstallInspect, limit: 15 * time.Minute},
	stepHostInstallInspect: {run: (*machineRun).inspectHost, next: stepHostInstallClear, limit: 90 * time.Minute},
	stepHostInstallClear:   {run: (*machineRun).clearISO, next: stepHostInstallInsert, limit: 15 * time.Minute},
	stepHostInstallInsert:  {run: (*machineRun).insertISO, next: stepHostInstallBoot, limit: 2 * time.Hour},
	stepHostInstallBoot:    {run: (*machineRun).bootISO, next: stepHostInstallRun, limit: 15 * time.Minute},
	stepHostInstallRun:     {run: (*machineRun).runHostInstaller, next: stepHostInstallEject, limit: 90 * time.Minute, opt: always},
	stepHostInstallEject:   {run: (*machineRun).ejectISO, next: stepHostInstallStart, limit: 15 * time.Minute, opt: always},
	stepHostInstallStart:   {run: (*machineRun).start, next: stepHostInstallForget, limit: 15 * time.Minute},
	stepHostInstallForget:  {run: (*machineRun).forgetHost, next: stepHostInstalled, limit: 45 * time.Minute, commit: (*machineRun).installedHost},

	stepEnroll:     {run: (*machineRun).enroll, next: stepManage, limit: 45 * time.Minute}, // earlier work of the engine may have to end first
	stepManage:     {run: (*machineRun).manage, next: stepConnect, limit: 15 * time.Minute},
	stepConnect:    {run: (*machineRun).connect, next: stepInspect, limit: 30 * time.Minute},
	stepInspect:    {run: (*machineRun).inspect, next: stepErase, limit: 90 * time.Minute},
	stepErase:      {run: (*machineRun).erase, next: stepVerify, limit: 7 * 24 * time.Hour}, // big disks without secure erase take days
	stepVerify:     {run: (*machineRun).verify, next: stepBIOSPlan, limit: 90 * time.Minute},
	stepOff:        {run: (*machineRun).powerOff, next: stepDisconnect, limit: 15 * time.Minute, opt: always},
	stepDisconnect: {run: (*machineRun).disconnect, next: stepPublish, limit: 30 * time.Minute, opt: always},
	stepPublish:    {run: (*machineRun).publish, next: stepAvailable, limit: 15 * time.Minute, commit: (*machineRun).toStock},
	stepFailOff:    {run: (*machineRun).failOff, next: stepFailPort, opt: always, commit: (*machineRun).quarantine},
	stepFailPort:   {run: (*machineRun).failPort, next: stepQuarantined, opt: always},

	stepInstallEnroll:  {run: (*machineRun).enroll, next: stepInstallManage, limit: 45 * time.Minute},
	stepInstallManage:  {run: (*machineRun).manage, next: stepInstallConnect, limit: 15 * time.Minute},
	stepInstallConnect: {run: (*machineRun).connect, next: stepInstallInspect, limit: 30 * time.Minute},
	stepInstallInspect: {run: (*machineRun).installInspect, next: stepInstallProvide, limit: 90 * time.Minute},
	stepInstallProvide: {run: (*machineRun).provide, next: stepInstallDeploy, limit: 15 * time.Minute},
	stepInstallDeploy:  {run: (*machineRun).deploy, next: stepInstallOff, limit: 2 * time.Hour},
	stepInstallOff:     {run: (*machineRun).installOff, next: stepInstallEject, limit: 15 * time.Minute, opt: always},
	stepInstallEject:   {run: (*machineRun).ejectInstall, next: stepInstallDisconnect, limit: 15 * time.Minute, opt: always},
	// The checkpoints of a delivery refuse a project that is not enabled: the machine waits, off and without a wire. Once it
	// is on, only its delivery waits.
	stepInstallDisconnect: {run: (*machineRun).disconnect, next: stepInstallAttach, limit: 30 * time.Minute, opt: enabled, commit: (*machineRun).handOver},
	stepInstallAttach:     {run: (*machineRun).attach, next: stepInstallStart, limit: 30 * time.Minute, opt: enabled},
	stepInstallStart:      {run: (*machineRun).start, next: stepInstallBoot, limit: 15 * time.Minute, opt: enabled},
	stepInstallBoot:       {run: (*machineRun).firstBoot, next: stepDelivered, limit: 10 * time.Minute, opt: always | enabled, commit: (*machineRun).deliver},
	// Only for a machine with cards. Its limit is the operator's time for the tests.
	stepInstallGPU: {run: (*machineRun).gpuCheck, next: stepDelivered, limit: 24 * time.Hour, opt: always | enabled, commit: (*machineRun).deliver},

	// From the customer's ISO, after the inspection.
	stepISOOff:        {run: (*machineRun).installOff, next: stepISOClear, limit: 15 * time.Minute, opt: always},
	stepISOClear:      {run: (*machineRun).eject, next: stepISODisconnect, limit: 15 * time.Minute, opt: always},
	stepISODisconnect: {run: (*machineRun).disconnect, next: stepISOAttach, limit: 30 * time.Minute, opt: enabled, commit: (*machineRun).handOver},
	stepISOAttach:     {run: (*machineRun).attach, next: stepISOInsert, limit: 30 * time.Minute, opt: enabled},
	stepISOInsert:     {run: (*machineRun).insertISO, next: stepISOBoot, limit: 2 * time.Hour, opt: enabled}, // the engine may copy it first
	stepISOBoot:       {run: (*machineRun).bootISO, next: stepISORun, limit: 15 * time.Minute, opt: enabled},
	stepISORun:        {run: (*machineRun).runISO, next: stepISOEnd, limit: 6 * time.Hour, opt: always},
	stepISOEnd:        {run: (*machineRun).off, next: stepISOEject, limit: 15 * time.Minute, opt: always},
	stepISOEject:      {run: (*machineRun).ejectISO, next: stepISOStart, limit: 15 * time.Minute, opt: always},
	stepISOStart:      {run: (*machineRun).start, next: stepISOFirstBoot, limit: 15 * time.Minute, opt: enabled},
	stepISOFirstBoot:  {run: (*machineRun).firstBoot, next: stepISOAdopt, limit: 30 * time.Minute, opt: always | enabled},
	stepISOAdopt:      {run: (*machineRun).adoptTake, next: stepDelivered, limit: 15 * time.Minute, opt: always | enabled, commit: (*machineRun).deliver},

	// A return goes on with the steps of a preparation, from its first one.
	stepReturnClose:    {run: (*machineRun).close, next: stepReturnShutDown, limit: 15 * time.Minute, opt: always},
	stepReturnShutDown: {run: (*machineRun).shutDown, next: stepReturnOff, limit: 2 * time.Hour, opt: always}, // the engine may still copy the ISO of a cancelled installation
	stepReturnOff:      {run: (*machineRun).returnOff, next: stepReturnIsolate, limit: 15 * time.Minute, opt: always},
	stepReturnIsolate:  {run: (*machineRun).isolate, next: stepReturnEject, limit: 30 * time.Minute, opt: always, commit: (*machineRun).isolated},
	stepReturnEject:    {run: (*machineRun).returnEject, next: stepReturnUndeploy, limit: 15 * time.Minute, opt: always},
	stepReturnUndeploy: {run: (*machineRun).undeploy, next: stepEnroll, limit: time.Hour},

	stepAdoptRecord: {run: (*machineRun).adoptRecord, next: stepAdoptManage, limit: 15 * time.Minute, opt: always | repairs},
	stepAdoptManage: {run: (*machineRun).adoptManage, next: stepAdoptTake, limit: 15 * time.Minute, opt: always | repairs},
	stepAdoptTake:   {run: (*machineRun).adoptTake, next: stepAdopted, limit: 15 * time.Minute, opt: always | repairs},
	stepAdoptFail:   {run: func(*machineRun, context.Context) error { return nil }, next: stepAdoptFailed, opt: always | repairs},

	// Power of a delivered rental. A failure leaves its port, its lease and its charge alone.
	stepOffSoft:     {run: ours((*machineRun).shutDown), next: stepOffHard, limit: 5 * time.Minute, opt: always},
	stepOffHard:     {run: ours((*machineRun).off), next: stepSwitched, limit: 15 * time.Minute, opt: always},
	stepRestartSoft: {run: ours((*machineRun).shutDown), next: stepRestartHard, limit: 5 * time.Minute, opt: always},
	stepRestartHard: {run: ours((*machineRun).off), next: stepSwitchOn, limit: 15 * time.Minute, opt: always},
	stepSwitchOn:    {run: (*machineRun).powerOn, next: stepSwitched, limit: 30 * time.Minute},
	stepSuspend:     {run: (*machineRun).suspend, next: stepSwitched, limit: 15 * time.Minute, opt: always},
	stepSwitchFail:  {run: func(*machineRun, context.Context) error { return nil }, next: stepSwitchFailed, opt: always},
}

const (
	isOff            = "power off"
	inspectionHolds  = 30 * time.Minute // for the start of an erase
	powerOffPatience = 5 * time.Minute  // on the way to quarantine
)

// cleanHangs: the engine ends a change of the BIOS only when the machine has started again. Until then it notes an abort
// and refuses every power request, also when the machine is off.
const cleanHangs = "the engine is still in a clean step and switches nothing until that ends. If the machine does not get past its start, switch it off by hand and delete the engine's node of this machine, then release the machine: it gets a new record"

func (r *machineRun) systemPath() string { return "/redfish/v1/Systems/" + r.mc.Identity.SystemID }

func (r *machineRun) sendLogin(ctx context.Context) error {
	if _, err := r.record(ctx); err != nil { // of this machine and this rental
		return err
	}
	bmc, username, password, err := r.login(ctx, r.mc.ID)
	if err != nil {
		return err
	}
	return r.Engine.PatchLogin(ctx, r.mc.NodeUUID, bmc, username, password)
}

// login reads what the operator saved for the BMC of a machine.
func (r *Maintainer) login(ctx context.Context, id string) (bmc, username, password string, err error) {
	var secret string
	if err = r.Store.db.Pool.QueryRow(ctx, `SELECT bmc_address,bmc_username,bmc_secret FROM metal_machines WHERE id=$1`, id).Scan(&bmc, &username, &secret); err != nil {
		return
	}
	if password = r.Decrypt(secret); password == "" || password == secret {
		err = refusal("the saved BMC password cannot be decrypted. Send the engine settings of the machine again")
	}
	return
}

// SendLogin gives the engine the saved login of a rented machine now: the power requests of its customer and of its return
// leave with what the engine holds. Any other machine, and one without a record, gets it with its next preparation.
func (r *Maintainer) SendLogin(ctx context.Context, id string) error {
	l, err := lease(r.Store.db.Pool.QueryRow(ctx, leases+` WHERE machine_id=$1 AND assignment_mode='rental' AND `+activeLease, id))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	mc, err := r.Store.Machine(ctx, id)
	if err != nil {
		return err
	}
	if _, err = r.Engine.Record(ctx, mc.NodeUUID); errors.Is(err, ironic.ErrNoRecord) {
		return nil
	}
	run := &machineRun{Maintainer: r, m: &Maintenance{MachineID: id, LeaseID: l.ID}, mc: mc, l: l}
	err = run.sendLogin(ctx)
	var no refusal
	switch {
	case err == nil:
		return nil
	case errors.As(err, &no):
		return fmt.Errorf("%w: the login is saved, but the engine did not get it: %s", ErrConflict, no)
	}
	r.Log.Warn("metal: the engine did not take the BMC login", "machine", id, "err", err)
	return fmt.Errorf("%w: the login is saved, but the engine did not take it: it does not answer, or is busy with the machine. Send the settings again in a minute", ErrConflict)
}

func (r *machineRun) spec(ctx context.Context) (ironic.NodeSpec, error) {
	n := ironic.NodeSpec{UUID: r.mc.NodeUUID, MachineID: r.mc.ID, SystemID: r.systemPath(), RootDisk: r.mc.RootDisk, MAC: r.mc.Identity.DataMAC, Gateway: r.Network.Gateway}
	var err error
	if n.BMC, n.Username, n.Password, err = r.login(ctx, r.mc.ID); err != nil {
		return n, err
	}
	if r.host != nil {
		a, cidr, gateway, err := r.hostNetwork(r.m.Address)
		if err != nil {
			return n, refusal("the host address no longer fits the management network of the site file")
		}
		n.Address, n.Gateway, n.OffOnly = netip.PrefixFrom(a, cidr.Bits()), gateway, true
		if n.RootDisk == "" {
			n.RootDisk = "-" // NodeSpec requires a value. An inspection does not select a root device.
		}
		return n, nil
	}
	a, err := netip.ParseAddr(r.m.Address)
	if err != nil || !r.Network.CIDR.Contains(a) {
		return n, refusal("the agent address is not in the service network of the site file any more")
	}
	n.Address = netip.PrefixFrom(a, r.Network.CIDR.Bits())
	return n, nil
}

// enroll makes the engine's record, or takes over the one that this machine got before. The UUID was saved first, so
// a record is ours only by that, never by its name.
func (r *machineRun) enroll(ctx context.Context) error {
	want, err := r.spec(ctx)
	if err != nil {
		return err
	}
	n, made, err := r.ensureRecord(ctx, want)
	if err != nil {
		return err
	}
	if n.Instance != "" {
		return refusal("the engine's record of this machine belongs to an installation")
	}
	switch n.Provision {
	case "enroll", "manageable", "available", "clean failed", "inspect failed":
		if n.Pending {
			return waiting("the engine is ending earlier work on this machine")
		}
	case "clean wait", "inspect wait":
		if err := r.Engine.Abort(ctx, n.UUID); err != nil && !errors.Is(err, ironic.ErrRefused) {
			return err
		}
		if n.Provision == "clean wait" {
			return waiting(cleanHangs)
		}
		return waiting("the engine is ending earlier work on this machine")
	case "verifying", "cleaning", "inspecting":
		return waiting("the engine is ending earlier work on this machine")
	default:
		return refuse("the engine's record is in state %q", n.Provision)
	}
	if !made {
		if err := r.Engine.PatchNode(ctx, want); err != nil {
			return err
		}
	}
	return r.ensurePort(ctx, want)
}

// ensureRecord finds the engine's record of this machine by the saved UUID, or makes it.
func (r *machineRun) ensureRecord(ctx context.Context, want ironic.NodeSpec) (n ironic.Record, made bool, err error) {
	n, err = r.Engine.Record(ctx, want.UUID)
	if errors.Is(err, ironic.ErrNoRecord) {
		made = true
		if err = r.Engine.CreateNode(ctx, want); err != nil && !errors.Is(err, ironic.ErrExists) {
			return n, made, err
		}
		n, err = r.Engine.Record(ctx, want.UUID)
		if errors.Is(err, ironic.ErrNoRecord) {
			return n, made, refuse("the engine has another record named metal-%s. Find out whose it is and remove it there", r.mc.ID)
		}
	}
	if err == nil && (n.Name != "metal-"+r.mc.ID || n.Driver != "redfish") {
		err = refusal("the engine's record of this machine has another name or driver")
	}
	return n, made, err
}

// ensurePort is the engine's record of the machine's data card.
func (r *machineRun) ensurePort(ctx context.Context, want ironic.NodeSpec) error {
	id := uuid.NewSHA1(uuid.MustParse(want.UUID), []byte("data port")).String()
	node, mac, err := r.Engine.PortNode(ctx, id)
	if errors.Is(err, ironic.ErrNoRecord) {
		if err = r.Engine.CreatePort(ctx, id, want.UUID, want.MAC); err != nil && !errors.Is(err, ironic.ErrExists) {
			return err
		}
		node, mac, err = r.Engine.PortNode(ctx, id)
		if errors.Is(err, ironic.ErrNoRecord) {
			return refusal("the engine knows the data MAC of this machine from another record. Find out whose it is and remove it there")
		}
	}
	if err != nil {
		return err
	}
	if node != want.UUID || mac != want.MAC {
		return refusal("the engine's port record of this machine has another data MAC or node. Delete the engine's node of this machine, then release the machine: it gets a new record")
	}
	return nil
}

// instance is the only assignment that the engine's record may name.
func (r *machineRun) instance() string {
	if r.m.LeaseID == "" {
		return ""
	}
	return DeliveryInstance(r.l.ID, r.l.Generation)
}

// record reads the engine's node and refuses one that no longer points to this machine, or serves another rental.
func (r *machineRun) record(ctx context.Context) (ironic.Record, error) {
	n, err := r.Engine.Record(ctx, r.mc.NodeUUID)
	if errors.Is(err, ironic.ErrNoRecord) {
		return n, refusal("the engine lost its record of this machine")
	}
	if err != nil {
		return n, err
	}
	return n, r.checkRecord(n)
}

func (r *machineRun) checkRecord(n ironic.Record) error {
	if n.Name != "metal-"+r.mc.ID || n.SystemID != r.systemPath() || n.Instance != "" && n.Instance != r.instance() {
		return refusal("the engine's record of this machine was changed")
	}
	if r.host != nil && (n.Driver != "redfish" || strings.TrimSuffix(n.BMC, "/") != strings.TrimSuffix(r.host.BMCAddress, "/")) {
		return refusal("the engine's record no longer points to the enrolled BMC")
	}
	if r.host != nil && !n.OffOnly {
		return refusal("the engine's record of this machine would let an inspection switch off a running server")
	}
	return nil
}

// manage lets the engine log in to the BMC and read the power state.
func (r *machineRun) manage(ctx context.Context) error {
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	if n.Maintenance {
		switch n.Fault {
		case "clean failure": // set by the engine itself; the operator released the machine
			if err := r.Engine.EndMaintenance(ctx, n.UUID); err != nil {
				return err
			}
			return waiting("the engine is taking the machine out of its own hold")
		case "power failure":
			return waiting("the engine cannot reach the BMC")
		}
		return refusal("somebody put the machine in maintenance at the engine. End that there")
	}
	switch {
	case n.Pending || n.Provision == "verifying":
		return waiting("the engine is logging in to the BMC")
	case n.Provision == "manageable":
		return nil
	case slices.Contains([]string{"enroll", "available", "clean failed", "inspect failed"}, n.Provision):
		if r.host != nil {
			r.m.work.PowerAsked = time.Now().UTC()
		}
		if err := r.again(ctx, 3, "the engine could not log in to the BMC and read the power state. Check the address, the login and the certificate of the BMC"); err != nil {
			return err
		}
		if err := r.Engine.Manage(ctx, n.UUID); err != nil {
			return err
		}
		return waiting("the engine is logging in to the BMC")
	}
	return refuse("the engine's record is in state %q", n.Provision)
}

// idle is the state in which a request may leave: nothing is under way and the machine is off.
func (r *machineRun) idle(ctx context.Context) (ironic.Record, error) {
	n, err := r.record(ctx)
	switch {
	case err != nil:
		return n, err
	case n.Provision != "manageable":
		return n, refuse("the engine's record went to state %q", n.Provision)
	case n.Maintenance || n.Pending:
		return n, waiting("the engine is busy with the machine or cannot reach its BMC")
	case n.Power != isOff:
		return n, waiting("the machine is not off. Switch it off at the machine or its BMC")
	}
	return n, nil
}

func (r *machineRun) port(ctx context.Context) (ServicePort, error) {
	return r.Port(ctx, r.mc, *r.m, func(ctx context.Context) error { _, err := r.idle(ctx); return err })
}

// connect opens the machine's port VM to the service network, always from a closed port and with the machine off. No
// power request leaves here: until an inspection has matched, nobody knows that the BMC belongs to this machine.
func (r *machineRun) connect(ctx context.Context) error {
	if _, err := r.idle(ctx); err != nil {
		return err
	}
	if !r.m.work.Port {
		r.m.work.Port = true
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	p, err := r.port(ctx)
	if err != nil {
		return err
	}
	if err := p.SetStage(ctx, pve.PortClosed); err != nil {
		return err
	}
	if err := p.EnsurePort(ctx); err != nil {
		return err
	}
	return p.SetStage(ctx, pve.PortService)
}

// connected refuses to work through a port that is not as connect left it.
func (r *machineRun) connected(ctx context.Context) error {
	p, err := r.port(ctx)
	if err != nil {
		return err
	}
	o, err := p.Observe(ctx)
	var changed *pve.ConflictError
	if errors.As(err, &changed) {
		return refuse("the port VM of the machine changed: %s", changed)
	}
	if err != nil {
		return err
	}
	if !portUp(o) {
		return refusal("the port VM of the machine is no longer open to the service network")
	}
	return nil
}

func (r *machineRun) inspect(ctx context.Context) error {
	inv, n, err := r.look(ctx)
	if err != nil {
		return err
	}
	w := &r.m.work
	w.Identified, w.Inspected, w.InspectedAt = true, n.Inspected, time.Now().UTC()
	r.m.Disks = map[string]DiskProof{}
	for _, d := range inv.Disks {
		r.m.Disks[d.Serial] = DiskProof{Device: d.Name, SizeBytes: d.Size}
	}
	return nil
}

// verify finds every erased disk again. A disk that dropped out while it was erased ends here, not in stock.
func (r *machineRun) verify(ctx context.Context) error {
	inv, n, err := r.look(ctx)
	if err != nil {
		return err
	}
	if err := r.baseline(ctx, n.UUID); err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, d := range inv.Disks {
		proof := r.m.Disks[d.Serial]
		if proof.EraseRef == "" || proof.SizeBytes != d.Size {
			return refuse("disk %q is not the one that was erased", d.Serial)
		}
		proof.ConfirmedAt = &now
		r.m.Disks[d.Serial] = proof
	}
	return nil
}

// baseline compares boot mode, secure boot and firmware versions with those from before the rental: a tenant has had the
// machine. An operator who releases it from quarantine accepts what it has now.
func (r *machineRun) baseline(ctx context.Context, node string) error {
	now, err := r.Engine.Baseline(ctx, node)
	if err != nil {
		return err
	}
	var before map[string]string
	if err := r.Store.db.Pool.QueryRow(ctx, `SELECT baseline FROM metal_machines WHERE id=$1`, r.mc.ID).Scan(&before); err != nil {
		return err
	}
	if r.m.LeaseID != "" && r.m.EvidenceRef == "" && before != nil && !maps.Equal(before, now) {
		var wrong []string
		for _, k := range slices.Sorted(maps.Keys(before)) {
			if now[k] != before[k] {
				wrong = append(wrong, fmt.Sprintf("%.64s was %.64q and is %.64q", k, before[k], now[k]))
			}
		}
		for _, k := range slices.Sorted(maps.Keys(now)) {
			if _, ok := before[k]; !ok {
				wrong = append(wrong, fmt.Sprintf("%.64s is new", k))
			}
		}
		return refuse("the machine changed during the rental: %s", strings.Join(wrong[:min(len(wrong), 8)], "; "))
	}
	r.m.work.Baseline = now
	return nil
}

// look boots the agent once more and compares what it finds with the enrolled machine.
func (r *machineRun) look(ctx context.Context) (inv ironic.Inventory, n ironic.Record, err error) {
	w := &r.m.work
	if w.Sent == nil {
		if n, err = r.idle(ctx); err != nil {
			return
		}
		if r.host != nil {
			err = r.powerJustRead()
		} else {
			err = r.connected(ctx)
		}
		if err != nil {
			return
		}
		if err = r.ask(ctx, n.Inspected); err != nil {
			return
		}
		if err = r.Engine.Inspect(ctx, n.UUID); err == nil {
			err = waiting("the inspection of the machine")
		}
		return
	}
	if n, err = r.record(ctx); err != nil {
		return
	}
	switch {
	case n.Provision == "inspecting" || n.Provision == "inspect wait":
		err = waiting("the inspection of the machine")
	case n.Provision == "inspect failed":
		what := "the inspection failed"
		if r.host != nil {
			what += ". The engine does not start it while the server is on"
		}
		err = r.failed(ctx, what)
	case n.Provision != "manageable":
		err = refuse("the engine's record went to state %q", n.Provision)
	case n.Pending || n.Maintenance:
		err = waiting("the engine is busy with the machine or cannot reach its BMC")
	case n.Inspected == "" || n.Inspected == w.Mark: // the request never became an inspection
		if err = r.again(ctx, 3, "the engine does not start an inspection"); err == nil {
			err = waiting("the inspection of the machine")
		}
	}
	if err != nil {
		return
	}
	if inv, err = r.Engine.Inventory(ctx, n.UUID); err == nil {
		if r.host != nil {
			err = r.compareHost(inv)
		} else {
			err = r.compare(inv)
		}
	}
	return
}

// compare refuses every difference to the enrolled machine. The system ID is compared in record.
func (r *machineRun) compare(inv ironic.Inventory) error {
	id := r.mc.Identity
	var wrong []string
	if inv.Serial != id.Serial {
		wrong = append(wrong, fmt.Sprintf("the chassis has serial %.64q", inv.Serial))
	}
	if !slices.Contains(inv.MACs, id.DataMAC) {
		wrong = append(wrong, "the data MAC is missing")
	}
	var found []string
	for _, d := range inv.Disks {
		if d.Serial == "" {
			wrong = append(wrong, fmt.Sprintf("disk %.64q shows no serial", d.Name))
		} else if slices.Contains(found, d.Serial) {
			wrong = append(wrong, fmt.Sprintf("disk serial %.64q shows twice", d.Serial))
		} else if !slices.Contains(id.DiskSerials, d.Serial) {
			wrong = append(wrong, fmt.Sprintf("disk %.64q is not enrolled", d.Serial))
		}
		found = append(found, d.Serial)
	}
	for _, s := range id.DiskSerials {
		if !slices.Contains(found, s) {
			wrong = append(wrong, fmt.Sprintf("disk %q is missing", s))
		}
	}
	if len(wrong) > 0 {
		return refuse("the machine is not as enrolled: %s", strings.Join(wrong[:min(len(wrong), 8)], "; "))
	}
	return nil
}

// failed names the entry of the engine's history that says why. Its text stays there: it may quote the BMC.
func (r *machineRun) failed(ctx context.Context, what string) error {
	events, err := r.Engine.History(ctx, r.mc.NodeUUID)
	if err != nil {
		return err
	}
	for _, e := range events {
		if e.Failed() {
			return refuse("%s. Entry %s of the engine's node history has the cause", what, e.ID)
		}
	}
	return refusal(what)
}

// erase overwrites every disk of the machine that was just inspected, and of no other.
func (r *machineRun) erase(ctx context.Context) error {
	w := &r.m.work
	if w.Sent == nil {
		if time.Since(w.InspectedAt) > inspectionHolds {
			return goTo(stepInspect)
		}
		n, err := r.idle(ctx)
		if err != nil {
			return err
		}
		if n.Inspected != w.Inspected {
			return goTo(stepInspect)
		}
		if n.SkipsDisks {
			return refusal("the engine's record tells the erase to leave disks out")
		}
		if err := r.connected(ctx); err != nil {
			return err
		}
		events, err := r.Engine.History(ctx, n.UUID)
		if err != nil {
			return err
		}
		inv, err := r.Engine.Inventory(ctx, n.UUID)
		if err != nil {
			return err
		}
		if err := r.compare(inv); err != nil {
			return err
		}
		if w.Erases >= 3 {
			return refusal("the engine does not confirm that the disks were erased")
		}
		w.Erases++
		mark := ""
		if len(events) > 0 {
			mark = events[0].ID
		}
		if err := r.ask(ctx, mark); err != nil {
			return err
		}
		if err := r.Engine.EraseDisks(ctx, n.UUID); err != nil {
			return err
		}
		return waiting("the erase of every disk")
	}
	end, err := r.cleaned(ctx, "the erase of every disk", "the erase failed")
	if err != nil {
		return err
	}
	if end == nil { // the request got lost, or nothing proves its result. An erase may be repeated.
		return goTo(stepInspect)
	}
	for serial, proof := range r.m.Disks {
		proof.EraseRef, proof.ErasedAt = end.ID, end.At
		r.m.Disks[serial] = proof
	}
	return nil
}

// cleaned follows the clean that this step asked for. nil means that the engine is idle and nothing proves an end: the
// request got lost, or the history no longer reaches back to it.
func (r *machineRun) cleaned(ctx context.Context, what, failure string) (*ironic.Event, error) {
	w := &r.m.work
	n, err := r.record(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case n.Provision == "cleaning" || n.Provision == "clean wait":
		return nil, waiting(what)
	case n.Provision == "clean failed":
		return nil, r.failed(ctx, failure)
	case n.Provision != "manageable":
		return nil, refuse("the engine's record went to state %q", n.Provision)
	case n.Pending || n.Maintenance:
		return nil, waiting("the engine is busy with the machine or cannot reach its BMC")
	}
	events, err := r.Engine.History(ctx, n.UUID)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(events, func(e ironic.Event) bool { return e.ID == w.Mark }) && w.Mark != "" {
		return nil, nil
	}
	var end *ironic.Event
	for _, e := range events {
		if e.ID == w.Mark {
			break
		}
		if e.Failed() {
			return nil, refuse("%s. Entry %s of the engine's node history has the cause", failure, e.ID)
		}
		if e.Type == ironic.ManualCleanEnd && end == nil {
			end = &e
		}
	}
	return end, nil
}

func (r *machineRun) powerOff(ctx context.Context) error {
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	if n.Power == isOff && !n.Switching {
		r.m.work.OffRef = r.ref("bmc_off")
		return nil
	}
	if err := r.Engine.PowerOff(ctx, n.UUID); err != nil {
		return err
	}
	return waiting("the machine to switch off")
}

func (r *machineRun) disconnect(ctx context.Context) error {
	p, err := r.port(ctx)
	if err != nil {
		return err
	}
	if err := p.SetStage(ctx, pve.PortClosed); err != nil {
		return err
	}
	if err := p.Delete(ctx); err != nil {
		return err
	}
	r.m.work.WireRef = r.ref("service_port_deleted")
	return nil
}

// toStock offers the machine again and, for a rental, frees its address and ends its lease in the same transaction.
func (r *machineRun) toStock(ctx context.Context) error {
	s, w := r.Store, r.m.work
	if r.m.LeaseID != "" {
		proof := DeliveryProof{PowerOffRef: w.OffRef, IsolationRef: w.WireRef, WirePolicyRef: w.WireRef, BaselineRef: r.ref("baseline"), SanitizationRefs: map[string]string{}}
		for serial, d := range r.m.Disks {
			proof.SanitizationRefs[serial] = d.EraseRef
		}
		if err := s.finishRentalReturn(ctx, r.l, r.ref("returned"), proof, systemActor); err != nil {
			return err
		}
	} else if err := s.maintenanceExec(ctx, `UPDATE metal_machines SET stock_state='available',stock_reason='' WHERE id=$1 AND stock_state='preparing' AND node_uuid <> ''`, r.m.MachineID); err != nil {
		return err
	}
	return s.maintenanceExec(ctx, `UPDATE metal_machines SET baseline=$2 WHERE id=$1`, r.m.MachineID, w.Baseline)
}

func (r *machineRun) publish(ctx context.Context) error {
	if _, err := r.idle(ctx); err != nil {
		return err
	}
	var proved []string
	for serial, d := range r.m.Disks {
		if d.EraseRef != "" && d.ConfirmedAt != nil {
			proved = append(proved, serial)
		}
	}
	slices.Sort(proved)
	if !slices.Equal(proved, r.mc.Identity.DiskSerials) {
		return refusal("not every disk has a proof of its erase")
	}
	return nil
}

// failOff switches the machine off before anything else, whatever the engine's record says of its power: after a
// failure that record can be wrong. A BMC that no inspection has matched to this machine gets no request.
func (r *machineRun) failOff(ctx context.Context) error {
	w := &r.m.work
	if r.host != nil {
		if !w.Identified {
			r.m.Reason += ". The machine may still be running the inspection system. It was not switched off"
			return nil
		}
		if r.host.State == HostChecking {
			return nil // Checking never sends a power-off request, even after a match.
		}
	}
	if !w.Identified {
		if w.Port { // the engine may have started it for the inspection
			r.m.Reason += ". No inspection has matched this BMC to the machine, so no power request was sent: check that the machine is off"
		}
		return nil
	}
	n, err := r.Engine.Record(ctx, r.mc.NodeUUID)
	if time.Since(r.m.Since) > powerOffPatience {
		if err == nil && n.Provision == "clean wait" {
			r.m.Reason += ". The machine was not switched off: " + cleanHangs
		} else {
			r.m.Reason += ". The machine was not confirmed off: switch it off by hand"
		}
		return nil
	}
	switch {
	case err != nil:
		return err
	case n.SystemID != r.systemPath() || r.host != nil && r.checkRecord(n) != nil:
		r.m.Reason += ". The engine's record points to another machine, so this one was not switched off"
		return nil
	case w.Sent != nil && n.Power == isOff && !n.Switching:
		return nil
	case n.Provision == "clean wait" && w.Tries == 0: // it takes a power request only after the clean
		if err := r.Engine.Abort(ctx, n.UUID); err != nil {
			return err
		}
		w.Tries++
		if err := r.save(ctx); err != nil {
			return err
		}
		return waiting("the engine to end its clean")
	case n.Provision == "clean wait" || n.Provision == "cleaning":
		return waiting("the engine to end its clean")
	}
	// A resumed installation may have stopped because the server or a disk now belongs to a member.
	if r.host != nil && (r.host.Found == nil || r.checkHostMembers(ctx, *r.host, hostDiskSerials(r.host.Found.Disks)) != nil) {
		r.m.Reason += ". Cluster membership could not be ruled out. Power was left alone"
		return nil
	}
	if err := r.Engine.PowerOff(ctx, n.UUID); err != nil {
		return err
	}
	if w.Sent == nil { // once the engine took it: only then does its record count
		if err := r.ask(ctx, ""); err != nil {
			return err
		}
	}
	return waiting("the machine to switch off")
}

// failPort takes the wire away and goes on until that is proved. The machine and its addresses stay held.
func (r *machineRun) failPort(ctx context.Context) error { return r.isolate(ctx) }
