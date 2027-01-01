package sso

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Refusal codes. The client console matches on these.
const (
	RefusedRequired     = "sso_required"           // this person must sign in through their org's IdP
	RefusedIdPDisabled  = "sso_idp_disabled"       // the session's IdP is off or gone
	RefusedDomain       = "sso_domain_not_allowed" // the IdP asserted an email outside its verified domains
	RefusedGuestProof   = "sso_guest_not_proven"
	RefusedGuestInvite  = "sso_guest_not_invited"
	RefusedGuestAccount = "sso_guest_has_account"
	RefusedIdPMismatch  = "sso_idp_mismatch"     // this account belongs to another IdP
	RefusedOperator     = "sso_operator_refused" // a brokered session on an operator client
	RefusedScopeMissing = "sso_scope_missing"    // the token cannot tell whether the session was brokered
	RefusedUnavailable  = "sso_unavailable"      // the rules could not be loaded
)

// snapshot is the read side of the rules, cached for a minute so the guard costs nothing per request.
type snapshot struct {
	byAlias   map[string]*Provider // active and disabled, drafts and retired aliases excluded
	byOrg     map[string]*Provider
	domainOrg map[string]string   // verified domain -> org
	enforcing []*Provider         // active providers with enforcement on
	retired   map[string]struct{} // permanently retired platform-issued aliases, including when no providers remain
	tenants   map[string]struct{} // of the configured Entra providers, including one whose removal is in progress
	drafts    map[string]struct{} // aliases reserved for a provider that was never saved
}

// ctxLock is a mutex whose wait ends with the caller's context: its holder may be reading the database or Keycloak. The
// zero value is unlocked.
type ctxLock struct {
	once sync.Once
	held chan struct{}
}

