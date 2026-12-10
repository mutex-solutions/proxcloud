package account

// signin_methods.go serves GET /api/v1/account/sign-in-methods: the identity-provider links Keycloak
// holds for the caller's account, read through the SSO service account (federated-identity). Keycloak's
// own "Linked accounts" page is going away, so this is where a person sees their methods and is told
// when one was attached. Seeing only: removing a method is not offered here.

import (
	"context"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// signInMethod is one provider link. A method is known by (provider, the provider's fixed id), never by
// email. AttachedAt is when the API first saw a link that was not there at its previous read; links
// present at the first read of the account have none.
type signInMethod struct {
	Provider   string     `json:"provider"`
	UserID     string     `json:"userId"`
	UserName   string     `json:"userName,omitempty"`
	AttachedAt *time.Time `json:"attachedAt,omitempty"`
}

// seenMethods is the account's row of the accountSignInMethods table (id = sub): the links last seen.
// Rev goes up at each write.
type seenMethods struct {
	Methods []signInMethod `json:"methods"`
	Rev     int            `json:"rev"`
}

// SetKeycloak wires the read of the account's provider links; seen keeps the links last seen and must
// exist (Ensure) before the first request, since it is written inside a transaction. The audit lines are
// written in that same transaction, so seen and the audit service must be on the same database, and the
// auditEvent table must exist too (cmd/api ensures it at start).
func (h *Handler) SetKeycloak(kc *sso.KCAdmin, seen *pgdoc.Store) { h.kc, h.seen = kc, seen }

// listSignInMethods answers GET /account/sign-in-methods (enveloped).
func (h *Handler) listSignInMethods(w http.ResponseWriter, r *http.Request) {
	u, ok := h.requireUser(w, r)
	if !ok {
		return
	}
	if h.kc == nil {
		httpx.Err(w, http.StatusNotImplemented, 501, "Sign-in methods need the Keycloak service account of the customer realm, and this site has none configured")
		return
	}
	methods, err := h.signInMethods(r.Context(), u)
	if err != nil {
		httpx.Err(w, http.StatusBadGateway, 502, "Your sign-in methods could not be read. Try again later")
		return
	}
	httpx.OK(w, methods)
}

// signInMethods returns Keycloak's links of the account and records them. A link the previous read did
// not have gets its attach time and an audit line; the first read of an account only records what is
// there. A removed link is forgotten, so attaching it again counts as new.
func (h *Handler) signInMethods(ctx context.Context, u *user.User) ([]signInMethod, error) {
	// Keycloak is asked outside the transaction, so a slow answer holds no connection or lock. The row is read
	// before it: a read records its answer only over the row it saw, so an older answer is never recorded after
	// a newer one and a new link is announced once. A read that lost that race records nothing.
	var before seenMethods
	if _, err := h.seen.Get(ctx, u.Sub, &before); err != nil {
		return nil, err
	}
	links, err := h.kc.FederatedIdentities(ctx, u.Sub)
	if err != nil {
		return nil, err
	}
	var out, attached []signInMethod
	db := h.seen.DB()
	err = db.WithTx(ctx, func(ctx context.Context) error {
		// One writer at a time per account; the transaction holds only database work.
		if err := db.LockXact(ctx, "accountSignInMethods:"+u.Sub); err != nil {
			return err
		}
		var prev seenMethods
		found, err := h.seen.Get(ctx, u.Sub, &prev)
		if err != nil {
			return err
		}
		stale := prev.Rev != before.Rev
		known := make(map[[2]string]*time.Time, len(prev.Methods))
		for _, m := range prev.Methods {
			known[[2]string{m.Provider, m.UserID}] = m.AttachedAt
		}
		now := time.Now().UTC()
		out, attached = make([]signInMethod, 0, len(links)), nil
		for _, l := range links {
			m := signInMethod{Provider: l.IdentityProvider, UserID: l.UserID, UserName: l.UserName}
			if at, ok := known[[2]string{m.Provider, m.UserID}]; ok {
				m.AttachedAt = at
			} else if found && !stale {
				m.AttachedAt = &now
				attached = append(attached, m)
			}
			out = append(out, m)
		}
		if stale || found && len(attached) == 0 && len(prev.Methods) == len(out) {
			return nil
		}
		if err := h.seen.Upsert(ctx, u.Sub, seenMethods{Methods: out, Rev: prev.Rev + 1}); err != nil {
			return err
		}
		// The audit lines join this transaction: if one cannot be written the row is not advanced either, so the
		// next read sees the link as new again and writes its line then. A recorded link always has its line.
		for _, m := range attached {
			ev := audit.UserEvent(u.Sub, u.FullName())
			ev.Action = audit.ActionCreate
			ev.ResourceType = audit.ResourceSignInMethod
			ev.ResourceID = m.Provider
			ev.ResourceDisplayName = m.UserName
			ev.ResourceMetadata = map[string]any{"provider": m.Provider, "userName": m.UserName}
			ev.Outcome = audit.OutcomeSuccess
			if err := h.audit.Log(ctx, ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
