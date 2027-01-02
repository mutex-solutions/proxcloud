// Package user is the domain User: the tenant principal, keyed by `sub`.
// Backed by the `users` collection with get-or-create-by-sub semantics, so
// every authed request resolves to (and, on first sight, creates) a User row.
package user

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Identity is one federated/OIDC identity attached to a user.
type Identity struct {
	Sub    string         `json:"sub"`
	Issuer string         `json:"issuer"`
	Claims map[string]any `json:"claims,omitempty"`
}

// User is a document in the `users` collection. Money-free, so no money fields here.
type User struct {
	// Request-only audit information. A service account is never a stored user.
	ServiceAccount   bool           `json:"-"`
	Credential       string         `json:"-"`
	ID               string         `json:"id,omitempty"`
	Sub              string         `json:"sub"`
	ModelVersion     int            `json:"modelVersion"`
	Consent          []string       `json:"consent"`
	CustomInfo       map[string]any `json:"customInfo"`
	FirstName        string         `json:"firstName,omitempty"`
	LastName         string         `json:"lastName,omitempty"`
	Email            string         `json:"email,omitempty"`
	EmailConfirmedAt *time.Time     `json:"emailConfirmedAt,omitempty"`
	EmailClaimAt     *time.Time     `json:"emailClaimAt,omitempty"` // issue time of the newest token that told of the address
	SSOAlias         string         `json:"ssoAlias,omitempty"`     // the org IdP this person belongs to; no other IdP may reach this account. Read it through OrgAlias
	Guest            *httpx.Guest   `json:"guest,omitempty"`        // set only at first sign-in, for the life of the binding
	Tags             []string       `json:"tags,omitempty"`
	Identities       []Identity     `json:"identities,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
	CreatedAt        *time.Time     `json:"createdAt,omitempty"`
	UpdatedAt        *time.Time     `json:"updatedAt,omitempty"`
	DeletingAt       *time.Time     `json:"deletingAt,omitempty"` // an operator's delete began and has not finished: nothing acts as this person any more
}

// MarshalJSON serializes the User: consent + customInfo are
// ALWAYS present (empty [] / {}, never null/omitted) and a computed `language`
// field is added (RO if customInfo.lang == ro-ro, else EN).
func (u User) MarshalJSON() ([]byte, error) {
	type alias User
	a := alias(u)
	if a.Consent == nil {
		a.Consent = []string{}
	}
	if a.CustomInfo == nil {
		a.CustomInfo = map[string]any{}
	}
	return json.Marshal(&struct {
		alias
		Language string `json:"language"`
	}{a, computeLanguage(a.CustomInfo)})
}

// FullName returns the trimmed "first last", or email when blank.
func (u *User) FullName() string {
	full := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if full == "" {
		return u.Email
	}
	return full
}

func computeLanguage(ci map[string]any) string {
	if ci != nil {
		if v, ok := ci["lang"].(string); ok && strings.EqualFold(v, "ro-ro") {
			return "RO"
		}
	}
	return "EN"
}

// Claims is the minimal principal info extracted from a validated token.
type Claims struct {
	Sub           string
	Email         string
	EmailVerified bool // the IdP's email_verified claim
	IssuedAt      time.Time
	GivenName     string
	FamilyName    string
	Issuer        string
	IdP           string // alias of the identity provider the session came through, an organization's or the realm's
	Guest         *httpx.Guest
}

// ClaimsOf takes the validated sign-in claims, including the guard's guest decision.
func ClaimsOf(rc *httpx.RequestContext) Claims {
	return Claims{
		Sub: rc.Sub, Email: rc.Email, EmailVerified: rc.EmailVerified, IssuedAt: rc.SignInIssuedAt,
		GivenName: rc.GivenName, FamilyName: rc.FamilyName, Issuer: rc.Issuer, IdP: rc.IdP, Guest: rc.Guest,
	}
}

// OrgIdPPrefix starts every alias ProxCloud issues for an organization's identity provider
// (internal/platform/sso). The namespace is the product's: an identity provider the operator adds
// to the realm for everybody must not use it, and is never taken for one that does.
const OrgIdPPrefix = "org-"

// OrgAlias returns the alias when it is an organization's, else "". Only an organization's provider
// binds an account (SSOAlias): a provider of the realm belongs to nobody, so its alias is never
// stored, and a row where an older version stored one reads as not bound.
func OrgAlias(alias string) string {
	if strings.HasPrefix(alias, OrgIdPPrefix) {
		return alias
	}
	return ""
}

// NormalEmail is the one form two addresses are compared in, an invitation's and an account's:
// ASCII white space trimmed, ASCII letters in lower case, every other byte as it is. No dot or plus
// rewriting, no Unicode case folding (it would map the Kelvin sign onto a plain "k"), and no trimming
// of a non-ASCII space such as U+00A0, which would make "a@b\u00a0" the address "a@b".
func NormalEmail(s string) string {
	b := []byte(strings.Trim(s, " \t\n\v\f\r"))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// MaxAddress is the longest address, in bytes: the shipped identity provider's limit on a user's email
// (deploy/compose/keycloak-config/clients.json, the "email" attribute's "length" validation).
const MaxAddress = 255

// IsAddress reports whether s is one bare address: it parses as one (a local part and a domain, neither empty), with no
// display name, no text around it and no white space, in at most MaxAddress bytes. A domain without a dot, as an
// internal mail domain has, is one.
func IsAddress(s string) bool {
	if len(s) > MaxAddress {
		return false
	}
	a, err := mail.ParseAddress(s)
	return err == nil && a.Name == "" && a.Address == s && strings.IndexFunc(s, unicode.IsSpace) < 0
}

// ProvenEmail is the account's verified address, blank when it has no proof valid across organizations.
func (u *User) ProvenEmail() string {
	if !u.EmailVerified() {
		return ""
	}
	return NormalEmail(u.Email)
}

// MaskEmail keeps the first character of the local part and the domain: k***@example.com.
func MaskEmail(s string) string {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 {
		return "***"
	}
	_, n := utf8.DecodeRuneInString(s)
	return s[:n] + "***" + s[at:]
}

// InvitationEmail is the address to look up. A guest's is fixed at first sign-in
// and counts only in the organization checked by MayTakeInvitation.
func (u *User) InvitationEmail() string {
	if u.Guest != nil {
		return u.Guest.Email
	}
	return u.ProvenEmail()
}

// MayTakeInvitation checks both the organization and the address. The token alone admits nobody. An account whose address
// is another one hears so before it confirms that address; only the invited one is asked for the confirmation.
func (u *User) MayTakeInvitation(invited, orgID string) error {
	if g := u.Guest; g != nil {
		if orgID == "" || orgID != g.OrganizationID {
			return httpx.Forbidden("You are signed in as a guest of another organization. Ask the organization that invited you to invite another address.")
		}
	} else if !u.EmailVerified() && NormalEmail(u.Email) == NormalEmail(invited) {
		return httpx.Forbidden("Verify your email address before accepting an invitation")
	}
	if email := u.InvitationEmail(); email == "" || email != NormalEmail(invited) {
		err := httpx.Forbidden("This invitation was sent to " + MaskEmail(invited) + ". Sign in with that address to accept it.")
		err.Details = map[string]string{"reason": "other_address"} // confirming the account's own address would not help
		return err
	}
	return nil
}

// SignInMethod names how a request signed in, for the audit log and the member list: the alias of
// the provider the session came through, "token" for a personal access token, else "local" (the
// account's own password).
func SignInMethod(rc *httpx.RequestContext) string {
	switch {
	case rc == nil:
		return ""
	case rc.PAT:
		return "token"
	case rc.IdP != "":
		return rc.IdP
	}
	return "local"
}

// Repo provides persistence operations for User documents in the `users` collection.
type Repo struct {
	deleted    *pgdoc.Store // deletedUsers: the subs of deleted people, {_id: sub, deletedAt}, and with unseen: true those of EndUnseen
	ssoRetired *pgdoc.Store // the sso package's store (it imports this one), for GrantToGuest
	col        *pgdoc.Store
	issuer     string       // the customer realm's issuer; "" accepts any (tests, a site without one)
	localRoles *pgdoc.Store // only without an operator realm do operator grants belong to these users
	firstSight func(context.Context, *Claims) error
}

// NewRepo constructs a user repository backed by the `users` collection.
func NewRepo(db *pgdoc.DB) *Repo {
	return &Repo{col: db.C("users"), deleted: db.C("deletedUsers"), ssoRetired: db.C("org_sso_retired_alias")}
}

// SetIssuers limits user rows to the customer realm. With a separate operator realm, even an
// identical sub names a different account there. Deleting its role would make it a super admin.
func (r *Repo) SetIssuers(customer, operator string) {
	r.issuer = customer
	r.localRoles = nil
	if operator == "" {
		r.localRoles = r.col.DB().C("adminPermission")
	}
}

// SetFirstSight wires a check of a sign-in's claims that runs before a person's first row is written (sso.Service.FirstSight).
// It may refuse the person, or take the proof of the address out of the claims.
func (r *Repo) SetFirstSight(check func(context.Context, *Claims) error) { r.firstSight = check }

// ErrNotCustomer refuses a token of another realm than the customer one.
var ErrNotCustomer = httpx.Forbidden("This sign-in is not a customer account")

// ErrDeleted refuses what still acts as a deleted person: a session token that has not expired yet, or a key.
var ErrDeleted = httpx.NewError(http.StatusUnauthorized, http.StatusUnauthorized, "This account was deleted.")

func (r *Repo) customer(issuer string) bool { return r.issuer == "" || issuer == r.issuer }

// EnsureIndexes creates the table + sub unique index + email index (app-enforced).
func (r *Repo) EnsureIndexes(ctx context.Context) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	if err := r.col.EnsureIndex(ctx, "sub_unique", true, pgdoc.F("sub")); err != nil {
		return err
	}
	return r.col.EnsureIndex(ctx, "email", false, pgdoc.F("email"))
}

func (r *Repo) FindByEmail(ctx context.Context, email string) (*User, error) {
	var u User
	found, err := r.col.FindOne(ctx, pgdoc.M{"email": email}, &u)
	if err != nil || !found {
		return nil, err
	}
	return &u, nil
}

// FindVerifiedByEmail returns the user whose email the IdP has verified, or nil. Both addresses are compared as NormalEmail.
// Matching a person by email (org add-member, project invites) must use this:
// anyone can sign up with an address they do not own.
func (r *Repo) FindVerifiedByEmail(ctx context.Context, email string) (*User, error) {
	if email = NormalEmail(email); email == "" {
		return nil, nil
	}
	// ponytail: reads through all users. An index on the normal form if invitations ever wait for it.
	var users []User
	if err := r.col.Find(ctx, pgdoc.M{"email": pgdoc.M{"$regex": regexp.QuoteMeta(email), "$options": "i"}, "emailConfirmedAt": pgdoc.M{"$ne": nil}},
		&users, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].ProvenEmail() == email {
			return &users[i], nil
		}
	}
	return nil, nil
}

// MemberHasEmail says whether one of subs has the address (in NormalEmail's form). It suppresses duplicate invitations,
// never grants access. A verified owner takes precedence over a different account that merely claimed the same address.
func (r *Repo) MemberHasEmail(ctx context.Context, subs []string, email string) (bool, error) {
	if len(subs) == 0 || email == "" {
		return false, nil
	}
	var members []User
	if err := r.col.Find(ctx, pgdoc.M{"sub": pgdoc.M{"$in": subs}}, &members); err != nil {
		return false, err
	}
	claimed := false
	for _, member := range members {
		if NormalEmail(member.Email) == email {
			if member.EmailVerified() {
				return true, nil
			}
			claimed = true
		}
	}
	if !claimed {
		return false, nil
	}
	owner, err := r.FindVerifiedByEmail(ctx, email)
	return err == nil && owner == nil, err
}

// EmailVerified reports whether the IdP has confirmed the user's current email.
func (u *User) EmailVerified() bool {
	return u.Guest == nil && u.Email != "" && u.EmailConfirmedAt != nil
}

func (r *Repo) FindBySub(ctx context.Context, sub string) (*User, error) {
	var u User
	found, err := r.col.FindOne(ctx, pgdoc.M{"sub": sub}, &u)
	if err != nil || !found {
		return nil, err
	}
	return &u, nil
}

// Live is the person a stored credential acts for: nil when there is none, or when their delete has begun.
func (r *Repo) Live(ctx context.Context, sub string) (*User, error) {
	u, err := r.FindBySub(ctx, sub)
	if err != nil || u == nil || u.DeletingAt != nil {
		return nil, err
	}
	return u, nil
}

func (r *Repo) ensureTables(ctx context.Context) error {
	return errors.Join(r.col.Ensure(ctx), r.deleted.Ensure(ctx))
}

// MarkDeleting stops everything that acts as the person before the identity provider is asked to remove the login. A
// delete that stops after it is finished by sending it again.
func (r *Repo) MarkDeleting(ctx context.Context, id string) error {
	_, err := r.col.SetByID(ctx, id, pgdoc.M{"deletingAt": time.Now().UTC()}, nil)
	return err
}

// Delete removes the row and keeps the sub on record, so a session token that has not expired yet does not make the
// person again. The record stays: someone who signs up again gets a new sub from the identity provider. It joins the
// caller's transaction.
func (r *Repo) Delete(ctx context.Context, id, sub string) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		if sub != "" {
			if r.localRoles != nil {
				if err := r.col.DB().LockXact(ctx, "admin-permissions"); err != nil {
					return err
				}
				if err := r.localRoles.Ensure(ctx); err != nil {
					return err
				}
				if _, err := r.localRoles.DeleteByID(ctx, sub); err != nil {
					return err
				}
			}
			if err := r.deleted.Upsert(ctx, sub, pgdoc.M{"deletedAt": time.Now().UTC()}); err != nil {
				return err
			}
		}
		_, err := r.col.DeleteByID(ctx, id)
		return err
	})
}

// Insert stores a user an operator or integrator makes. It lets a deleted sub back in: an integrator's identity provider
// may use the same one again.
func (r *Repo) Insert(ctx context.Context, sub string, doc any) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		if _, err := r.col.InsertOne(ctx, doc); err != nil {
			return err
		}
		_, err := r.deleted.DeleteByID(ctx, sub)
		return err
	})
}

// ExistsByID reports whether a user with the given id exists (used by the
// affiliate cfy check). An unknown/malformed id is "not found" (no error).
func (r *Repo) ExistsByID(ctx context.Context, id string) (bool, error) {
	return r.col.Exists(ctx, pgdoc.M{"_id": id})
}

// Require loads the User for the principal, GET-OR-CREATING it from the validated
// request-context claims on first sight (the auth-layer get-or-create). This makes the
// platform user exist by the time any authed client handler runs, independent of the FE's
// one-shot POST /user init (which races the dashboard's first queries and can leave a
// social-login user "not initialized"). Falls back to the 400 only when there are no
// usable claims in context (e.g. a non-request ctx in tests).
func (r *Repo) Require(ctx context.Context, sub string) (*User, error) {
	if rc := httpx.RC(ctx); rc != nil && (rc.ProjectToken.IsServiceAccount() || rc.Sub == sub && !r.customer(rc.Issuer)) {
		return nil, ErrNotCustomer
	}
	u, err := r.FindBySub(ctx, sub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if u != nil {
		if u.DeletingAt != nil {
			return nil, ErrDeleted
		}
		return u, nil
	}
	// Absent → create from the already-validated access-token claims carried on the context.
	if rc := httpx.RC(ctx); rc != nil && rc.Sub != "" && rc.Sub == sub {
		if rc.PAT { // only a sign-in makes a person: a key's was there when the key was made
			return nil, ErrDeleted
		}
		return r.FromClaims(ctx, ClaimsOf(rc))
	}
	return nil, httpx.BadRequest("User is not initialized")
}

// RequireCurrent is Require for what the person's proven address decides: the e-mail claims of the request's own sign-in
// token apply first, also when the browser has not sent it to POST /user. A key or a project token tells nothing new.
func (r *Repo) RequireCurrent(ctx context.Context, sub string) (*User, error) {
	u, err := r.Require(ctx, sub)
	rc := httpx.RC(ctx)
	if err != nil || rc == nil || rc.Sub != sub || rc.PAT || rc.ProjectToken != nil {
		return u, err
	}
	u, err = r.refresh(ctx, u, Claims{Sub: sub, Email: rc.Email, EmailVerified: rc.EmailVerified, IssuedAt: rc.SignInIssuedAt}, time.Now().UTC())
	return u, httpx.AccessUnchecked(err)
}

// FromClaims resolves the principal to a User, creating it on first sight
// (get-or-create by sub) and refreshing name/identity. The returned User
// always exists in the datastore. Claims of another issuer than the customer realm's are refused.
func (r *Repo) FromClaims(ctx context.Context, c Claims) (*User, error) {
	if httpx.Token(ctx).IsServiceAccount() || !r.customer(c.Issuer) {
		return nil, ErrNotCustomer
	}
	existing, err := r.FindBySub(ctx, c.Sub)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	bind := OrgAlias(c.IdP)
	if existing != nil && existing.DeletingAt != nil {
		return nil, ErrDeleted
	}
	if existing == nil {
		// Read after the row: a delete writes the record in the transaction that removes the row.
		if gone, err := r.deleted.Exists(ctx, pgdoc.M{"_id": c.Sub}); err != nil {
			return nil, httpx.AccessUnchecked(err)
		} else if gone {
			return nil, ErrDeleted
		}
		if r.firstSight != nil {
			if err := r.firstSight(ctx, &c); err != nil {
				return nil, err
			}
		}
		u := &User{
			Sub:          c.Sub,
			Email:        c.Email,
			FirstName:    c.GivenName,
			LastName:     c.FamilyName,
			ModelVersion: 1,
			Identities:   []Identity{{Sub: c.Sub, Issuer: c.Issuer}},
			SSOAlias:     bind,
			Guest:        c.Guest,
			CreatedAt:    &now,
			UpdatedAt:    &now,
		}
		u.applyEmail(c, now)
		var id string
		if err := r.ensureTables(ctx); err != nil {
			return nil, httpx.AccessUnchecked(err)
		}
		err := r.GrantToGuest(ctx, u, func(ctx context.Context) error {
			return r.firstRow(ctx, c.Sub, func(ctx context.Context) error {
				if gone, err := r.deleted.Exists(ctx, pgdoc.M{"_id": c.Sub}); err != nil {
					return httpx.AccessUnchecked(err)
				} else if gone { // EndUnseen came first
					return ErrDeleted
				}
				var err error
				id, err = r.col.InsertOne(ctx, u)
				return err
			})
		})
		if errors.Is(err, ErrGuestReleased) || errors.Is(err, ErrDeleted) {
			return nil, err
		}
		if err != nil {
			// Lost a concurrent first-sight race (sub_unique): another request
			// created the user between our find and insert — read theirs back.
			if existing, _ = r.FindBySub(ctx, c.Sub); existing == nil {
				return nil, err
			}
		} else {
			u.ID = id
			return u, nil
		}
	}
	return r.refresh(ctx, existing, c, now)
}

// firstRow runs fn in a transaction in which no other one decides whether sub gets a first row.
func (r *Repo) firstRow(ctx context.Context, sub string, fn func(ctx context.Context) error) error {
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := r.col.DB().LockXact(ctx, "user-first-row:"+sub); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// EndUnseen runs remove, which deletes the identity provider's account of sub, unless sub has a row here. From before the
// delete on a first sign-in is refused like that of a deleted person: its token may still be valid, but the person's next
// sign-in has another sub. The record of that is committed first and stays when remove fails, because the account may be
// gone although the answer was lost. kept: the account is certainly still there, and the person may sign in again.
func (r *Repo) EndUnseen(ctx context.Context, sub string, remove func(ctx context.Context) (kept bool, err error)) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	seen := false
	if err := r.firstRow(ctx, sub, func(ctx context.Context) (err error) {
		if seen, err = r.col.Exists(ctx, pgdoc.M{"sub": sub}); err != nil || seen {
			return err
		}
		if gone, err := r.deleted.Exists(ctx, pgdoc.M{"_id": sub}); err != nil || gone { // that of a person's delete stays as it is
			return err
		}
		return r.deleted.Upsert(ctx, sub, pgdoc.M{"deletedAt": time.Now().UTC(), "unseen": true})
	}); err != nil || seen {
		return err
	}
	kept, err := remove(ctx)
	if kept {
		err = errors.Join(err, r.KeepUnseen(ctx, sub))
	}
	return err
}

// KeepUnseen takes back the record of an EndUnseen that did not delete the account.
func (r *Repo) KeepUnseen(ctx context.Context, sub string) error {
	_, err := r.deleted.DeleteOne(ctx, pgdoc.M{"_id": sub, "unseen": true})
	return err
}

// refresh takes what changed from the claims; no write when nothing did: the same token comes again with every page load.
func (r *Repo) refresh(ctx context.Context, existing *User, c Claims, now time.Time) (*User, error) {
	if set, unset := existing.apply(c, now); len(set)+len(unset) == 0 {
		return existing, nil
	}
	// Decide again on the locked row: two tokens may arrive at once.
	var u User
	err := r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		id, found, err := r.col.FindOneForUpdate(ctx, pgdoc.M{"sub": c.Sub}, &u)
		if err != nil {
			return err
		}
		if !found || u.DeletingAt != nil {
			return ErrDeleted
		}
		if set, unset := u.apply(c, now); len(set)+len(unset) > 0 {
			_, err = r.col.SetByID(ctx, id, set, unset)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// apply puts the claims of a sign-in token on the row and returns what to store.
func (u *User) apply(c Claims, now time.Time) (set pgdoc.M, unset []string) {
	set, unset = u.applyEmail(c, now)
	// A guest's row is bound when it is made. One without the binding was released meanwhile, with the provider.
	if bind := OrgAlias(c.IdP); bind != "" && OrgAlias(u.SSOAlias) == "" && c.Guest == nil {
		set["ssoAlias"], u.SSOAlias = bind, bind
	}
	if c.GivenName != "" && c.GivenName != u.FirstName {
		set["firstName"], u.FirstName = c.GivenName, c.GivenName
	}
	if c.FamilyName != "" && c.FamilyName != u.LastName {
		set["lastName"], u.LastName = c.FamilyName, c.FamilyName
	}
	if len(set)+len(unset) > 0 {
		set["updatedAt"], u.UpdatedAt = now, &now
	}
	return set, unset
}

// applyEmail takes the address and its confirmation from the token that was issued last. Tokens arrive in any order: another
// tab may still send one from before the confirmation, and a request with an older one may be slow. Of two tokens of one
// second the one that does not vouch for its address decides. A row confirmed before emailClaimAt was kept has the time of
// the confirmation instead: the token that confirmed it was issued before that.
func (u *User) applyEmail(c Claims, now time.Time) (set pgdoc.M, unset []string) {
	set = pgdoc.M{}
	if u.Guest != nil || c.Guest != nil {
		c.EmailVerified = false // a guest's proof is never valid across organizations
	}
	issued := c.IssuedAt
	if issued.IsZero() {
		issued = now // an identity provider that does not say
	}
	last := u.EmailClaimAt
	if last == nil {
		last = u.EmailConfirmedAt
	}
	newer := last == nil || issued.After(*last)
	if c.Email == "" || !newer && (c.EmailVerified || issued.Before(*last)) {
		return set, nil
	}
	if newer {
		set["emailClaimAt"], u.EmailClaimAt = issued, &issued
	}
	changed := c.Email != u.Email
	if changed {
		set["email"], u.Email = c.Email, c.Email
	}
	if c.EmailVerified && (changed || u.EmailConfirmedAt == nil) {
		set["emailConfirmedAt"], u.EmailConfirmedAt = now, &now
	} else if !c.EmailVerified && u.EmailConfirmedAt != nil {
		unset, u.EmailConfirmedAt = []string{"emailConfirmedAt"}, nil
	}
	return set, unset
}

// GuestSubs lists the accounts marked as guests of this provider.
func (r *Repo) GuestSubs(ctx context.Context, alias string) ([]string, error) {
	if alias == "" {
		return nil, nil
	}
	var rows []struct {
		Sub string `json:"sub"`
	}
	if err := r.col.Find(ctx, pgdoc.M{"ssoAlias": alias, "guest": pgdoc.M{"$ne": nil}}, &rows); err != nil {
		return nil, err
	}
	subs := make([]string, 0, len(rows))
	for _, row := range rows {
		subs = append(subs, row.Sub)
	}
	return subs, nil
}

// SSOProviderLock names the advisory lock that changes of the organization provider with this alias hold.
func SSOProviderLock(alias string) string { return "sso-provider:" + alias }

// ErrGuestReleased refuses a grant to a guest whose provider was removed meanwhile.
var ErrGuestReleased = httpx.Forbidden("This guest sign-in was removed. A new invitation from the organization is needed.")

// GrantToGuest runs fn, which writes the guest u's row, a membership or a credential of theirs. A removal of the guest's
// provider retires the alias and then, under the provider's lock, takes all of these away. fn runs under the same lock
// (shared: grants do not wait for each other) and only while the alias is not retired, so none outlives the removal. A
// request that the guard let in as a guest's is refused when u, read after that, is released already. For anybody else it
// just runs fn.
func (r *Repo) GrantToGuest(ctx context.Context, u *User, fn func(ctx context.Context) error) error {
	if rc := httpx.RC(ctx); rc != nil && rc.Sub == u.Sub && rc.Guest != nil && (u.Guest == nil || rc.IdP != "" && rc.IdP != u.SSOAlias) {
		return ErrGuestReleased
	}
	if u.Guest == nil {
		return fn(ctx)
	}
	locked := false
	err := r.col.DB().WithAdvisoryLockWait(ctx, SSOProviderLock(u.SSOAlias), true, 10*time.Second, func(ctx context.Context) error {
		locked = true
		if gone, err := r.ssoRetired.Exists(ctx, pgdoc.M{"_id": u.SSOAlias}); err != nil {
			return httpx.AccessUnchecked(err)
		} else if gone || OrgAlias(u.SSOAlias) == "" {
			return ErrGuestReleased
		}
		return fn(ctx)
	})
	if !locked {
		return httpx.AccessUnchecked(err)
	}
	return err
}

// ClearSSOAlias releases users from an IdP that no longer exists. A former guest's
// address must be verified again; tokens issued before removal cannot confirm it.
func (r *Repo) ClearSSOAlias(ctx context.Context, alias string) error {
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		now := time.Now().UTC()
		if _, err := r.col.SetFields(ctx, pgdoc.M{"ssoAlias": alias, "guest": pgdoc.M{"$ne": nil}},
			pgdoc.M{"updatedAt": now, "emailClaimAt": now}, []string{"guest", "ssoAlias", "emailConfirmedAt"}); err != nil {
			return err
		}
		_, err := r.col.SetFields(ctx, pgdoc.M{"ssoAlias": alias, "guest": nil}, pgdoc.M{"updatedAt": now}, []string{"ssoAlias"})
		return err
	})
}

// UpdateName applies firstName/lastName only when non-blank.
// Returns the updated user and whether anything changed.
func (r *Repo) UpdateName(ctx context.Context, sub, first, last string) (*User, bool, error) {
	u, err := r.FindBySub(ctx, sub)
	if err != nil || u == nil {
		return u, false, err
	}
	set := pgdoc.M{}
	if first != "" && first != u.FirstName {
		set["firstName"] = first
		u.FirstName = first
	}
	if last != "" && last != u.LastName {
		set["lastName"] = last
		u.LastName = last
	}
	if len(set) == 0 {
		return u, false, nil
	}
	now := time.Now().UTC()
	set["updatedAt"] = now
	if _, err := r.col.SetFieldsOne(ctx, pgdoc.M{"sub": sub}, set, nil); err != nil {
		return nil, false, err
	}
	u.UpdatedAt = &now
	return u, true, nil
}

// MaxCustomInfo is how many customInfo entries a user may have: every read of the user reads them all.
const MaxCustomInfo = 50

// SetCustomInfo sets customInfo[key]=value (initializing the map) and returns
// the whole map (echoes the full customInfo). A new key past MaxCustomInfo is a 409; a stored one can still change.
func (r *Repo) SetCustomInfo(ctx context.Context, sub, key string, value any) (map[string]any, error) {
	u, err := r.FindBySub(ctx, sub)
	if err != nil || u == nil {
		return nil, err
	}
	if u.CustomInfo == nil {
		u.CustomInfo = map[string]any{}
	}
	if _, stored := u.CustomInfo[key]; !stored && len(u.CustomInfo) >= MaxCustomInfo {
		return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("You already have %d custom info entries. Remove one first.", MaxCustomInfo))
	}
	u.CustomInfo[key] = value
	if err := r.replaceCustomInfo(ctx, sub, u.CustomInfo); err != nil {
		return nil, err
	}
	return u.CustomInfo, nil
}

// DeleteCustomInfo removes customInfo[key] and returns the whole map.
func (r *Repo) DeleteCustomInfo(ctx context.Context, sub, key string) (map[string]any, error) {
	u, err := r.FindBySub(ctx, sub)
	if err != nil || u == nil {
		return nil, err
	}
	if u.CustomInfo == nil {
		u.CustomInfo = map[string]any{}
	}
	delete(u.CustomInfo, key)
	if err := r.replaceCustomInfo(ctx, sub, u.CustomInfo); err != nil {
		return nil, err
	}
	return u.CustomInfo, nil
}

func (r *Repo) replaceCustomInfo(ctx context.Context, sub string, ci map[string]any) error {
	_, err := r.col.SetFieldsOne(ctx, pgdoc.M{"sub": sub},
		pgdoc.M{"customInfo": ci, "updatedAt": time.Now().UTC()}, nil)
	return err
}
