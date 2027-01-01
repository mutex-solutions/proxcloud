package project

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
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

func billingMoveKey(id string) string { return "project-billing:" + id }

// WithBillingMove holds the project from the resource check through the mover's commit. Don't wait
// for a create: a provider call can take minutes. A concurrent change is a retryable 409.
func WithBillingMove(ctx context.Context, db *pgdoc.DB, id string, move func(context.Context) error) error {
	var acquired bool
	err := db.WithTryAdvisoryLock(ctx, billingMoveKey(id), func(locked context.Context) error {
		acquired = true
		return move(locked)
	})
	if err == nil && !acquired {
		return errProjectChanged
	}
	return err
}

func (h *Handler) moveBilling(ctx context.Context, p *Project, next *billing.BillingProfile, write func(context.Context) error) error {
	return WithBillingMove(ctx, h.svc.repo.col.DB(), p.ID, func(locked context.Context) error {
		if err := h.holdForProfile(locked, p, next); err != nil {
			return err
		}
		if h.billingMover == nil {
			return write(locked)
		}
		return h.billingMover(locked, p.ID, write)
	})
}

// WithPayerKept runs fn while no move can change who pays for the project: a move meanwhile answers 409. Holders run side by side.
func WithPayerKept(ctx context.Context, db *pgdoc.DB, id string, fn func(context.Context) error) error {
	return db.WithAdvisoryLockWait(ctx, billingMoveKey(id), true, 30*time.Second, fn)
}

// PayingProfileID is the profile that pays for the project: its own, else its organization's. "" when there is none.
func PayingProfileID(ctx context.Context, orgs *org.Repo, p *Project) (string, error) {
	if p.BillingProfileID != "" || p.OrganizationID == "" {
		return p.BillingProfileID, nil
	}
	o, err := orgs.FindByID(ctx, p.OrganizationID)
	if err != nil || o == nil {
		return "", err
	}
	return o.BillingProfileID, nil
}

// keepStopPayer writes the profile that pays for a project next to each new stop of it. A trigger, because the stop has several
// writers, portals of an older version among them, and because only the statement itself reads the payer without a move between.
const keepStopPayer = `
DO $$ BEGIN
 PERFORM pg_advisory_xact_lock(hashtext('project-stop-payer'));
 IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'project'::regclass AND tgname = 'project_stop_payer') THEN
  CREATE OR REPLACE FUNCTION project_stop_payer() RETURNS trigger LANGUAGE plpgsql AS $fn$
  BEGIN
   NEW.doc := jsonb_set(NEW.doc, '{billingStoppedPayer}', to_jsonb(COALESCE(NULLIF(OLD.doc->>'billingProfileId', ''),
    (SELECT o.doc->>'billingProfileId' FROM organization o WHERE o.id = OLD.doc->>'organizationId'), '')));
   RETURN NEW;
  END $fn$;
  CREATE TRIGGER project_stop_payer BEFORE UPDATE OF doc ON project FOR EACH ROW
   WHEN ((OLD.doc->'billingStoppedAt') IS DISTINCT FROM (NEW.doc->'billingStoppedAt'))
   EXECUTE FUNCTION project_stop_payer();
 END IF;
END $$;`

// EnsureStopPayer installs keepStopPayer. The project and organization tables exist.
func EnsureStopPayer(ctx context.Context, db *pgdoc.DB) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err == nil {
			_, err = tx.Exec(ctx, keepStopPayer)
		}
		return err
	})
}

