package billingresource

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// FunctionProvider maps a FUNCTION row (internal/platform/project, functionRowData) to "function" BillingResources:
// ONE bill item per function per bill, charged only for the minutes it had an instance. Price it with `minute` rules on
// vcpus and ram_gb. Like a sandbox it carries the full price: its instances run on the platform's sandbox machines,
// which bill nobody.
//
// vcpus and ram_gb are those of all instances (one instance's size times the count) and instances is the count, so a
// minute rule bills instance-minutes on the one item while the item's minute count stays the wall minutes the
// function ran. The count is the row's instances while it runs and billedInstances (the count it last ran with) once
// it has stopped, so the end of an interval is billed at the count that ran in it. gpu_count is 0 and gpu_model
// empty: no function has a GPU.
//
// A function runs in intervals (a wake, the idle time, the scale to zero). The engine charges each one as a resource
// charged by its running intervals (docs/billing.md):
//
//   - every resource carries ChargeFrom = runningSince: a charge counts from the later of the item's watermark and
//     that start, so the idle time between two intervals is never charged, also after passes that did not come (a
//     suspended billing profile, the charge job down, a new bill);
//   - every resource is VariableRate: its rate changes with the count, and the cap on an item (a month at today's
//     rate) would freeze an item that ran at a larger count before;
//   - a running interval that has not been seen serving (no readyAt) is NotEligibleForBilling WITHOUT SkipInterval:
//     the watermark stays and the first pass after readyAt is stamped bills it back from runningSince. One that never
//     serves is ended as void, which leaves no runningSince on the row: nothing of it is billed;
//   - a stopped function is returned with DeletedAt = the end of its last interval on a minute boundary: the minute
//     of runningSince plus the runtime rounded up to whole minutes, at least one (billedEnd, as a sandbox). Fed again
//     it charges nothing, so zero instances bill nothing past that end;
//   - the intervals that ended lately (endedIntervals: from, to, and the count and size each ran with) come back,
//     oldest first, ahead of the row's own, as EarlierInterval resources of the same id. A pass that never saw an
//     interval stopped (it started again before the pass, or passes were missed) charges it to its end at its own
//     count and size; one that did charges nothing more. The row's own interval, once stopped, is the last of them
//     and is returned once;
//   - an interval that ended before the bill's cycle began is not returned at all: a function that did not run in a
//     month (idle, suspended) has no item on that month's bill.
//
// A deleted function's row is archived with stoppedAt set (project.endFunctionRow) and fed on every minute and hour
// pass of the cycle (GetArchivedBillingResources): its last interval is charged to its end, once. A provider whose
// cluster was not seen for cloud.MeterStaleAfter has its function time written off (billingjob.billingResources).
//
// Rules for whoever writes the price rules: never filter a function rule on `status`, and never price an attribute
// that is zero while the function is stopped. A stopped interval that rates to nothing is skipped at the cap gate,
// and the minutes between the last pass that saw it running and its end are never charged.
//
// ponytail: minute granularity, read at the pass. A change of the count between two passes is billed from the later
// pass, missed passes at the count of the first pass after them, and a minute an ended interval shares with the next
// one is charged once, at the first one's count and size. Exact needs a ledger of instance-seconds per change.
// ponytail: the row keeps an ended interval for ten minutes (the platform's functionEndedKeep), then until the next
// stop: one no pass sees in that time is charged up to the last pass that saw it running.
type FunctionProvider struct{}

func NewFunctionProvider() *FunctionProvider { return &FunctionProvider{} }

func (p *FunctionProvider) Type() string { return cloud.TypeFunction }

func (p *FunctionProvider) GetBillingInformation(_ context.Context, bc billingapi.BillingContext, cr *cloud.CloudResource) ([]*billingapi.BillingResource, error) {
	d := cr.Data
	name := str(d["name"])
	if name == "" {
		name = cr.ExternalID
	}
	// interval is one running interval at n instances of the size in `size` (the row's, or one an ended interval ran
	// with), running on when end is nil.
	interval := func(from time.Time, end *time.Time, n float64, size map[string]any) *billingapi.BillingResource {
		return &billingapi.BillingResource{
			ResourceID:   cr.ID,
			ProjectID:    cr.ProjectID,
			ResourceType: "function",
			Values: map[string]any{
				"display_name": name,
				"status":       str(d["status"]),
				// The product first, then one division: k/1000 and k/1024 read back as the decimal they are.
				"vcpus":     num(size["cpuMillis"]) * n / 1000,
				"ram_gb":    num(size["memoryMi"]) * n / 1024,
				"instances": n,
				"gpu_count": 0,
				"gpu_model": "",
			},
			BillingResourceType: functionType(),
			DeletedAt:           end,
			ChargeFrom:          &from,
			VariableRate:        true,
		}
	}
	// An ended interval is rated at the size it ran with: the row's is the next deployment's as soon as that is
	// applied. At the row's when it carries none.
	sized := func(iv map[string]any) map[string]any {
		if num(iv["cpuMillis"]) > 0 {
			return iv
		}
		return d
	}
	inCycle := func(end time.Time) bool { return end.After(bc.CycleStart) }

	running := num(d["instances"]) > 0
	since, own := str(d["runningSince"]), d
	var out []*billingapi.BillingResource
	ended, _ := d["endedIntervals"].([]any)
	for i, e := range ended {
		iv, _ := e.(map[string]any)
		from, err := time.Parse(time.RFC3339, str(iv["from"]))
		if err != nil {
			continue
		}
		if !running && i == len(ended)-1 && str(iv["from"]) == since && str(iv["to"]) == str(d["stoppedAt"]) {
			own = sized(iv) // the row's own interval, returned below
			continue
		}
		if end := billedEnd(from, str(iv["to"])); inCycle(end) {
			r := interval(from, &end, max(num(iv["instances"]), 1), sized(iv))
			r.EarlierInterval = true
			out = append(out, r)
		}
	}
	from, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return out, nil // never ran, or its last start was void
	}
	if running {
		r := interval(from, nil, num(d["instances"]), own)
		r.NotEligibleForBilling = str(d["readyAt"]) == ""
		return append(out, r), nil
	}
	if end := billedEnd(from, str(d["stoppedAt"])); inCycle(end) {
		out = append(out, interval(from, &end, max(num(d["billedInstances"]), 1), own))
	}
	return out, nil
}

// FunctionPlannedEnd is where a running function's charge stops if it stops at `stop`: on the minute rounding the
// charge applies when it does (billedEnd). nil when it is not running. The month-end forecast uses it with the moment
// its idle time runs out.
func FunctionPlannedEnd(cr *cloud.CloudResource, stop time.Time) *time.Time {
	if cr == nil || num(cr.Data["instances"]) <= 0 {
		return nil
	}
	running, err := time.Parse(time.RFC3339, str(cr.Data["runningSince"]))
	if err != nil {
		return nil
	}
	end := billedEnd(running, stop.UTC().Format(time.RFC3339))
	return &end
}

func functionType() *billingapi.BillingResourceType {
	s := func(n string) billingapi.ResourceAttribute {
		return billingapi.ResourceAttribute{Name: n, Type: "string"}
	}
	n := func(nm string) billingapi.ResourceAttribute {
		return billingapi.ResourceAttribute{Name: nm, Type: "number"}
	}
	return &billingapi.BillingResourceType{ResourceType: "function", Attributes: []billingapi.ResourceAttribute{
		s("display_name"), s("status"), s("gpu_model"),
		n("vcpus"), n("ram_gb"), n("instances"), n("gpu_count"),
	}}
}
