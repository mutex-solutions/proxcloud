package metal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The BIOS of a machine in stock. Nothing here chooses a value: an operator names a recorded profile, or asks for the
// values that were there before the first change. Every write is one clean step of the engine with the differing names
// only, between two readings of all attributes. No factory reset and no firmware.
const (
	stepBIOSEnroll  = "bios_enroll"
	stepBIOSManage  = "bios_manage"
	stepBIOSConnect = "bios_connect"
	stepBIOSInspect = "bios_inspect"
	stepBIOSPlan    = "bios_plan" // also a step of every preparation: it reads the BIOS and restores an applied profile
	stepBIOSApply   = "bios_apply"
	stepBIOSBoot    = "bios_boot"
	stepBIOSVerify  = "bios_verify"
)

func init() {
	maps.Copy(machineSteps, map[string]machineStep{
		stepBIOSEnroll:  {run: (*machineRun).enroll, next: stepBIOSManage, limit: 45 * time.Minute},
		stepBIOSManage:  {run: (*machineRun).manage, next: stepBIOSConnect, limit: 15 * time.Minute},
		stepBIOSConnect: {run: (*machineRun).connect, next: stepBIOSInspect, limit: 30 * time.Minute},
		stepBIOSInspect: {run: (*machineRun).biosInspect, next: stepBIOSPlan, limit: 90 * time.Minute},
		stepBIOSPlan:    {run: (*machineRun).biosPlan, next: stepBIOSApply, limit: 30 * time.Minute},
		// Our own end: a BMC that reports the progress of a boot keeps the engine's timer from running out.
		stepBIOSApply:  {run: (*machineRun).biosApply, next: stepBIOSBoot, limit: 45 * time.Minute},
		stepBIOSBoot:   {run: (*machineRun).biosInspect, next: stepBIOSVerify, limit: 90 * time.Minute},
		stepBIOSVerify: {run: (*machineRun).biosVerify, next: stepOff, limit: 30 * time.Minute},
	})
}

const biosSchema = `
CREATE TABLE IF NOT EXISTS metal_bios (
  machine_id text PRIMARY KEY REFERENCES metal_machines(id),
  hardware jsonb, reading jsonb, read_at timestamptz, as_found jsonb, profile jsonb
);
CREATE TABLE IF NOT EXISTS metal_bios_changes (
  generation bigint PRIMARY KEY REFERENCES metal_maintenance(generation),
  machine_id text NOT NULL REFERENCES metal_machines(id), change jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS metal_bios_changes_machine ON metal_bios_changes (machine_id,generation DESC);`

const (
	biosApplied  = "apply"
	biosReverted = "revert"
	biosRestored = "restore" // of the applied profile, after a return or a release from quarantine
)

// AppliedProfile is a frozen copy of what was asked for.
type AppliedProfile struct {
	Name     string            `json:"name"`
	Version  int               `json:"version"`
	Settings map[string]string `json:"settings"`
}

// biosOrder is an operator's request. Without a profile it reverts.
type biosOrder struct {
	Profile *GPUProfile `json:"profile,omitempty"`
}

func (o *biosOrder) same(b *biosOrder) bool {
	return b != nil && (o.Profile == nil) == (b.Profile == nil) &&
		(o.Profile == nil || o.Profile.Name == b.Profile.Name && o.Profile.Version == b.Profile.Version)
}

// BIOSReading holds the attributes of one reading by name.
type BIOSReading map[string]ironic.BIOSSetting

// ObservedCard is a card on the PCI bus. The agent knows neither its serial nor its firmware.
type ObservedCard struct {
	PCIID string `json:"pci_id"`
	Bus   string `json:"bus"`
	NUMA  *int   `json:"numa,omitempty"`
	// Display: it may be the graphics of the board itself. Then the operator leaves it out of the inventory.
	Display bool `json:"display,omitempty"`
}

