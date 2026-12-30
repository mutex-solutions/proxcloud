package billingresource

import (
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

const (
	RunnerType      = "runner"
	RunnerCPUMin    = "vcpu_minutes"
	RunnerMemoryMin = "gib_minutes"
)

func runnerType() *billingapi.BillingResourceType {
	yes := true
	return &billingapi.BillingResourceType{ResourceType: RunnerType, Attributes: []billingapi.ResourceAttribute{
		{Name: RunnerCPUMin, Type: "number", IsUsage: &yes},
		{Name: RunnerMemoryMin, Type: "number", IsUsage: &yes},
	}}
}

// RunnerJobTotal can only read the dedicated archive, never a live cloud row.
// Its archive timestamp anchors the invoice, and a separate evidence clock
// fences when proof first becomes usable. Neither is part of job duration.
func RunnerJobTotal(h cloud.History, profile string, from, until, observedBy time.Time) *billingapi.BillingResource {
	if h.Type != cloud.TypeRunnerJob || !strings.HasPrefix(h.CloudResourceID, "runner-job-") || h.CloudResourceID != h.ID || h.CloudResourceID != h.ExternalID || h.ProjectID == "" || h.ServiceID == "" ||
		h.DeletedAt == nil || h.DeletedAt.Before(from) || !h.DeletedAt.Before(until) || h.DeletedAt.After(observedBy) || profile == "" || h.Data["billingProfileId"] != profile {
		return nil
	}
	if lost, ok := h.Data["lost"].(bool); !ok || lost {
		return nil
	}
	// Do not project legacy boolean-only rows or a generic archived snapshot
	// that cannot identify both authenticated delivery receipts.
	digest, err := hex.DecodeString(str(h.Data["clockId"]))
	startDelivery, se := strconv.ParseInt(str(h.Data["startDelivery"]), 10, 64)
	endDelivery, ee := strconv.ParseInt(str(h.Data["endDelivery"]), 10, 64)
	runner, re := strconv.ParseInt(str(h.Data["runnerId"]), 10, 64)
	set, ss := strconv.ParseInt(str(h.Data["scaleSetId"]), 10, 64)
	repo, rpe := strconv.ParseInt(str(h.Data["repositoryId"]), 10, 64)
	result := str(h.Data["conclusion"])
	if err != nil || len(digest) != 32 || se != nil || ee != nil || re != nil || ss != nil || rpe != nil || startDelivery <= 0 || endDelivery < startDelivery || runner <= 0 || set <= 0 || repo <= 0 ||
		(result != "succeeded" && result != "failed") {
		return nil
	}
	m, c, r := num(h.Data["verifiedMinutes"]), num(h.Data["vcpus"]), num(h.Data["ramMiB"])
	if !runnerInt(m, 7230) || !runnerInt(c, 1024) || !runnerInt(r, 1<<24) {
		return nil
	}
	// The history writer only assigns a nonzero verified total after proof
	// and one-time correction. Require both evidence times on the read too.
	start, err := time.Parse(time.RFC3339Nano, str(h.Data["start"]))
	end, endErr := time.Parse(time.RFC3339Nano, str(h.Data["finish"]))
	recorded, recordedErr := time.Parse(time.RFC3339Nano, str(h.Data["evidenceRecordedAt"]))
	elapsed := end.Sub(start)
	minutes := elapsed / time.Minute
	if elapsed%time.Minute > 0 {
		minutes++
	}
	if err != nil || endErr != nil || recordedErr != nil || start.IsZero() || end.Before(start) || end.After(recorded) || recorded.Before(*h.DeletedAt) || recorded.After(observedBy) || m > float64(max(1, minutes)) {
		return nil
	}
	b := &billingapi.BillingResource{ResourceID: h.CloudResourceID, ResourceType: RunnerType, ProjectID: h.ProjectID,
		CreatedAt: h.DeletedAt, DeletedAt: h.DeletedAt, BillingResourceType: runnerType(),
		Values: map[string]any{"display_name": "GitHub runner job", RunnerCPUMin: m * c, RunnerMemoryMin: m * r / 1024},
	}
	StampLocation(b, h.Region, h.ServiceID)
	return b
}

func runnerInt(n float64, maxValue int) bool {
	return n >= 1 && n <= float64(maxValue) && n == float64(int(n))
}
