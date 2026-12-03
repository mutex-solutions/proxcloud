package project

import (
	"context"
	"errors"

	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// BillingMover wraps the write that changes which billing profile pays for a project (its own
// profile, or its organization). The charge job implements it (billingjob.Service.MoveProject): in
// one transaction with the write it bills the profile the project leaves up to the move, and starts
// the project's items on the profile it joins at the move, so the month to date is not billed a
// second time there. write must use the context it is given: that is what puts it in the transaction.
type BillingMover func(ctx context.Context, projectID string, write func(ctx context.Context) error) error

// SetBillingMover wires the charge job's move (cmd/api, native billing only). Nil → the write alone.
func (h *Handler) SetBillingMover(m BillingMover) { h.billingMover = m }

// moveBilling runs a write that moves the project to another paying profile through the mover.
func (h *Handler) moveBilling(ctx context.Context, projectID string, write func(ctx context.Context) error) error {
	if h.billingMover == nil {
		return write(ctx)
	}
	return h.billingMover(ctx, projectID, write)
}

// OrganizationMover is BillingMover for a change of the profile an organization pays with (billingjob.Service.MoveOrganization):
// every project of the organization with no profile of its own moves with it, settled on both profiles in the write's
// transaction.
type OrganizationMover func(ctx context.Context, orgID string, write func(ctx context.Context) error) error

// SetOrganizationMover wires the charge job's organization move (cmd/api, native billing only). Nil → the write alone.
func (h *Handler) SetOrganizationMover(m OrganizationMover) { h.orgMover = m }

// MoveOrganizationBilling runs write, an operator's change of the profile organization orgID pays with to profileID ("" =
// none), as a move of every project that pays through the organization. Each ENABLED or DISABLED one gets the hold of
// holdForProfile: onto a profile that cannot pay, one holding anything billable refuses the change, and an ENABLED one holding
// nothing is disabled in the write. Then the charge job settles them all on both profiles. A write that leaves the profile as
// it is runs alone.
func (h *Handler) MoveOrganizationBilling(ctx context.Context, orgID, profileID string, write func(ctx context.Context) error) error {
	o, err := h.orgSvc.FindOrganization(ctx, orgID)
	if err != nil {
		return err
	}
	if o == nil || o.BillingProfileID == profileID {
		return write(ctx)
	}
	var next *billing.BillingProfile
	if profileID != "" {
		if next, err = h.billing.FindByID(ctx, profileID); err != nil {
			return err
		}
	}
	all, err := h.svc.repo.ListByOrganizationID(ctx, orgID)
	if err != nil {
		return err
	}
	var disable []*Project
	for i := range all {
		p := &all[i]
		enabled := p.IsEnabled()
		if p.BillingProfileID != "" || !enabled && !p.IsDisabled() {
			continue
		}
		if err := h.holdForProfile(ctx, p, next); err != nil {
			// The refusal speaks of "this project": name it, the operator is changing an organization.
			if he := (*httpx.HTTPError)(nil); errors.As(err, &he) {
				return httpx.NewError(he.Status, he.Code, "Project "+p.Name+": "+he.Msg)
			}
			return err
		}
		if enabled && p.IsDisabled() {
			disable = append(disable, p)
		}
	}
	move := func(ctx context.Context) error {
		for _, p := range disable {
			if _, err := h.svc.SaveIfStatus(ctx, p, StatusEnabled); err != nil {
				return err
			}
		}
		return write(ctx)
	}
	if h.orgMover == nil {
		return move(ctx)
	}
	return h.orgMover(ctx, orgID, move)
}