func (l *ctxLock) lock(ctx context.Context) error {
	l.once.Do(func() { l.held = make(chan struct{}, 1) })
	select {
	case l.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *ctxLock) unlock() { <-l.held }

type snapshotCache struct {
	mu   ctxLock
	cur  *snapshot
	load time.Time
}

const snapshotTTL = time.Minute

func (s *Service) snapshot(ctx context.Context) (*snapshot, error) {
	return s.readSnapshot(ctx, true, false)
}

// readSnapshot returns the kept rules, or reads them when they are a minute old. With newer, kept rules without any
// provider do not count: the session shows that the site's first provider may be younger than they are (made through
// another replica), and no check at all would apply to its first people.
func (s *Service) readSnapshot(ctx context.Context, allowStale, newer bool) (*snapshot, error) {
	if err := s.snap.mu.lock(ctx); err != nil {
		return nil, err
	}
	defer s.snap.mu.unlock()
	newer = newer && s.snap.cur != nil && len(s.snap.cur.byAlias) == 0
	if s.snap.cur != nil && !newer && time.Since(s.snap.load) < snapshotTTL {
		return s.snap.cur, nil
	}
	if s.repo == nil {
		return nil, httpx.NewError(503, 503, RefusedUnavailable)
	}
	providers, err := s.repo.AllProviders(ctx)
	var domains []Domain
	if err == nil {
		domains, err = s.repo.VerifiedDomains(ctx)
	}
	var retired map[string]struct{}
	if err == nil {
		retired, err = s.repo.retiredAliases(ctx)
	}
	if err == nil {
		next := &snapshot{byAlias: map[string]*Provider{}, byOrg: map[string]*Provider{}, domainOrg: map[string]string{}, retired: retired, tenants: map[string]struct{}{}, drafts: map[string]struct{}{}}
		for i := range providers {
			p := &providers[i]
			if tenant, ok := s.guestTenant(p); ok {
				next.tenants[tenant] = struct{}{}
			}
			if !p.Configured() {
				next.drafts[p.Alias] = struct{}{}
				continue
			}
			if _, gone := retired[p.Alias]; gone {
				continue
			}
			next.byAlias[p.Alias] = p
			next.byOrg[p.OrganizationID] = p
			if p.Active() && p.EnforceSSO {
				next.enforcing = append(next.enforcing, p)
			}
		}
		for _, d := range domains {
			next.domainOrg[d.Domain] = d.OrganizationID
		}
		s.snap.cur, s.snap.load = next, time.Now()
		return next, nil
	}
	if allowStale && s.snap.cur != nil && !newer { // retain the existing stale-rule policy, including retired aliases
		// On other replicas an outage can delay new revocations beyond the normal one-minute TTL.
		// A fresh or locally invalidated cache has no fallback and fails closed instead.
		s.log.Warn("sso: keeping the previous rules", "err", err)
		return s.snap.cur, nil
	}
	return nil, err
}

// unknown says whether rules without any provider lack this alias of an organization's provider.
func (n *snapshot) unknown(alias string) bool {
	_, gone := n.retired[alias]
	return len(n.byAlias) == 0 && user.OrgAlias(alias) != "" && !gone
}

func (s *Service) invalidate() {
	_ = s.snap.mu.lock(context.Background()) // never ends without the lock
	s.snap.cur = nil
	s.snap.mu.unlock()
}

// Guard decides whether an authenticated request may proceed. It returns "" or a refusal code. It
// runs on every request, before any handler, so a refused identity never gets a ProxCloud user.
func (s *Service) Guard(ctx context.Context, rc *httpx.RequestContext) string {
	return s.guard(ctx, rc, true)
}

// GuardVault is an additional check on the verified interactive customer
// session. No operator exemptions, non-interactive bearers or stale rules.
func (s *Service) GuardVault(ctx context.Context, rc *httpx.RequestContext, client string) string {
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" ||
		rc.Issuer == "" || rc.Issuer != s.opt.MainIssuer || !rc.SSOScope || client == "" || rc.Azp != client ||
		slices.Contains(s.opt.OperatorClients, client) {
		return RefusedScopeMissing
	}
	return s.guard(ctx, rc, false)
}

func (s *Service) guard(ctx context.Context, rc *httpx.RequestContext, allowStale bool) string {
	if rc == nil || rc.Sub == "" || rc.SigV4KeyID != "" || rc.Issuer != s.opt.MainIssuer || rc.ProjectToken.IsServiceAccount() {
		return "" // Tenant sign-in rules bind people, not operators in their own realm, HMAC keys or service accounts.
	}
	// An API token names no client, and an operator client that is not set up is "" in the list.
	operatorClient := rc.Azp != "" && slices.Contains(s.opt.OperatorClients, rc.Azp)
	if operatorClient && rc.IdP != "" {
		return s.refuse(rc, "", RefusedOperator, "") // only reachable when operators share the customer realm
	}
	snap, err := s.readSnapshot(ctx, allowStale, false)
	if err == nil && snap.unknown(rc.IdP) {
		snap, err = s.readSnapshot(ctx, allowStale, true)
	}
	if err != nil {
		return RefusedUnavailable
	}
	// identity_provider is a realm-wide session note: unknown aliases may be legitimate social
	// brokers added by the operator. Revoke only aliases durably retired from our provider docs,
	// before the no-org-providers shortcut; a prefix or an unknown alias is not a tombstone.
	// A draft's alias is refused too: Keycloak has its instance shortly before the first save is stored, and may keep it when
	// that save breaks off. An account made through it now would have no guest mark.
	_, gone := snap.retired[rc.IdP]
	_, draft := snap.drafts[rc.IdP]
	if rc.IdP != "" && (gone || draft) {
		return s.refuse(rc, "", RefusedIdPDisabled, "")
	}
	// The guest mark is read from the account and not concluded from the kept rules, which may be older than the first guest
	// or have lost the provider to an older version.
	var account *user.User
	if _, unmarked := s.unmarked.get(rc.Sub); !unmarked && !operatorClient {
		if account, err = s.users.FindBySub(ctx, rc.Sub); err != nil {
			return RefusedUnavailable
		}
		if account != nil && account.Guest == nil {
			s.unmarked.put(rc.Sub, true)
		} else if account == nil && rc.Entra != nil || account != nil && snap.unknown(account.SSOAlias) {
			if snap, err = s.readSnapshot(ctx, allowStale, true); err != nil {
				return RefusedUnavailable
			}
		}
		if code := s.guestSession(snap, rc, account); code != "" {
			orgID := ""
			if account != nil && account.Guest != nil {
				orgID = account.Guest.OrganizationID
				if rc.IdP != "" && rc.IdP != account.SSOAlias {
					rc = &httpx.RequestContext{Sub: rc.Sub} // don't audit another provider's alias or claims here
				}
			}
			return s.refuse(rc, orgID, code, "")
		}
	}
	// An alias that is no organization's may be a provider the operator added to the realm for
	// everybody. One the operator turned off or deleted is refused here, before the shortcut below:
	// Keycloak starts no new session through it, but the ones it already gave out keep refreshing.
	platform := false
	if rc.IdP != "" && snap.byAlias[rc.IdP] == nil {
		if !allowStale && user.OrgAlias(rc.IdP) != "" {
			return RefusedIdPDisabled
		}
		state, err := s.realmProvider(ctx, rc.IdP)
		if err != nil {
			if allowStale {
				s.log.Warn("sso: reading the realm's identity provider", "alias", rc.IdP, "err", err)
			}
			return RefusedUnavailable
		}
		if state == realmOff {
			return s.refuse(rc, "", RefusedIdPDisabled, "")
		}
		platform = state == realmOn
	}
	if len(snap.byAlias) == 0 || operatorClient {
		return ""
	}
	// Without the scope a brokered session looks like a local one. Only tokens from a client that
	// opted out can lack it, and only /mcp accepts foreign clients at all.
	if !rc.PAT && !rc.SSOScope {
		return s.refuse(rc, "", RefusedScopeMissing, "")
	}

	// Read fresh, not cached: a binding or membership that is a minute old is exactly the window an
	// attacker would use. Both are indexed lookups and only happen when SSO is in play for this token.
	// Enforcement needs the account too: which IdP provisioned it decides whose rule applies.
	if account == nil && (rc.IdP != "" || rc.PAT || len(snap.enforcing) > 0) {
		if account, err = s.users.FindBySub(ctx, rc.Sub); err != nil {
			return RefusedUnavailable
		}
	}
	email := rc.Email
	if rc.PAT {
		if account == nil {
			return s.refuse(rc, "", RefusedUnavailable, "")
		}
		email = account.Email
	}

	// The organization provider the account is bound to. Only an organization's alias binds.
	alias := ""
	if account != nil {
		alias = user.OrgAlias(account.SSOAlias)
	}

	switch {
	case platform:
		// A session of nobody's organization: no domain gate (it speaks for no domain) and nothing
		// to bind. It goes on to the enforcement loop exactly like a password session. It never
		// opens an account an organization's provider made, enforcing or not: such an account ends
		// when the organization removes the person at its provider, and a second way in outlives that.
		if alias != "" {
			orgID := ""
			if p := snap.byAlias[alias]; p != nil {
				orgID = p.OrganizationID
			}
			return s.refuse(rc, orgID, RefusedIdPMismatch, "")
		}
	case rc.IdP != "":
		p := snap.byAlias[rc.IdP]
		if p == nil || !p.Active() {
			return s.refuse(rc, "", RefusedIdPDisabled, "")
		}
		// A guest stays bound even if the provider now gives them an in-domain address.
		if account != nil && account.Guest != nil || !rc.EmailVerified || snap.domainOrg[domainOf(email)] != p.OrganizationID {
			if code, detail := s.guest(ctx, p, account, rc); code != "" {
				if p.GuestAccess != "" {
					// Never put a guest's unproven address in the organization's audit log.
					rc = &httpx.RequestContext{Sub: rc.Sub, IdP: p.Alias}
				}
				return s.refuse(rc, p.OrganizationID, code, detail)
			}
			if rc.EmailVerified {
				rc.EmailVerified = false
			}
			break // the organization's own account rules do not apply; enforcement still does
		}
		// An account belongs to the IdP that first provisioned it. A local account with no binding
		// yet can only be claimed when its existing email is already in this org's domains, since
		// the IdP can rewrite the current email claim at will.
		if account != nil {
			if alias != "" && alias != rc.IdP {
				return s.refuse(rc, p.OrganizationID, RefusedIdPMismatch, "")
			}
			if alias == "" && snap.domainOrg[domainOf(account.Email)] != p.OrganizationID {
				return s.refuse(rc, p.OrganizationID, RefusedIdPMismatch, "")
			}
		}
	}

	for _, p := range snap.enforcing {
		if !covered(p, snap.domainOrg[domainOf(email)], alias) || rc.IdP == p.Alias {
			continue
		}
		if slices.Contains(p.BreakGlassSubs, rc.Sub) {
			owner, err := s.policy.IsOwner(ctx, p.OrganizationID, rc.Sub)
			if err != nil {
				return RefusedUnavailable
			}
			if owner {
				s.auditOnce(rc, p.OrganizationID, actionBreakGlassUsed, audit.OutcomeSuccess, "", "")
				continue
			}
		}
		return s.refuse(rc, p.OrganizationID, RefusedRequired, "")
	}
	return ""
}

// GuardToken is Guard for a request that carries no session or API token, but a token which acts as sub: a member's registry
// token. It is judged as an API token of his.
func (s *Service) GuardToken(ctx context.Context, sub string) string {
	return s.Guard(ctx, &httpx.RequestContext{Sub: sub, Issuer: s.opt.MainIssuer, PAT: true})
}

// What the customer realm holds under an alias that is not an organization's.
const (
	realmUnknown = iota // a name in the product's own namespace: the realm is not asked
	realmOn             // a provider the operator added for everybody
	realmOff            // such a provider turned off, or no provider at all (deleted)
)

// realmProvider asks the realm itself, through the service account that manages the organizations'
// providers, so the operator lists nothing twice: adding a provider in Keycloak is enough, and
// turning it off or deleting it there ends its sessions here within a minute, with and without
// organization providers. "Not there" is refused like "turned off": were it accepted while no
// organization has a provider, deleting a turned-off provider would let its sessions back in.
// This ends sessions only. An API token of such an account names no provider and lives on, and
// so does, while no organization has a provider, a token without the proxcloud-sso scope on /mcp.
// "On" is realmState's; anything else is "off".
//
// An alias in the product's namespace is never one of these, whatever the realm holds: it is an
// organization's provider (or was, or is about to be) that this replica's rules do not know yet,
// and taking it for a provider of everybody would lift the verified-domain rule from it.
//
// ponytail: asked on the request path, one alias a minute, three seconds at most, and no stale
// answer is kept: while the Admin API does not answer, these sessions get sso_unavailable (they
// could not renew their tokens either). A background refresh if that ever shows.
func (s *Service) realmProvider(ctx context.Context, alias string) (int, error) {
	if user.OrgAlias(alias) != "" {
		return realmUnknown, nil
	}
	if state, ok := s.realm.get(alias); ok {
		return state, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rep, found, err := s.kc.GetIdP(ctx, alias)
	if err != nil {
		return realmUnknown, err
	}
	state := realmState(rep, found, alias)
	s.realm.put(alias, state)
	return state, nil
}

// realmState: on needs an answer that names the alias asked about, says enabled, and, for a kind whose
// fields the product pins, has Trust Email and sync mode at their pinned values (pinsHold). Changed by
// hand, they would let the provider vouch for addresses or rewrite them until the reconcile sets them
// back, so its sessions are refused in between.
func realmState(rep map[string]any, found bool, alias string) int {
	if found && rep["alias"] == alias && rep["enabled"] == true && pinsHold(rep) {
		return realmOn
	}
	return realmOff
}

// covered says whether an organization's SSO enforcement applies to a person: the organization's
// IdP provisioned the account, or the person's email is in one of the organization's verified
// domains (domainOrg is the organization holding the email's domain, "" when none does).
//
// Being a member is not enough. An organization adds a member by email with no consent from that
// person, so enforcement by membership let any organization lock a stranger out of every other
// organization they belong to, and delete their API tokens, by adding them and turning enforcement
// on. Both tests here are things the organization had to prove (a DNS record for the domain) or
// the person had to do (sign in through its IdP).
func covered(p *Provider, domainOrg, accountAlias string) bool {
	return domainOrg == p.OrganizationID || (accountAlias != "" && accountAlias == p.Alias)
}

func (s *Service) refuse(rc *httpx.RequestContext, orgID, code, detail string) string {
	s.auditOnce(rc, orgID, actionLoginRefused, audit.OutcomeFailure, code, detail)
	return code
}

// auditOnce writes at most one event per person, org and reason an hour: the guard sees every request.
func (s *Service) auditOnce(rc *httpx.RequestContext, orgID, action, outcome, code, detail string) {
	key := rc.Sub + "|" + orgID + "|" + action + "|" + code
	if detail != "" {
		key += "|" + detail
	}
	if !s.seen.add(key, true) {
		return
	}
	email, alias := rc.Email, rc.IdP
	if rc.Guest != nil && rc.Guest.OrganizationID != orgID {
		email, alias = "", "" // a partner's enforcement must not reveal the guest's provider
	}
	ev := audit.ClientUserEvent(rc.Sub, email)
	ev.EventContext, ev.Action, ev.ResourceType = audit.ContextOrganization, action, resourceSSO
	ev.ResourceID, ev.OrganizationID, ev.Outcome, ev.ErrorMessage = alias, orgID, outcome, code
	ev.ResourceMetadata = map[string]any{"email": email, "alias": alias}
	if detail != "" {
		ev.ResourceMetadata["detail"] = detail
	}
	s.audit.LogAsync(ev)
}

// ttlCache is a small map with expiry.
// ponytail: wiped wholesale at maxCacheEntries, an LRU if that ever shows up in latency.
type ttlCache[V any] struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]ttlEntry[V]
}

type ttlEntry[V any] struct {
	v   V
	exp time.Time
}

const maxCacheEntries = 50000

func newTTLCache[V any](ttl time.Duration) *ttlCache[V] {
	return &ttlCache[V]{ttl: ttl, m: map[string]ttlEntry[V]{}}
}

func (c *ttlCache[V]) get(k string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || time.Now().After(e.exp) {
		var zero V
		return zero, false
	}
	return e.v, true
}

// add records a key only once, even for concurrent requests.
func (c *ttlCache[V]) add(k string, v V) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok && !time.Now().After(e.exp) {
		return false
	}
	c.putLocked(k, v)
	return true
}

func (c *ttlCache[V]) put(k string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(k, v)
}

func (c *ttlCache[V]) putLocked(k string, v V) {
	if len(c.m) >= maxCacheEntries {
		c.m = map[string]ttlEntry[V]{}
	}
	c.m[k] = ttlEntry[V]{v: v, exp: time.Now().Add(c.ttl)}
}