// ObservedHardware is a draft of the inventory, in the characters that an inventory allows. Empty is unknown; nil cards
// are unknown too.
type ObservedHardware struct {
	Manufacturer string         `json:"manufacturer"`
	Model        string         `json:"model"`
	BIOSVersion  string         `json:"bios_version"`
	CPUModel     string         `json:"cpu_model"`
	Sockets      int            `json:"sockets"`
	Cards        []ObservedCard `json:"cards"`
}

// BIOSChange is the evidence of one change: all attributes before and after it.
type BIOSChange struct {
	Generation  int64             `json:"generation"`
	Action      string            `json:"action"`
	Profile     string            `json:"profile,omitempty"`
	Version     int               `json:"version,omitempty"`
	EvidenceRef string            `json:"evidence_ref,omitempty"`
	RequestedBy string            `json:"requested_by"`
	Settings    map[string]string `json:"settings"` // that were written
	Before      BIOSReading       `json:"before"`
	After       BIOSReading       `json:"after,omitempty"`
	Moved       []string          `json:"moved,omitempty"` // attributes that are not as expected after the change
	StartedAt   time.Time         `json:"started_at"`
	VerifiedAt  *time.Time        `json:"verified_at,omitempty"` // nil: under way or failed
}

// BIOSState is what the portal knows of the BIOS of a machine.
type BIOSState struct {
	MachineID string            `json:"machine_id"`
	Inventory string            `json:"inventory"` // recorded, needs_operator_data
	Hardware  *ObservedHardware `json:"hardware,omitempty"`
	ReadAt    *time.Time        `json:"read_at,omitempty"`
	Reading   BIOSReading       `json:"attributes,omitempty"`
	AsFound   BIOSReading       `json:"as_found,omitempty"` // before the first change of the portal
	Profile   *AppliedProfile   `json:"profile,omitempty"`
	Changes   []BIOSChange      `json:"changes,omitempty"` // the newest first
}

const biosRows = `SELECT machine_id,hardware,reading,read_at,as_found,profile FROM metal_bios WHERE machine_id=$1`

func scanBIOS(row row) (b BIOSState, err error) {
	err = row.Scan(&b.MachineID, &b.Hardware, &b.Reading, &b.ReadAt, &b.AsFound, &b.Profile)
	return b, rowError(err)
}