// GuardPayer reads who will pay for a project with this profile of its own in this organization, nil when nobody does. The
// checks and the hold of a move must use this profile and not read it again: the guard it answers runs the move's write under
// the lock MoveOrganizationBilling takes, and refuses it when the payer or its status is not the one read here. also names the
// organization the project leaves.
func GuardPayer(ctx context.Context, db *pgdoc.DB, orgs *org.Repo, ownProfileID, orgID string) (*billing.BillingProfile, func(ctx context.Context, write func(context.Context) error, also ...string) error, error) {
	read := func(ctx context.Context) (*billing.BillingProfile, string, error) {
		id, err := PayingProfileID(ctx, orgs, &Project{BillingProfileID: ownProfileID, OrganizationID: orgID})
		if err != nil || id == "" {
			return nil, "", err
		}
		bp, err := billing.NewRepo(db).FindByIDReadOnly(ctx, id)
		if err != nil || bp == nil {
			return nil, id, err
		}
		return bp, id + " " + bp.Status, nil
	}
	payer, seen, err := read(ctx)
	if err != nil {
		return nil, nil, err
	}
	return payer, func(ctx context.Context, write func(context.Context) error, also ...string) error {
		err := orgs.InOrganization(ctx, orgID, func(tc context.Context) error {
			if _, now, err := read(tc); err != nil {
				return err
			} else if now != seen {
				return errProjectChanged
			}
			return write(tc)
		}, also...)
		if errors.Is(err, org.ErrNotFound) && slices.Contains(also, orgID) { // the project left it, and it was deleted
			return errProjectChanged
		}
		return err
	}, nil
}

// A provider start and its billing row can span several commits. Creates may run together;
// a move cannot pass between the last eligibility check and the row becoming visible.
func (h *Handler) withBillingAdmission(ctx context.Context, p *Project, start func(context.Context) (*cloud.CloudResource, error)) (*cloud.CloudResource, error) {
	db := h.cloud.DB()
	var row *cloud.CloudResource
	err := WithPayerKept(ctx, db, p.ID, func(locked context.Context) error {
		if err := h.checkBillingAdmission(locked, db, p); err != nil {
			return err
		}
		var err error
		row, err = start(locked)
		return err
	})
	return row, err
}

// admitInTx is the same fence for creates that record their resource or reservation in one transaction.
func (h *Handler) admitInTx(ctx context.Context, db *pgdoc.DB, p *Project) error {
	if err := db.LockXactShared(ctx, billingMoveKey(p.ID)); err != nil {
		return err
	}
	return h.checkBillingAdmission(ctx, db, p)
}

func (h *Handler) checkBillingAdmission(ctx context.Context, db *pgdoc.DB, p *Project) error {
	fresh, err := NewRepo(db).FindByID(ctx, p.ID)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.OrganizationID != p.OrganizationID {
		return errProjectChanged
	}
	return h.sandboxBillingGate(ctx, fresh)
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
	if o == nil {
		return write(ctx)
	}
	var next *billing.BillingProfile
	if profileID != "" {
		if next, err = h.billing.FindByID(ctx, profileID); err != nil {
			return err
		}
	}
	db := h.svc.repo.col.DB()
	move := func(work context.Context) error {
		// A project that arrives or changes its own profile takes this lock too (GuardPayer, ChangeBillingProfile): it is in the
		// list, or it finds the new payer.
		return h.svc.orgRepo.InOrganization(work, orgID, func(tc context.Context) error {
			// Read here: another change of the payer can have been at work until now.
			if o, err := h.svc.orgRepo.FindByID(tc, orgID); err != nil {
				return err
			} else if o == nil || o.BillingProfileID == profileID {
				return write(tc)
			}
			all, err := h.svc.repo.ListByOrganizationID(tc, orgID)
			if err != nil {
				return err
			}
			for i := range all {
				p := &all[i]
				if p.BillingProfileID != "" || p.Status == StatusDeleted {
					continue
				}
				// All inheriting projects share one transaction, not one connection per lock.
				if ok, err := db.TryLockXact(tc, billingMoveKey(p.ID)); err != nil {
					return err
				} else if !ok {
					return errProjectChanged
				}
				enabled := p.IsEnabled()
				if !enabled && !p.IsDisabled() {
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
					if _, err := h.svc.SaveIfStatus(tc, p, StatusEnabled); err != nil {
						return err
					}
				}
			}
			return write(tc)
		})
	}
	if h.orgMover == nil {
		return move(ctx)
	}
	return h.orgMover(ctx, orgID, move)
}
