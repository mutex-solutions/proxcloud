package billingresource

import (
	"regexp"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

var functionAttemptID = regexp.MustCompile(`^[0-9a-f]{24}$`)

// Unlike a sandbox, a function build is never an open-ended clock. Every
// observation supplies a closed, verified prefix of the SAME attempt. A
// missed read cannot advance it. The ordinary sandbox minute watermark pays
// only the difference when a longer prefix (or the archive) arrives.
func functionBuildUsage(bc billingapi.BillingContext, cr *cloud.CloudResource) []*billingapi.BillingResource {
	d := cr.Data
	id := str(d["attemptId"])
	if cr.Type != cloud.TypeSandbox || cr.ID == "" || cr.ProjectID == "" || cr.ServiceID == "" ||
		!functionAttemptID.MatchString(id) || cr.ExternalID != "build-"+id || cr.CreatedAt == nil || cr.CreatedAt.IsZero() ||
		d["runningSinceAssumed"] != nil || num(d["cpu"]) != 1 || num(d["memoryGiB"]) != 2 || num(d["diskGiB"]) != 10 || d["gpuCount"] != nil {
		return nil
	}
	start, err := time.Parse(time.RFC3339Nano, str(d["runningSince"]))
	through, proofErr := time.Parse(time.RFC3339Nano, str(d["verifiedThrough"]))
	// Container status can have whole-second precision; never fall back to
	// dispatch time, the pod's startTime, the archive time or the bill clock.
	if err != nil || proofErr != nil || start.IsZero() || start.Before(cr.CreatedAt.Truncate(time.Second)) || through.Before(start) {
		return nil
	}
	switch d["status"] {
	case "RUNNING":
		if d["endedAt"] != nil {
			return nil
		}
	case "DELETED":
		end, err := time.Parse(time.RFC3339Nano, str(d["endedAt"]))
		if err != nil || end.Before(start) {
			return nil
		}
		if end.Before(through) {
			through = end
		}
	default:
		return nil
	}
	at := bc.At
	if at.IsZero() {
		at = time.Now()
	}
	if !start.Before(at) {
		return nil
	}
	if at.Before(through) {
		through = at
	}
	if cap := start.Add(30 * time.Minute); through.After(cap) {
		through = cap
	}
	// As with a sandbox, a confirmed start and finish in the same second
	// still consume the first minute. Round duration once, not clock spans.
	end := billedEnd(start, through.Format(time.RFC3339Nano))
	// One that still runs is reported past its cycle too: the bill leaves it out, but a pass over a stopped project writes
	// its time off in the new cycle (pricing.SaveChargingToBill, billingjob.held).
	if !end.After(bc.CycleStart) && d["status"] != "RUNNING" {
		return nil
	}
	minute := start.UTC().Truncate(time.Minute)
	return []*billingapi.BillingResource{{
		ResourceID: cr.ExternalID, ProjectID: cr.ProjectID, ResourceType: "sandbox", BillingResourceType: sandboxType(),
		CreatedAt: &minute, ChargeFrom: &start, DeletedAt: &end,
		// This is a closed minute-only interval, also while the attempt is
		// running. Do not forecast it to month-end or send it for external
		// rating. Advance past an explicit zero rate instead of back-billing.
		EarlierInterval: true, SkipInterval: true,
		Values: map[string]any{"display_name": cr.ExternalID, "template": d["template"], "status": d["status"],
			"vcpus": float64(1), "ram_gb": float64(2), "gpu_count": float64(0), "gpu_model": ""},
	}}
}