// BIOS answers ErrNotFound for a machine whose BIOS was never read.
func (s *Store) BIOS(ctx context.Context, id string) (BIOSState, error) {
	b, err := scanBIOS(s.db.Pool.QueryRow(ctx, biosRows, id))
	if err != nil {
		return b, err
	}
	b.Inventory = "recorded"
	if _, err := s.GPUInventoryReceipt(ctx, id); errors.Is(err, ErrNotFound) {
		b.Inventory = "needs_operator_data"
	} else if err != nil {
		return b, err
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT change FROM metal_bios_changes WHERE machine_id=$1 ORDER BY generation DESC LIMIT 10`, id)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		var c BIOSChange
		if err := rows.Scan(&c); err != nil {
			return b, err
		}
		b.Changes = append(b.Changes, c)
	}
	return b, rows.Err()
}

// BIOSRequest names a recorded profile. A revert has none.
type BIOSRequest struct {
	Profile     string `json:"profile"`
	Version     int    `json:"version"`
	EvidenceRef string `json:"evidence_ref"`
	Confirm     bool   `json:"confirm"`
}

type BIOSDifference struct {
	Current string `json:"current"`
	Wanted  string `json:"wanted"`
}

// BIOSPlan answers a request: the differences alone, or with the work that was started for them.
type BIOSPlan struct {
	Action      string                    `json:"action"`
	Profile     string                    `json:"profile,omitempty"`
	Version     int                       `json:"version,omitempty"`
	ReadAt      *time.Time                `json:"read_at,omitempty"`
	Differences map[string]BIOSDifference `json:"differences"`
	Maintenance *Maintenance              `json:"maintenance,omitempty"`
}

// ChangeBIOS compares, and with confirm starts the change of a machine in stock. A repeat of a confirmed request answers
// the same work.
func (r *Maintainer) ChangeBIOS(ctx context.Context, id string, in BIOSRequest, actor string) (BIOSPlan, bool, error) {
	return r.changeBIOS(ctx, id, in, actor, false)
}

// RevertBIOS does the same with the values from before the portal's first change. It also releases a quarantined machine.
func (r *Maintainer) RevertBIOS(ctx context.Context, id string, in BIOSRequest, actor string) (BIOSPlan, bool, error) {
	return r.changeBIOS(ctx, id, in, actor, true)
}

func (r *Maintainer) changeBIOS(ctx context.Context, id string, in BIOSRequest, actor string, revert bool) (out BIOSPlan, created bool, err error) {
	if !validID(id) || actor == "" || (in.Confirm || in.EvidenceRef != "") && !validID(in.EvidenceRef) || revert && (in.Profile != "" || in.Version != 0) || !revert && (!validID(in.Profile) || in.Version < 1) {
		return out, false, ErrInvalid
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return out, false, err
	}
	s, order := r.Store, &biosOrder{}
	if !revert {
		p, err := s.GPUProfile(ctx, in.Profile, in.Version)
		if err != nil {
			return out, false, err
		}
		order.Profile = &p.Data
	}
	if in.Confirm {
		m, err := s.Machine(ctx, id)
		if err != nil {
			return out, false, err
		}
		if m.StockState != StockPreparing {
			if err := r.Qualified(ctx, m); err != nil {
				return out, false, err
			}
		}
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		m, err := machine(tx.QueryRow(ctx, machines+` WHERE id=$1 AND identity->>'site'=$2 FOR UPDATE`, id, r.Wiring.Site))
		if err != nil {
			return err
		}
		last, err := scanMaintenance(tx.QueryRow(ctx, maintenances+` WHERE machine_id=$1 ORDER BY generation DESC LIMIT 1`, id))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		out = BIOSPlan{Action: order.action(), Profile: in.Profile, Version: in.Version, Differences: map[string]BIOSDifference{}}
		if in.Confirm && m.StockState != StockQuarantined && order.same(last.work.BIOS) && last.EvidenceRef == in.EvidenceRef {
			out.Maintenance = &last
			return nil
		}
		var leased bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_leases WHERE machine_id=$1 AND `+activeLease+`)`, id).Scan(&leased); err != nil {
			return err
		}
		// A failed change or restore ends in quarantine. The way back out of it is the revert, with every step of a
		// release and its erase.
		start := Maintenance{MachineID: id, EvidenceRef: in.EvidenceRef, StartedBy: actor, Progress: Progress{Step: stepBIOSEnroll, Disks: last.Disks}, work: maintenanceWork{BIOS: order}}
		if revert && m.StockState == StockQuarantined {
			if last.EndedAt != nil {
				last = Maintenance{}
			}
			if err := releasable(ctx, tx, m, last); err != nil {
				return err
			}
			start.Progress = Progress{Step: stepEnroll}
		} else if m.StockState != StockAvailable || leased {
			return fmt.Errorf("%w: only the BIOS of a machine in stock can be changed, this one is %s", ErrConflict, m.StockState)
		}
		b, err := scanBIOS(tx.QueryRow(ctx, biosRows, id))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		i, err := gpuRecord[GPUInventory](tx.QueryRow(ctx, inventorySQL, id))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		diff, why := order.differences(b, i.Data)
		if why != "" {
			return fmt.Errorf("%w: %s", ErrConflict, why)
		}
		out.ReadAt = b.ReadAt
		for name, v := range diff {
			out.Differences[name] = BIOSDifference{b.Reading.value(name), v}
		}
		if !in.Confirm {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_machines SET stock_state=$2,stock_reason='' WHERE id=$1`, id, StockPreparing); err != nil {
			return err
		}
		// The disks of stock stay erased: no project gets the machine in between. The proofs go over to this maintenance,
		// whose inspections must find the same disks again.
		held, err := s.hold(ctx, tx, r.Jobs, r.Wiring, r.Network, start)
		out.Maintenance, created = &held, err == nil
		return err
	})
	if err != nil {
		return BIOSPlan{}, false, writeError(err)
	}
	return out, created, nil
}

func (o *biosOrder) action() string {
	switch {
	case o == nil:
		return biosRestored
	case o.Profile == nil:
		return biosReverted
	}
	return biosApplied
}

// differences are the values to write so that the machine has what was ordered, or the reason why nothing may be written.
// Without an order that is what was applied before.
func (o *biosOrder) differences(b BIOSState, i GPUInventory) (map[string]string, string) {
	if len(b.Reading) == 0 {
		return nil, "the BMC of this machine shows no BIOS attributes"
	}
	switch o.action() {
	case biosRestored:
		return b.Reading.differences(b.Profile.Settings)
	case biosReverted:
		if b.AsFound == nil {
			return nil, "the portal has never changed the BIOS of this machine"
		}
		want := map[string]string{}
		for name, was := range b.AsFound {
			// What the BIOS no longer has, or lets nobody write, cannot be brought back.
			if now := b.Reading[name]; now.Type != "" && !now.ReadOnly && was.Value != nil {
				want[name] = *was.Value
			}
		}
		return b.Reading.differences(want)
	}
	p := *o.Profile
	if i.Cards == nil {
		return nil, "the hardware record of this machine is not complete. Add what the agent does not report to the draft and record it as its GPU inventory"
	}
	if b.Hardware == nil || b.Hardware.Cards == nil || b.Hardware.BIOSVersion == "" {
		return nil, "the agent did not report the BIOS version or the PCI devices of this machine"
	}
	if wrong := b.Hardware.differs(i); wrong != "" {
		return nil, wrong
	}
	platform := i.Platform
	platform.BIOSVersion = b.Hardware.BIOSVersion // of today. The inventory keeps the one it was recorded with.
	if p.Platform != platform {
		return nil, "the profile is for another platform or BIOS version"
	}
	if !p.fits(i.Cards) {
		return nil, "the profile is for another set of cards"
	}
	return b.Reading.differences(p.Settings)
}

func (r BIOSReading) value(name string) string {
	if v := r[name].Value; v != nil {
		return *v
	}
	return ""
}

func (r BIOSReading) differences(want map[string]string) (map[string]string, string) {
	out, wrong := map[string]string{}, []string{}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		s, known := r[name]
		if known && s.Value != nil && normal(s, *s.Value) == normal(s, want[name]) {
			continue
		}
		switch {
		case !known || s.Type == "":
			wrong = append(wrong, fmt.Sprintf("%.64q is not in the machine's registry", name))
		case s.ReadOnly:
			wrong = append(wrong, fmt.Sprintf("%.64q is read-only", name))
		case !allowed(s, want[name]):
			wrong = append(wrong, fmt.Sprintf("%.64q does not allow %.64q", name, want[name]))
		}
		out[name] = want[name]
	}
	if len(wrong) > 0 {
		return nil, "the BIOS cannot be set: " + strings.Join(wrong[:min(len(wrong), 8)], "; ")
	}
	return out, ""
}

// normal makes two spellings of a value equal. The engine stores every value as text.
func normal(s ironic.BIOSSetting, v string) string {
	switch s.Type {
	case "Boolean":
		return strings.ToLower(v)
	case "Integer":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return strconv.FormatInt(n, 10)
		}
	}
	return v
}

func allowed(s ironic.BIOSSetting, v string) bool {
	within := func(n int64, lower, upper *int64) bool {
		return (lower == nil || n >= *lower) && (upper == nil || n <= *upper)
	}
	switch s.Type {
	case "Enumeration":
		return slices.Contains(s.Allowed, v)
	case "Boolean":
		return finite(strings.ToLower(v), "true", "false")
	case "Integer":
		n, err := strconv.ParseInt(v, 10, 64)
		return err == nil && within(n, s.Lower, s.Upper)
	case "String":
		return within(int64(len(v)), s.MinLength, s.MaxLength)
	}
	return false
}

// moved are the attributes that are not as before the change plus the change itself. A read-only one is a display: the
// machine may show another clock or memory speed without anybody having set it.
func (r BIOSReading) moved(before BIOSReading, settings map[string]string) []string {
	var out []string
	for name, s := range r {
		want := before[name].Value
		if v, ok := settings[name]; ok {
			want = &v
		}
		if !s.ReadOnly && ((s.Value == nil) != (want == nil) || want != nil && normal(s, *s.Value) != normal(s, *want)) {
			out = append(out, name)
		}
	}
	for name, s := range before {
		if _, ok := r[name]; !ok && !s.ReadOnly {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// differs names what the agent saw otherwise than recorded. What it did not report is no difference.
func (h ObservedHardware) differs(i GPUInventory) string {
	switch p := i.Platform; {
	case h.Manufacturer != "" && h.Manufacturer != p.Manufacturer:
		return fmt.Sprintf("the agent reports manufacturer %q, not %q", h.Manufacturer, p.Manufacturer)
	case h.Model != "" && h.Model != p.Model:
		return fmt.Sprintf("the agent reports model %q, not %q", h.Model, p.Model)
	case h.Sockets != 0 && h.Sockets != p.Sockets:
		return fmt.Sprintf("the agent reports %d sockets, not %d", h.Sockets, p.Sockets)
	}
	if h.Cards == nil {
		return ""
	}
	for _, c := range i.Cards {
		if !slices.ContainsFunc(h.Cards, func(o ObservedCard) bool { return o.PCIID == c.PCIID && o.Bus == c.Bus }) {
			return fmt.Sprintf("the agent does not see card %s at %s", c.PCIID, c.Bus)
		}
	}
	for _, o := range h.Cards {
		if !o.Display && !slices.ContainsFunc(i.Cards, func(c GPUCard) bool { return o.PCIID == c.PCIID && o.Bus == c.Bus }) {
			return fmt.Sprintf("the agent sees card %s at %s, which is not in the inventory", o.PCIID, o.Bus)
		}
	}
	return ""
}

var notInID = regexp.MustCompile(`[^A-Za-z0-9_.:-]+`)

// asID writes a name of the maker in the characters of an identifier: "Dell Inc." is Dell-Inc.
func asID(s string) string {
	s = strings.TrimLeft(notInID.ReplaceAllString(s, "-"), "_.:-")
	return strings.TrimRight(s[:min(len(s), 128)], "-")
}

// The graphics of a BMC or a virtual machine (ASPEED, Matrox, Huawei, QEMU, Cirrus, Red Hat, VMware).
var consoles = []string{"1a03", "102b", "19e5", "1234", "1013", "1b36", "1af4", "15ad"}

// isCard takes every accelerator and every display controller that is not a known console. An unknown one counts as a
// card: only the operator can say that such a machine has none.
func isCard(d ironic.PCIDevice) bool {
	return strings.HasPrefix(d.Class, "12") || strings.HasPrefix(d.Class, "03") && !slices.Contains(consoles, d.Vendor)
}

func observe(h ironic.Hardware) ObservedHardware {
	out := ObservedHardware{Manufacturer: asID(h.Manufacturer), Model: asID(h.Model), BIOSVersion: asID(h.BIOSVersion), CPUModel: asID(h.CPU), Sockets: h.Sockets}
	if len(h.PCI) > 0 { // no machine has none
		out.Cards = []ObservedCard{}
	}
	for _, d := range h.PCI {
		if isCard(d) {
			out.Cards = append(out.Cards, ObservedCard{d.Vendor + ":" + d.Device, d.Bus, d.NUMA, strings.HasPrefix(d.Class, "0300")})
		}
	}
	slices.SortFunc(out.Cards, func(a, b ObservedCard) int { return strings.Compare(a.Bus, b.Bus) })
	return out
}

// biosInspect finds the machine and its erased disks again, before and after a change. After it, this also proves that
// the machine still starts.
func (r *machineRun) biosInspect(ctx context.Context) error {
	if err := r.verify(ctx); err != nil {
		return err
	}
	r.m.work.Identified = true
	return nil
}

// readBIOS makes the engine read all attributes from the BMC now, and saves them with the hardware of the last inspection.
func (r *machineRun) readBIOS(ctx context.Context, fresh bool) (BIOSReading, ObservedHardware, error) {
	var h ObservedHardware
	if fresh {
		if err := r.configure(ctx, "the reading of the BIOS", "the engine could not read the BIOS", nil); err != nil {
			return nil, h, err
		}
	}
	list, err := r.Engine.BIOS(ctx, r.mc.NodeUUID)
	if err != nil {
		return nil, h, err
	}
	seen, err := r.Engine.Hardware(ctx, r.mc.NodeUUID)
	if err != nil {
		return nil, h, err
	}
	h = observe(seen)
	now := BIOSReading{}
	for _, s := range list {
		now[s.Name] = s
	}
	return now, h, r.Jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error {
		return r.Store.maintenanceExec(ctx, `INSERT INTO metal_bios(machine_id,hardware,reading,read_at) VALUES ($1,$2,$3,clock_timestamp())
ON CONFLICT (machine_id) DO UPDATE SET hardware=EXCLUDED.hardware,reading=EXCLUDED.reading,read_at=EXCLUDED.read_at`, r.mc.ID, h, now)
	})
}

// configure sends one clean step and follows it to its end.
func (r *machineRun) configure(ctx context.Context, what, failure string, settings map[string]string) error {
	if r.m.work.Sent == nil {
		n, err := r.idle(ctx)
		if err != nil {
			return err
		}
		if err := r.connected(ctx); err != nil {
			return err
		}
		events, err := r.Engine.History(ctx, n.UUID)
		if err != nil {
			return err
		}
		mark := ""
		if len(events) > 0 {
			mark = events[0].ID
		}
		if err := r.ask(ctx, mark); err != nil {
			return err
		}
		if err := r.Engine.ConfigureBIOS(ctx, n.UUID, settings); err != nil {
			return err
		}
		return waiting(what)
	}
	end, err := r.cleaned(ctx, what, failure)
	if err != nil || end != nil {
		return err
	}
	// Lost, or its end is unknown. The engine writes nothing when the values are there already.
	if err := r.again(ctx, 3, "the engine does not confirm "+what); err != nil {
		return err
	}
	return waiting(what)
}

// biosPlan reads the BIOS and decides what to write. In a preparation without an applied profile it only reads: the
// engine renewed its copy at the end of the erase, and a BMC without BIOS attributes is no fault.
func (r *machineRun) biosPlan(ctx context.Context) error {
	order := r.m.work.BIOS
	b, err := scanBIOS(r.Store.db.Pool.QueryRow(ctx, biosRows, r.mc.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	change := order != nil || b.Profile != nil
	now, seen, err := r.readBIOS(ctx, change)
	if err != nil {
		return err
	}
	if err := r.recordNoCards(ctx, seen); err != nil {
		return err
	}
	if !change {
		return goTo(stepOff)
	}
	i, err := r.Store.GPUInventoryReceipt(ctx, r.mc.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	b.Reading, b.Hardware = now, &seen
	diff, why := order.differences(b, i.Data)
	if why != "" {
		return refusal(why)
	}
	if order == nil && len(diff) == 0 {
		return goTo(stepOff)
	}
	c := BIOSChange{Generation: r.m.Generation, Action: order.action(), EvidenceRef: r.m.EvidenceRef, RequestedBy: r.m.StartedBy, Settings: diff, Before: now, StartedAt: time.Now().UTC()}
	switch {
	case order == nil:
		c.Profile, c.Version = b.Profile.Name, b.Profile.Version
	case order.Profile != nil:
		c.Profile, c.Version = order.Profile.Name, order.Profile.Version
	}
	if len(diff) == 0 {
		if err := r.biosDone(ctx, c, now); err != nil {
			return err
		}
		return goTo(stepOff)
	}
	return r.saveChange(ctx, c)
}

// saveChange is called before the first write of a change, right after the reading, and again with its result. The first
// reading of all stays: a revert goes back to it.
func (r *machineRun) saveChange(ctx context.Context, c BIOSChange) error {
	return r.Jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error {
		if err := r.Store.maintenanceExec(ctx, `INSERT INTO metal_bios_changes(generation,machine_id,change) VALUES ($1,$2,$3)
ON CONFLICT (generation) DO UPDATE SET change=EXCLUDED.change`, c.Generation, r.mc.ID, c); err != nil {
			return err
		}
		if err := r.Store.maintenanceExec(ctx, `UPDATE metal_bios SET as_found=COALESCE(as_found,reading) WHERE machine_id=$1`, r.mc.ID); err != nil {
			return err
		}
		if c.VerifiedAt == nil || c.Action == biosRestored {
			return nil
		}
		var applied *AppliedProfile
		if p := r.m.work.BIOS.Profile; p != nil {
			applied = &AppliedProfile{p.Name, p.Version, p.Settings}
		}
		return r.Store.maintenanceExec(ctx, `UPDATE metal_bios SET profile=$2 WHERE machine_id=$1`, r.mc.ID, applied)
	})
}

// biosDone saves the change as verified. From then on every preparation of the machine restores the applied profile.
func (r *machineRun) biosDone(ctx context.Context, c BIOSChange, after BIOSReading) error {
	at := time.Now().UTC()
	c.After, c.VerifiedAt = after, &at
	return r.saveChange(ctx, c)
}

func (r *machineRun) change(ctx context.Context) (c BIOSChange, err error) {
	err = r.Store.db.Pool.QueryRow(ctx, `SELECT change FROM metal_bios_changes WHERE generation=$1`, r.m.Generation).Scan(&c)
	return c, err
}

func (r *machineRun) biosApply(ctx context.Context) error {
	c, err := r.change(ctx)
	if err != nil {
		return err
	}
	return r.configure(ctx, "the change of the BIOS", "the change of the BIOS failed", c.Settings)
}

// biosVerify compares every attribute that can be set, also those that nobody named, and the cards.
func (r *machineRun) biosVerify(ctx context.Context) error {
	c, err := r.change(ctx)
	if err != nil {
		return err
	}
	i, err := r.Store.GPUInventoryReceipt(ctx, r.mc.ID)
	if err != nil {
		return err
	}
	now, seen, err := r.readBIOS(ctx, true)
	if err != nil {
		return err
	}
	wrong := seen.differs(i.Data)
	if c.Moved = now.moved(c.Before, c.Settings); len(c.Moved) > 0 {
		wrong = "these attributes are not as expected: " + strings.Join(c.Moved[:min(len(c.Moved), 8)], ", ")
	}
	if wrong == "" {
		return r.biosDone(ctx, c, now)
	}
	c.After = now
	if err := r.saveChange(ctx, c); err != nil {
		return err
	}
	return refuse("after the change of the BIOS %s", wrong)
}

// recordNoCards records the inventory of a machine in which the agent found no card. Everything in it was observed: with
// cards, or without a number of sockets, the draft waits for the operator.
func (r *machineRun) recordNoCards(ctx context.Context, h ObservedHardware) error {
	if h.Cards == nil || len(h.Cards) > 0 {
		return nil
	}
	_, _, err := r.Store.RecordGPUInventory(ctx, r.mc.ID, GPUInventory{Identity: r.mc.Identity, Cards: []GPUCard{}, BIOSInterface: "unknown", EvidenceRef: fmt.Sprintf("job-%d.inventory", r.m.Generation),
		Platform: GPUPlatform{Manufacturer: h.Manufacturer, Model: h.Model, BIOSVersion: h.BIOSVersion, Sockets: h.Sockets}}, r.m.StartedBy)
	if errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) { // there is a record, a lease that is ending, or not enough data
		return nil
	}
	return err
}
