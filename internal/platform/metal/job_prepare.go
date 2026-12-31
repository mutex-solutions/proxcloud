package metal

import (
	"context"
	"errors"
	"fmt"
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
	stepEnroll:     {(*machineRun).enroll, stepManage, 45 * time.Minute}, // earlier work of the engine may have to end first
	stepManage:     {(*machineRun).manage, stepConnect, 15 * time.Minute},
	stepConnect:    {(*machineRun).connect, stepInspect, 30 * time.Minute},
	stepInspect:    {(*machineRun).inspect, stepErase, 90 * time.Minute},
	stepErase:      {(*machineRun).erase, stepVerify, 7 * 24 * time.Hour}, // big disks without secure erase take days
	stepVerify:     {(*machineRun).verify, stepOff, 90 * time.Minute},
	stepOff:        {(*machineRun).powerOff, stepDisconnect, 15 * time.Minute},
	stepDisconnect: {(*machineRun).disconnect, stepPublish, 30 * time.Minute},
	stepPublish:    {(*machineRun).publish, stepAvailable, 15 * time.Minute},
	stepFailOff:    {(*machineRun).failOff, stepFailPort, 0},
	stepFailPort:   {(*machineRun).failPort, stepQuarantined, 0},
}

const (
	isOff            = "power off"
	inspectionHolds  = 30 * time.Minute // for the start of an erase
	powerOffPatience = 5 * time.Minute  // on the way to quarantine
)

func (r *machineRun) systemPath() string { return "/redfish/v1/Systems/" + r.mc.Identity.SystemID }

func (r *machineRun) spec(ctx context.Context) (ironic.NodeSpec, error) {
	n := ironic.NodeSpec{UUID: r.mc.NodeUUID, MachineID: r.mc.ID, SystemID: r.systemPath(), RootDisk: r.mc.RootDisk, MAC: r.mc.Identity.DataMAC, Gateway: r.Network.Gateway}
	var secret string
	if err := r.Store.db.Pool.QueryRow(ctx, `SELECT bmc_address,bmc_username,bmc_secret FROM metal_machines WHERE id=$1`, r.mc.ID).Scan(&n.BMC, &n.Username, &secret); err != nil {
		return n, err
	}
	if n.Password = r.Decrypt(secret); n.Password == "" || n.Password == secret {
		return n, refusal("the saved BMC password cannot be decrypted. Send the engine settings of the machine again")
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
	n, err := r.Engine.Record(ctx, want.UUID)
	made := false
	if errors.Is(err, ironic.ErrNoRecord) {
		made = true
		err = r.Engine.CreateNode(ctx, want)
		if err != nil && !errors.Is(err, ironic.ErrExists) {
			return err
		}
		n, err = r.Engine.Record(ctx, want.UUID)
		if errors.Is(err, ironic.ErrNoRecord) {
			return refuse("the engine has another record named metal-%s. Find out whose it is and remove it there", r.mc.ID)
		}
	}
	if err != nil {
		return err
	}
	if n.Name != "metal-"+r.mc.ID || n.Driver != "redfish" || n.Assigned {
		return refusal("the engine's record of this machine has another name or driver, or belongs to an installation")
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
	id := uuid.NewSHA1(uuid.MustParse(n.UUID), []byte("data port")).String()
	node, mac, err := r.Engine.PortNode(ctx, id)
	if errors.Is(err, ironic.ErrNoRecord) {
		if err = r.Engine.CreatePort(ctx, id, n.UUID, want.MAC); err != nil && !errors.Is(err, ironic.ErrExists) {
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
	if node != n.UUID || mac != want.MAC {
		return refusal("the engine's port record of this machine was changed")
	}
	return nil
}

// record reads the engine's node and refuses one that no longer points to this machine.
func (r *machineRun) record(ctx context.Context) (ironic.Record, error) {
	n, err := r.Engine.Record(ctx, r.mc.NodeUUID)
	if errors.Is(err, ironic.ErrNoRecord) {
		return n, refusal("the engine lost its record of this machine")
	}
	if err != nil {
		return n, err
	}
	if n.Name != "metal-"+r.mc.ID || n.SystemID != r.systemPath() || n.Assigned {
		return n, refusal("the engine's record of this machine was changed")
	}
	return n, nil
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
	inv, _, err := r.look(ctx)
	if err != nil {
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

// look boots the agent once more and compares what it finds with the enrolled machine.
func (r *machineRun) look(ctx context.Context) (inv ironic.Inventory, n ironic.Record, err error) {
	w := &r.m.work
	if w.Sent == nil {
		if n, err = r.idle(ctx); err != nil {
			return
		}
		if err = r.connected(ctx); err != nil {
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
		err = r.failed(ctx, "the inspection failed")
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
		err = r.compare(inv)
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
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	switch {
	case n.Provision == "cleaning" || n.Provision == "clean wait":
		return waiting("the erase of every disk")
	case n.Provision == "clean failed":
		return r.failed(ctx, "the erase failed")
	case n.Provision != "manageable":
		return refuse("the engine's record went to state %q", n.Provision)
	case n.Pending || n.Maintenance:
		return waiting("the engine is busy with the machine or cannot reach its BMC")
	}
	events, err := r.Engine.History(ctx, n.UUID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(events, func(e ironic.Event) bool { return e.ID == w.Mark }) && w.Mark != "" {
		return goTo(stepInspect) // the history no longer reaches back to the request: erase again
	}
	var end *ironic.Event
	for _, e := range events {
		if e.ID == w.Mark {
			break
		}
		if e.Failed() {
			return refuse("the erase failed. Entry %s of the engine's node history has the cause", e.ID)
		}
		if e.Type == ironic.ManualCleanEnd && end == nil {
			end = &e
		}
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

func (r *machineRun) powerOff(ctx context.Context) error {
	n, err := r.record(ctx)
	if err != nil {
		return err
	}
	if n.Power == isOff && !n.Switching {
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
	return p.Delete(ctx)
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
	if !r.m.work.Identified {
		if r.m.work.Port { // the engine may have started it for the inspection
			r.m.Reason += ". No inspection has matched this BMC to the machine, so no power request was sent: check that the machine is off"
		}
		return nil
	}
	if time.Since(r.m.Since) > powerOffPatience {
		r.m.Reason += ". The machine was not confirmed off: switch it off by hand"
		return nil
	}
	if r.m.work.Sent == nil {
		if err := r.ask(ctx, ""); err != nil {
			return err
		}
	} else {
		n, err := r.Engine.Record(ctx, r.mc.NodeUUID)
		if err != nil {
			return err
		}
		if n.SystemID != r.systemPath() {
			r.m.Reason += ". The engine's record points to another machine, so this one was not switched off"
			return nil
		}
		if n.Power == isOff && !n.Switching {
			return nil
		}
	}
	if err := r.Engine.PowerOff(ctx, r.mc.NodeUUID); err != nil {
		return err
	}
	return waiting("the machine to switch off")
}

// failPort takes the wire away and goes on until that is proved. The machine and its agent address stay held.
func (r *machineRun) failPort(ctx context.Context) error {
	if !r.m.work.Port {
		return nil
	}
	return r.disconnect(ctx)
}
