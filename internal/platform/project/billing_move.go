package project

import "context"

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
