package sso

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/mail"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	protoOIDC = "oidc"
	protoSAML = "saml"

	defaultGroupsClaim = "groups"
	defaultScopes      = "openid email profile"
	maxBreakGlass      = 2
	maxClaimsPerOrg    = 20
	challengePrefix    = "_proxcloud-challenge."
	reconcileEvery     = 5 * time.Minute

	// Audit vocabulary of this package.
	resourceSSO            = "SSO"
	actionUpdated          = "sso.updated"
	actionRemoved          = "sso.removed"
	actionTested           = "sso.tested"
	actionDomainClaimed    = "sso.domain_claimed"
	actionDomainVerified   = "sso.domain_verified"
	actionDomainRemoved    = "sso.domain_removed"
	actionOperatorDisabled = "sso.operator_disabled"
	actionOperatorEnabled  = "sso.operator_enabled"
	actionLoginRefused     = "sso.login_refused"
	actionBreakGlassUsed   = "sso.break_glass_used"
	actionForeignRemoved   = "sso.foreign_user_removed"
	actionAutoProvisioned  = "member.auto_provisioned"
)

// Options configures a Service.
type Options struct {
	MainIssuer      string                                                   // the customer realm; tokens from other realms are not this package's business
	OperatorClients []string                                                 // operator client ids; a brokered session must never use them
	ReservedDomains []string                                                 // never claimable, subdomains and parents included
	AllowInternal   bool                                                     // development: IdPs on http and private addresses
	LookupTXT       func(ctx context.Context, name string) ([]string, error) // nil means DNS
	// Mail returns the portal's own mail settings (mail.Gateway) for the customer realm. Set it only for the
	// Keycloak ProxCloud installs: nil leaves the realm's mail server and "Forgot password" alone.
	Mail func(ctx context.Context) (cfg mail.Config, fromName string, ok bool, err error)
}

// Service holds the SSO business rules.
type Service struct {
	repo     *Repo
	kc       *KCAdmin
	crypt    *textcrypt.Encryptor
	orgs     *org.Repo
	policy   *org.Policy
	users    *user.Repo
	audit    *audit.Service
	pat      *pgdoc.Store
	projects org.ProjectMemberAdder
	log      *slog.Logger
	opt      Options
	fetch    *fetcher
	lookup   func(ctx context.Context, name string) ([]string, error)

	snap     snapshotCache
	seen     *ttlCache[bool] // de-duplicates audit events written from the request path
	realm    *ttlCache[int]  // what the realm holds under an alias that is no organization's (realmProvider)
	public   *ttlCache[[]PublicProvider]
	unmarked *ttlCache[bool] // people whose account is no guest's; the mark comes only with the first row, so it stays so
	reserved []string

	mappedGroupCheck func(context.Context, string, string) error
	missingAuthTime  rate.Sometimes
}

// SetMappedGroupCheck wires the delegation check without importing project. Nil means no mapped groups.
func (s *Service) SetMappedGroupCheck(check func(context.Context, string, string) error) {
	s.mappedGroupCheck = check
}

// NewService builds a Service. kc must be non-nil: without a service account the feature stays off
// and nothing constructs a Service at all.
func NewService(repo *Repo, kc *KCAdmin, crypt *textcrypt.Encryptor, orgs *org.Repo, policy *org.Policy, users *user.Repo,
	auditSvc *audit.Service, pat *pgdoc.Store, projects org.ProjectMemberAdder, log *slog.Logger, opt Options) *Service {
	reserved := make([]string, 0, len(opt.ReservedDomains))
	for _, d := range opt.ReservedDomains {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			reserved = append(reserved, d)
		}
	}
	lookup := opt.LookupTXT
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	return &Service{
		repo: repo, kc: kc, crypt: crypt, orgs: orgs, policy: policy, users: users, audit: auditSvc, pat: pat,
		projects: projects, log: log, opt: opt, fetch: newFetcher(opt.AllowInternal),
		lookup:          lookup,
		seen:            newTTLCache[bool](time.Hour),
		realm:           newTTLCache[int](snapshotTTL),
		public:          newTTLCache[[]PublicProvider](snapshotTTL),
		unmarked:        newTTLCache[bool](time.Hour),
		reserved:        reserved,
		missingAuthTime: rate.Sometimes{Interval: time.Hour},
	}
}

// ReservedFromURLs derives the operator's own domain from its public URLs: the host without its
// first label, or the host itself when it has only two. IP hosts yield nothing.
func ReservedFromURLs(urls ...string) []string {
	var out []string
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
			continue
		}
		labels := strings.Split(u.Hostname(), ".")
		if len(labels) < 2 {
			continue
		}
		if len(labels) > 2 {
			labels = labels[1:]
		}
		if d := strings.Join(labels, "."); !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func newAlias() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return user.OrgIdPPrefix + hex.EncodeToString(b)
}

func newToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "proxcloud-verify=" + hex.EncodeToString(b)
}

// domainOf returns the normalized domain of an email address, or "".
func domainOf(email string) string {
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(email[at+1:]))
}

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*\.[a-z]{2,}$`)

func normalizeDomain(raw string) (string, error) {
	d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if len(d) > 253 || !domainRe.MatchString(d) {
		return "", httpx.BadRequest("Invalid domain name")
	}
	return d, nil
}

func (s *Service) isReserved(domain string) bool {
	for _, r := range s.reserved {
		if domain == r || strings.HasSuffix(domain, "."+r) || strings.HasSuffix(r, "."+domain) {
			return true
		}
	}
	return false
}

// roleGrantable is the "SSO never creates admins" rule. It runs when the mapping is configured and
// again when it is used, because a custom role can gain permissions in between.
func (s *Service) roleGrantable(ctx context.Context, orgID, role string) error {
	if rbac.IsStaticRole(role) {
		if role != rbac.RoleMember && role != rbac.RoleBasic {
			return httpx.BadRequest("Role '" + role + "' cannot be granted through SSO")
		}
		return nil
	}
	def, err := s.orgs.FindRoleByOrgAndName(ctx, orgID, role)
	if err != nil {
		return err
	}
	if def == nil {
		return httpx.BadRequest("No role named '" + role + "' in this organization")
	}
	if rbac.Matches(def.Permissions, rbac.OrganizationManageMembers) || rbac.Matches(def.Permissions, rbac.OrganizationManageRoles) {
		return httpx.BadRequest("Role '" + role + "' can manage members or roles and cannot be granted through SSO")
	}
	if rbac.Matches(def.Permissions, rbac.IAMManage) {
		return httpx.BadRequest("Role '" + role + "' can manage service accounts and cannot be granted through SSO")
	}
	return nil
}

// checkRoleMapping checks the SSO limits on every save. A new mapping, a new domain and the start of provisioning
// also grant these roles to new people; resubmitting the same mapping on a provider edit does not.
func (s *Service) checkRoleMapping(ctx context.Context, sub string, p *Provider, grant bool) error {
	roles := append(slices.Collect(maps.Values(p.GroupRoleMap)), p.DefaultRole)
	slices.Sort(roles)
	for _, role := range slices.Compact(roles) {
		if err := s.roleGrantable(ctx, p.OrganizationID, role); err != nil {
			return err
		}
		if grant && role != rbac.RoleMember {
			if err := s.policy.RequireRoleWithinOwn(ctx, sub, p.OrganizationID, role); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkNewBasicMapping gates changes to role assignment, not sign-ins or edits to other provider settings.
func (s *Service) checkNewBasicMapping(ctx context.Context, was, next *Provider) error {
	if was != nil && was.DefaultRole == next.DefaultRole && maps.Equal(was.GroupRoleMap, next.GroupRoleMap) &&
		(len(next.GroupRoleMap) == 0 || was.GroupsClaim == next.GroupsClaim) {
		return nil
	}
	if next.DefaultRole == rbac.RoleBasic || slices.Contains(slices.Collect(maps.Values(next.GroupRoleMap)), rbac.RoleBasic) {
		return s.orgs.RequireRoleEnabled(ctx, rbac.RoleBasic)
	}
	return nil
}

// pickRole maps groups to a role: groups in sorted order, first mapped one wins, else the default.
func pickRole(p *Provider, groups []string) string {
	sorted := slices.Sorted(slices.Values(groups))
	for _, g := range sorted {
		if r, ok := p.GroupRoleMap[g]; ok {
			return r
		}
	}
	return p.DefaultRole
}

// PutRequest is the org admin's desired configuration. An empty ClientSecret keeps the stored one,
// and so does a nil DefaultProjectIDs (the field left out) the stored projects; [] clears them.
type PutRequest struct {
	Protocol          string            `json:"protocol"`
	DiscoveryURL      string            `json:"discoveryUrl"`
	ClientID          string            `json:"clientId"`
	ClientSecret      string            `json:"clientSecret"`
	Scopes            string            `json:"scopes"`
	ProviderName      string            `json:"providerName"`
	DefaultRole       string            `json:"defaultRole"`
	GroupsClaim       string            `json:"groupsClaim"`
	GroupRoleMap      map[string]string `json:"groupRoleMap"`
	DefaultProjectIDs *[]string         `json:"defaultProjectIds"`
	AutoProvision     bool              `json:"autoProvision"`
	GuestAccess       *string           `json:"guestAccess"` // nil keeps the stored setting
	TrustEmail        bool              `json:"trustEmail"`
	Enabled           bool              `json:"enabled"`
	EnforceSSO        bool              `json:"enforceSso"`
	BreakGlassSubs    []string          `json:"breakGlassSubs"`
}

// Every write of an SSO row goes through org.Repo.InOrganization (404 once the organization is deleted): a row left behind a
// deleted organization would hold its verified domain against every other one, and the delete refuses while there is one (it takes a draft with it).

// Draft returns the org's provider, creating the draft that reserves its alias on first sight.
func (s *Service) Draft(ctx context.Context, orgID string) (*Provider, error) {
	p, err := s.repo.ProviderForOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		if gone, err := s.repo.aliasRetired(ctx, p.Alias); err != nil {
			return nil, err
		} else if gone {
			return nil, errRetired
		}
		return p, nil
	}
	for {
		alias := newAlias()
		if gone, err := s.repo.aliasRetired(ctx, alias); err != nil {
			return nil, err
		} else if gone {
			continue // even a random collision must not reuse a permanently revoked alias
		}
		p = &Provider{OrganizationID: orgID, Alias: alias}
		break
	}
	if err := s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error { return s.repo.InsertProvider(ctx, p) }); err != nil {
		if pgdoc.IsDup(err) { // a concurrent first read won
			return s.repo.ProviderForOrg(ctx, orgID)
		}
		return nil, err
	}
	return p, nil
}

// Put validates and applies the configuration: Keycloak first, the database after, undoing a newly
// created Keycloak instance if the rest fails.
func (s *Service) Put(ctx context.Context, actor *user.User, orgID string, req PutRequest) (*Provider, error) {
	if !s.crypt.HasKey() {
		return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "SSO needs an encryption key to store the client secret")
	}
	if req.Protocol != protoOIDC && req.Protocol != protoSAML {
		return nil, httpx.BadRequest("Protocol must be oidc or saml")
	}
	if strings.TrimSpace(req.DiscoveryURL) == "" {
		return nil, httpx.BadRequest("A discovery or metadata URL is required")
	}
	if req.Protocol == protoOIDC && strings.TrimSpace(req.ClientID) == "" {
		return nil, httpx.BadRequest("A client id is required")
	}
	if a := req.GuestAccess; a != nil && *a != "" && *a != GuestsInvited && *a != GuestsAll {
		return nil, httpx.BadRequest("Guest access must be empty, invited or all")
	}
	if len(req.BreakGlassSubs) > maxBreakGlass {
		return nil, httpx.BadRequest("At most two break-glass owners are allowed")
	}
	for _, sub := range req.BreakGlassSubs {
		if owner, err := s.policy.IsOwner(ctx, orgID, sub); err != nil {
			return nil, err
		} else if !owner {
			return nil, httpx.BadRequest("Break-glass accounts must be owners of this organization")
		}
		if u, err := s.users.FindBySub(ctx, sub); err != nil {
			return nil, err
		} else if u != nil && u.Guest != nil {
			return nil, httpx.BadRequest("A guest cannot be a break-glass owner")
		}
	}

	p, err := s.Draft(ctx, orgID)
	if err != nil {
		return nil, err
	}
	req.DefaultRole = cmp.Or(req.DefaultRole, rbac.RoleMember)
	req.GroupsClaim = cmp.Or(strings.TrimSpace(req.GroupsClaim), defaultGroupsClaim)
	oldAccess := p.GuestAccess
	if req.GuestAccess != nil {
		p.GuestAccess = *req.GuestAccess
	}
	// Compare the whole rule: dropping a group can make another group or the default win.
	grant := p.DefaultRole != req.DefaultRole || !maps.Equal(p.GroupRoleMap, req.GroupRoleMap) ||
		len(req.GroupRoleMap) > 0 && p.GroupsClaim != req.GroupsClaim ||
		req.AutoProvision && (!p.AutoProvision || req.Enabled && !p.Enabled || p.GuestAccess == GuestsAll && oldAccess != GuestsAll)
	was := *p
	p.DefaultRole, p.GroupsClaim, p.GroupRoleMap = req.DefaultRole, req.GroupsClaim, req.GroupRoleMap
	if err := s.checkNewBasicMapping(ctx, &was, p); err != nil {
		return nil, err
	}
	if err := s.checkRoleMapping(ctx, actor.Sub, p, grant); err != nil {
		return nil, err
	}
	if req.DefaultProjectIDs != nil && len(*req.DefaultProjectIDs) > 0 {
		kept, err := s.orgs.ProjectIDsInOrg(ctx, orgID, *req.DefaultProjectIDs)
		if err != nil {
			return nil, err
		}
		seen, err := s.policy.VisibleProjectIDs(ctx, actor.Sub, orgID, *req.DefaultProjectIDs)
		if err != nil {
			return nil, err
		}
		// Nobody adds a project they cannot see. One that is in the list already stays: a save sends the whole list.
		for _, id := range *req.DefaultProjectIDs {
			if !slices.Contains(seen, id) && !(slices.Contains(kept, id) && slices.Contains(p.DefaultProjectIDs, id)) {
				return nil, httpx.BadRequest("Project IDs do not belong to this organization: " + id)
			}
		}
	}
	if p.OperatorDisabled && req.Enabled {
		return nil, httpx.Forbidden("This identity provider was disabled by the platform operator")
	}
	if !p.sameSource(req.Protocol, strings.TrimSpace(req.DiscoveryURL), strings.TrimSpace(req.ClientID)) {
		return nil, errSourceFixed
	}
	if req.EnforceSSO {
		if !req.Enabled || p.OperatorDisabled {
			return nil, httpx.BadRequest("Enforcing SSO needs an enabled identity provider")
		}
		if err := s.needVerifiedDomain(ctx, orgID); err != nil {
			return nil, err
		}
		if len(req.BreakGlassSubs) == 0 {
			return nil, httpx.BadRequest("Enforcing SSO needs a break-glass owner, or a broken IdP locks everyone out")
		}
	}

	secret := req.ClientSecret
	if secret == "" && p.ClientSecretEnc != "" {
		secret = s.crypt.Decrypt(p.ClientSecretEnc)
	}
	if req.Protocol == protoOIDC && secret == "" {
		return nil, httpx.BadRequest("A client secret is required")
	}

	wasEnforcing := p.Active() && p.EnforceSSO
	p.Protocol, p.DiscoveryURL, p.ClientID = req.Protocol, strings.TrimSpace(req.DiscoveryURL), strings.TrimSpace(req.ClientID)
	p.Scopes, p.ProviderName = strings.TrimSpace(req.Scopes), strings.TrimSpace(req.ProviderName)
	if req.DefaultProjectIDs != nil {
		p.DefaultProjectIDs = *req.DefaultProjectIDs
	}
	p.AutoProvision, p.TrustEmail, p.Enabled, p.EnforceSSO = req.AutoProvision, req.TrustEmail, req.Enabled, req.EnforceSSO
	p.BreakGlassSubs = req.BreakGlassSubs
	if p.ProviderName == "" {
		p.ProviderName = "Company SSO"
	}
	if p.Scopes == "" {
		p.Scopes = defaultScopes
	}
	if secret != "" {
		p.ClientSecretEnc = s.crypt.Encrypt(secret)
	}

	begins := p.Active() && p.EnforceSSO && !wasEnforcing
	if begins { // a table that is missing would end the transaction below
		for _, t := range s.tokens() {
			if err := t.Ensure(ctx); err != nil {
				return nil, err
			}
		}
	}

	imported, err := s.metadata(ctx, p)
	if err != nil {
		return nil, err
	}
	if p.GuestAccess != "" {
		p.Issuer = imported[issuerKey(p.Protocol)]
		if _, ok := s.guestTenant(p); !ok {
			return nil, httpx.BadRequest("Guests need a Microsoft Entra provider with the address of your own tenant")
		}
	}
	if err := s.repo.exclusive(ctx, orgID, p.Alias, true, func(stored *Provider) error {
		if err := s.checkNewBasicMapping(ctx, stored, p); err != nil {
			return err
		}
		checkMapped := s.mappedGroupCheck != nil && stored != nil &&
			(cmp.Or(stored.GroupsClaim, defaultGroupsClaim) != p.GroupsClaim || p.Active() && !stored.Active() ||
				p.GuestAccess != stored.GuestAccess && p.GuestAccess != "" && stored.GuestAccess != GuestsAll) // more people come in
		if checkMapped {
			if err := s.mappedGroupCheck(ctx, actor.Sub, orgID); err != nil {
				return err
			}
		}
		created, err := s.push(ctx, p, stored, imported, secret)
		if err != nil {
			return err
		}
		if err := s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
			if checkMapped {
				if err := s.mappedGroupCheck(ctx, actor.Sub, orgID); err != nil {
					return err
				}
			}
			if p.EnforceSSO { // again: the last one may have been removed since
				if err := s.needVerifiedDomain(ctx, orgID); err != nil {
					return err
				}
			}
			if err := s.repo.SaveProvider(ctx, p); err != nil || !begins {
				return err
			}
			return s.revokeMemberTokens(ctx, p)
		}); err != nil {
			if created {
				if delErr := s.kc.DeleteIdP(context.WithoutCancel(ctx), p.Alias); delErr != nil {
					s.log.Error("sso: could not undo a keycloak instance", "alias", p.Alias, "err", delErr)
				}
			} else if oldClaim := cmp.Or(stored.GroupsClaim, defaultGroupsClaim); oldClaim != p.GroupsClaim {
				// A sign-in during this window keeps its groups until its next sign-in or for at most seven days.
				if undoErr := s.kc.EnsureGroupsMapper(context.WithoutCancel(ctx), stored.Alias, stored.Protocol, oldClaim); undoErr != nil {
					s.log.Error("sso: could not restore the groups mapper", "alias", stored.Alias)
				}
			}
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.invalidate()
	meta := map[string]any{
		"alias": p.Alias, "protocol": p.Protocol, "enabled": p.Enabled, "enforceSso": p.EnforceSSO,
		"autoProvision": p.AutoProvision, "defaultRole": p.DefaultRole, "defaultProjectIds": p.DefaultProjectIDs,
		"secretChanged": req.ClientSecret != "",
	}
	if oldAccess != "" || p.GuestAccess != "" {
		meta["guestAccess"] = p.GuestAccess
	}
	s.auditOrg(actor, orgID, actionUpdated, meta)
	return p, nil
}

// needVerifiedDomain refuses to enforce SSO for an organization without a verified domain.
func (s *Service) needVerifiedDomain(ctx context.Context, orgID string) error {
	ds, err := s.repo.DomainsForOrg(ctx, orgID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(ds, func(d Domain) bool { return d.VerifiedAt != nil }) {
		return httpx.BadRequest("Enforcing SSO needs at least one verified domain")
	}
	return nil
}

// errSourceFixed: accounts are linked to a provider's alias, so what stands behind the alias never changes. A removed
// provider takes its links along, and the next one has a new alias, to which an existing account is linked only after a
// sign-in to it (orgFirstLogin).
var errSourceFixed = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"The protocol, metadata URL, client ID and issuer of an identity provider cannot be changed. Remove the provider and add it again")

var errSaving = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"Another change of this identity provider was made at the same time. Try again")

var errRetired = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"SSO deletion has started; retry deleting it before configuring a new provider")

// issuerKey is the field of a Keycloak instance that names who signs: the OIDC issuer or the SAML entity ID.
func issuerKey(protocol string) string {
	if protocol == protoSAML {
		return "idpEntityId"
	}
	return "issuer"
}

// signingCertificate is the field of a SAML instance with the certificates its answers are checked against, separated
// by commas. Keycloak checks nothing unless validateSignature is "true", which its metadata import sets only when the
// metadata names a certificate or asks for signed requests; with the check on and no certificate it refuses every answer.
const signingCertificate = "signingCertificate"

const noSigningCert = "names no signing certificate, which is needed to check who signed a sign-in. " +
	"Publish the certificate in the metadata of your identity provider and try again"

func hasSigningCert(v string) bool { return strings.Trim(v, ", \t\r\n") != "" }

// metadata reads and checks what stands behind the provider's metadata URL, as the configuration of a Keycloak instance.
// The tenant's server decides how long that takes, so it runs outside Repo.exclusive.
func (s *Service) metadata(ctx context.Context, p *Provider) (map[string]string, error) {
	doc, err := s.fetch.get(ctx, p.DiscoveryURL)
	if err != nil {
		return nil, httpx.BadRequest("Identity provider metadata: " + err.Error())
	}
	imported, err := s.kc.ImportConfig(ctx, p.Protocol, doc)
	if err != nil {
		s.log.Warn("sso: metadata import refused", "alias", p.Alias, "err", err)
		return nil, httpx.BadRequest("Identity provider metadata could not be parsed")
	}
	if len(imported) == 0 {
		return nil, httpx.BadRequest("Identity provider metadata could not be parsed")
	}
	if imported[issuerKey(p.Protocol)] == "" {
		return nil, httpx.BadRequest("Identity provider metadata names no issuer or entity ID")
	}
	if p.Protocol == protoSAML && !hasSigningCert(imported[signingCertificate]) {
		return nil, httpx.BadRequest("Identity provider metadata " + noSigningCert)
	}
	// These are the URLs Keycloak will call at login, chosen by the tenant through the document.
	for _, key := range []string{"authorizationUrl", "tokenUrl", "userInfoUrl", "jwksUrl", "logoutUrl",
		"singleSignOnServiceUrl", "singleLogoutServiceUrl", "artifactResolutionServiceUrl"} {
		if v := imported[key]; v != "" {
			if err := s.fetch.checkURL(ctx, v); err != nil {
				return nil, httpx.BadRequest("Identity provider metadata: " + key + ": " + err.Error())
			}
		}
	}
	return imported, nil
}

// push writes the provider to Keycloak, inside Repo.exclusive. created tells whether the instance is new. A configured
// provider keeps its issuer, also when its instance is lost: metadata that names another one, or a lost instance whose
// issuer was never recorded, is refused (errSourceFixed) and changes nothing.
func (s *Service) push(ctx context.Context, p, stored *Provider, imported map[string]string, secret string) (created bool, err error) {
	if stored == nil || !stored.savedAt().Equal(p.savedAt()) { // changed since p was read
		return false, errSaving
	}
	rep := representation(p, imported, secret, s.orgFirstLogin(ctx))
	existing, found, err := s.kc.GetIdP(ctx, p.Alias)
	if err != nil {
		return false, keycloakError(err)
	}
	key := issuerKey(p.Protocol)
	if stored.Configured() {
		issuer := stored.Issuer
		if issuer == "" && found {
			issuer = str(cfgOf(existing)[key])
		}
		if issuer != imported[key] {
			return false, errSourceFixed
		}
	}
	p.Issuer = imported[key]
	if found && !stored.Configured() { // left by a first save that failed: it goes, with any link made to it
		if err := s.kc.DeleteIdP(ctx, p.Alias); err != nil {
			return false, keycloakError(err)
		}
		found = false
	}
	p.MarksAccounts = stored.MarksAccounts
	if !stored.Configured() { // nobody has an account of it yet
		if p.MarksAccounts, err = s.kc.originDeclared(ctx); err != nil {
			return false, keycloakError(err)
		}
	}
	off := !found || existing["enabled"] != true // also one that a save which broke off left without its mappers
	if off {
		rep["enabled"] = false // until it has its mappers, or an account made in between has no mark
	}
	if found {
		if p.TrustEmail { // before Trust Email is on, so that no account is made without the mark
			if err := s.kc.EnsureOriginMapper(ctx, p.Alias, true); err != nil {
				return false, keycloakError(err)
			}
		}
		rep["internalId"] = existing["internalId"]
		if existing["firstBrokerLoginFlowAlias"] == flowFirstLogin {
			rep["firstBrokerLoginFlowAlias"] = flowFirstLogin // never back, also when the flows cannot be read
		}
		err = s.kc.UpdateIdP(ctx, p.Alias, rep)
	} else {
		err = s.kc.CreateIdP(ctx, rep)
	}
	if err != nil {
		return false, keycloakError(err)
	}
	if off && p.Active() {
		err = s.syncInstance(ctx, p, "") // the mappers, then on
	} else {
		err = s.ensureMappers(ctx, p)
	}
	if err != nil {
		if !found {
			_ = s.kc.DeleteIdP(context.WithoutCancel(ctx), p.Alias)
		}
		return false, keycloakError(err)
	}
	return !found, nil
}

// ensureMappers gives the provider's instance every mapper it needs.
func (s *Service) ensureMappers(ctx context.Context, p *Provider) error {
	if err := s.kc.EnsureGroupsMapper(ctx, p.Alias, p.Protocol, cmp.Or(p.GroupsClaim, defaultGroupsClaim)); err != nil {
		return err
	}
	if err := s.kc.EnsureOriginMapper(ctx, p.Alias, p.TrustEmail); err != nil {
		return err
	}
	if _, entra := s.guestTenant(p); entra && p.GuestAccess != "" {
		return s.kc.EnsureEntraMappers(ctx, p.Alias)
	}
	return nil
}

// keycloakError hides what Keycloak or the transport said: it names internal addresses. The log has it.
func keycloakError(err error) error {
	return httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, "The identity service did not complete the request. Check the settings and try again. If it goes on, ask your operator: the API log has the reason.").WithCause(err)
}

// orgFirstLogin names the first-login flow of an organization's provider: the realm job's, which links an
// existing account only after a sign-in to it (no mail link, no profile page, no automatic link), when the
// realm has it. Keycloak refuses an instance that names a missing flow, so without it (realm job not run,
// or the flows unreadable) a new provider gets Keycloak's stock flow, said in the log and in the operator's
// list of providers for everybody; push keeps an instance already on the realm job's flow.
func (s *Service) orgFirstLogin(ctx context.Context) string {
	flows, err := s.kc.FlowAliases(ctx)
	if err != nil || !flows[flowFirstLogin] {
		s.log.Warn("sso: the realm has no flow "+flowFirstLogin+" or it cannot be read: organization providers get Keycloak's stock first-login flow", "err", err)
		return stockFirstLogin
	}
	return flowFirstLogin
}

// representation builds the Keycloak instance. The IdP stays hidden from the shared login page and
// goes through firstLogin (orgFirstLogin).
func representation(p *Provider, imported map[string]string, secret, firstLogin string) map[string]any {
	cfg := map[string]string{}
	for k, v := range imported {
		cfg[k] = v
	}
	// IMPORT: with FORCE a later sign-in gives an existing account the address the provider sends then, and Trust Email calls
	// it verified. The mappers that follow the provider at every sign-in have their own FORCE.
	cfg["syncMode"], cfg[showInAccount] = "IMPORT", whenLinked
	cfg["validateSignature"] = "true"
	if p.Protocol == protoSAML {
		cfg["nameIDPolicyFormat"] = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
		cfg["principalType"] = "SUBJECT"
	} else {
		cfg["clientId"] = p.ClientID
		cfg["clientSecret"] = secret
		cfg["clientAuthMethod"] = "client_secret_post"
		cfg["defaultScope"] = p.Scopes
		cfg["pkceEnabled"] = "true"
		cfg["pkceMethod"] = "S256"
		cfg["useJwksUrl"] = "true"
	}
	return map[string]any{
		"alias":                     p.Alias,
		"providerId":                p.Protocol,
		"displayName":               p.ProviderName,
		"enabled":                   p.Active(),
		"hideOnLogin":               true,
		"trustEmail":                p.TrustEmail,
		"storeToken":                false,
		"addReadTokenRoleOnCreate":  false,
		"authenticateByDefault":     false,
		"linkOnly":                  false,
		"firstBrokerLoginFlowAlias": firstLogin,
		"config":                    cfg,
	}
}

// Delete permanently retires the alias before removing the broker and the org's configuration.
// A partial failure keeps the alias refused; retry Delete to finish cleanup. Verified domains stay
// claimed, and users are released from the binding so a future IdP (with a new alias) can provision.
func (s *Service) Delete(ctx context.Context, actor *user.User, orgID string) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err // the retirement must commit before any external effect, not with a caller's tx
	}
	p, err := s.repo.ProviderForOrg(ctx, orgID)
	if err != nil {
		return err
	}
	if p == nil {
		return httpx.NotFound("SSO is not configured")
	}
	if err := s.checkGuestOwners(ctx, p); err != nil {
		return err
	}
	// Only a stored, platform-issued alias is retired, never an arbitrary token claim. Commit the
	// fence first: deleting a Keycloak broker need not invalidate its existing or refreshable sessions.
	err = s.repo.retireAlias(ctx, p.Alias)
	s.invalidate() // do not keep a cached allow on this replica, including after a failed/uncertain write
	if err != nil {
		return err
	}
	if err := s.repo.locked(ctx, orgID, p.Alias, false, func(stored *Provider) error {
		if stored == nil {
			return nil // another removal finished it
		}
		if stored.Configured() {
			if err := s.removeBroker(ctx, stored); err != nil {
				return keycloakError(err)
			}
		}
		if err := s.removeGuests(ctx, actor, stored); err != nil {
			return err
		}
		return s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
			if err := s.users.ClearSSOAlias(ctx, stored.Alias); err != nil {
				return err
			}
			if err := s.repo.DeleteProvider(ctx, stored.ID); err != nil {
				return err
			}
			return s.orgs.Access().DropProvider(ctx, orgID)
		})
	}); err != nil {
		return err
	}
	s.invalidate()
	s.auditOrg(actor, orgID, actionRemoved, map[string]any{"alias": p.Alias})
	return nil
}

// removeBroker turns the instance off, so that no sign-in makes another account, removes the foreign accounts made
// through it that hold nothing, of any age, and deletes it. Deleting it takes the links along, after which nothing tells
// those accounts from others and each would hold its address for good: an account that cannot be checked ends the removal.
func (s *Service) removeBroker(ctx context.Context, p *Provider) error {
	rep, found, err := s.kc.GetIdP(ctx, p.Alias)
	if err != nil || !found { // gone, and the links with it: an earlier try came this far
		return err
	}
	if rep["enabled"] != false {
		rep["enabled"] = false
		if err := s.kc.UpdateIdP(ctx, p.Alias, rep); err != nil {
			return err
		}
	}
	snap, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	if err := s.sweep(ctx, p.Alias, true, snap.foreignTo(p.OrganizationID)); err != nil {
		return err
	}
	if !p.MarksAccounts { // the links that tell whose proof it is go with the instance
		if err := s.unseenAccounts(ctx, p.Alias, s.kc.MarkEmailUnverified); err != nil {
			return err
		}
	}
	return s.kc.DeleteIdP(ctx, p.Alias)
}

var errGuestOnlyOwners = httpx.NewError(http.StatusConflict, http.StatusConflict, "Make somebody who is not a guest an owner first")

func (s *Service) checkGuestOwners(ctx context.Context, p *Provider) error {
	subs, err := s.users.GuestSubs(ctx, p.Alias)
	if err != nil || len(subs) == 0 {
		return err
	}
	members, err := s.orgs.Members(ctx, p.OrganizationID)
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.Role() == rbac.RoleOwner && !slices.Contains(subs, m.Sub) {
			return nil
		}
	}
	return errGuestOnlyOwners
}

// removeGuests runs after retirement, which keeps their sessions and tokens refused
// if cleanup does not finish. Retrying is safe even when the broker is already gone.
func (s *Service) removeGuests(ctx context.Context, actor *user.User, p *Provider) error {
	subs, err := s.users.GuestSubs(ctx, p.Alias)
	if err != nil || len(subs) == 0 {
		return err
	}
	sandboxKeys := s.pat.DB().C("sandbox_api_keys") // enforcement only refuses these, and the person may become break-glass
	for _, t := range append(s.tokens(), sandboxKeys) {
		if err := t.Ensure(ctx); err != nil {
			return err
		}
	}
	if err := s.revokeTokens(ctx, subs); err != nil {
		return err
	}
	if _, err := sandboxKeys.DeleteMany(ctx, pgdoc.M{"sub": pgdoc.M{"$in": subs}}); err != nil {
		return err
	}
	for _, sub := range subs {
		account, err := s.users.FindBySub(ctx, sub)
		if err != nil {
			return err
		}
		removed, err := s.orgs.RemoveMemberChecked(ctx, p.OrganizationID, sub, nil)
		if errors.Is(err, org.ErrLastOwner) {
			return errGuestOnlyOwners // ownership changed since the preflight
		}
		if err != nil {
			return err
		}
		if removed != nil {
			ev := s.orgEvent(actor, p.OrganizationID, audit.ActionRemoveMember,
				org.MemberSnapshot(p.OrganizationID, sub, account, "oldRole", removed.Role()))
			ev.ResourceType = audit.ResourceOrganization
			s.audit.LogAsync(ev)
		}
		if err := s.kc.MarkEmailUnverified(ctx, sub); err != nil {
			return keycloakError(err)
		}
	}
	return nil
}

// TestResult is the outcome of a connectivity test; failures are data, never a 500.
type TestResult struct {
	OK     bool   `json:"ok"`
	Issuer string `json:"issuer,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Test fetches the discovery document or metadata behind the SSRF guard and checks its shape.
func (s *Service) Test(ctx context.Context, actor *user.User, orgID, protocol, rawURL string) TestResult {
	res := func() TestResult {
		doc, err := s.fetch.get(ctx, strings.TrimSpace(rawURL))
		if err != nil {
			return TestResult{Error: err.Error()}
		}
		if protocol == protoSAML {
			imported, err := s.kc.ImportConfig(ctx, protoSAML, doc)
			if err != nil || len(imported) == 0 {
				return TestResult{Error: "not SAML metadata"}
			}
			if !hasSigningCert(imported[signingCertificate]) {
				return TestResult{Error: "the metadata " + noSigningCert}
			}
			return TestResult{OK: true}
		}
		var d struct {
			Issuer string `json:"issuer"`
			Auth   string `json:"authorization_endpoint"`
			Token  string `json:"token_endpoint"`
		}
		if json.Unmarshal(doc, &d) != nil || d.Issuer == "" || d.Auth == "" || d.Token == "" {
			return TestResult{Error: "not an OpenID Connect discovery document"}
		}
		return TestResult{OK: true, Issuer: d.Issuer}
	}()
	// The host alone: a typed URL can hold a password or a token, and every member reads the audit log. Redacted would
	// keep a token in the query and the password of a mistyped URL.
	host := ""
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		host = u.Hostname()
	}
	s.auditOrg(actor, orgID, actionTested, map[string]any{"host": host, "ok": res.OK})
	return res
}

// ClaimDomain records a pending claim. Reserved domains and domains another organization already
// verified are refused without naming that organization.
func (s *Service) ClaimDomain(ctx context.Context, actor *user.User, orgID, raw string) (*Domain, error) {
	domain, err := normalizeDomain(raw)
	if err != nil {
		return nil, err
	}
	if s.isReserved(domain) {
		return nil, httpx.BadRequest("This domain is reserved")
	}
	owner, err := s.repo.VerifiedOwner(ctx, domain)
	if err != nil {
		return nil, err
	}
	if owner != "" && owner != orgID {
		return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "This domain is already claimed")
	}
	if existing, err := s.repo.FindClaim(ctx, orgID, domain); err != nil || existing != nil {
		return existing, err
	}
	d := &Domain{Domain: domain, OrganizationID: orgID, Token: newToken()}
	if err := s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
		claims, err := s.repo.DomainsForOrg(ctx, orgID) // under the lock, so that two claims do not count the same
		if err != nil {
			return err
		}
		if len(claims) >= maxClaimsPerOrg {
			return httpx.BadRequest("Too many domains")
		}
		return s.repo.InsertClaim(ctx, d)
	}); err != nil {
		if pgdoc.IsDup(err) {
			return s.repo.FindClaim(ctx, orgID, domain)
		}
		return nil, err
	}
	s.auditOrg(actor, orgID, actionDomainClaimed, map[string]any{"domain": domain})
	return d, nil
}

// VerifyDomain checks the TXT record; a second organization loses to the unique index.
func (s *Service) VerifyDomain(ctx context.Context, actor *user.User, orgID, raw string) (*Domain, error) {
	domain, err := normalizeDomain(raw)
	if err != nil {
		return nil, err
	}
	d, err := s.repo.FindClaim(ctx, orgID, domain)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, httpx.NotFound("This domain is not claimed by this organization")
	}
	if d.VerifiedAt != nil {
		return d, nil
	}
	if s.isReserved(domain) { // reserved after the claim was made
		return nil, httpx.BadRequest("This domain is reserved")
	}
	records, err := s.lookup(ctx, challengePrefix+domain)
	if err != nil || !slices.Contains(records, d.Token) {
		return nil, httpx.BadRequest("The TXT record was not found at " + challengePrefix + domain)
	}
	if err := s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
		// A newly verified domain inherits the provider's mapping. Read it under the same lock as Put.
		p, err := s.repo.ProviderForOrg(ctx, orgID)
		if err != nil {
			return err
		}
		if p != nil && p.Configured() {
			if err := s.checkRoleMapping(ctx, actor.Sub, p, true); err != nil {
				return err
			}
			if s.mappedGroupCheck != nil {
				if err := s.mappedGroupCheck(ctx, actor.Sub, orgID); err != nil {
					return err
				}
			}
		}
		return s.repo.MarkVerified(ctx, d)
	}); err != nil {
		if pgdoc.IsDup(err) {
			return nil, httpx.NewError(http.StatusConflict, http.StatusConflict, "This domain is already claimed")
		}
		return nil, err
	}
	s.invalidate()
	s.auditOrg(actor, orgID, actionDomainVerified, map[string]any{"domain": domain})
	return d, nil
}

// RemoveDomain drops a claim. The last verified domain of an enforcing org stays: without it the
// org's own IdP could no longer log anyone in while enforcement keeps everyone else out.
func (s *Service) RemoveDomain(ctx context.Context, actor *user.User, orgID, raw string) error {
	domain, err := normalizeDomain(raw)
	if err != nil {
		return err
	}
	// Under the organization's lock: two removals do not each count the other's domain, and Put checks again there.
	if err := s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
		p, err := s.repo.ProviderForOrg(ctx, orgID)
		if err != nil {
			return err
		}
		if p != nil && p.EnforceSSO {
			ds, err := s.repo.DomainsForOrg(ctx, orgID)
			if err != nil {
				return err
			}
			verified := slices.DeleteFunc(ds, func(d Domain) bool { return d.VerifiedAt == nil || d.Domain == domain })
			if len(verified) == 0 {
				return httpx.BadRequest("Turn off SSO enforcement before removing the last verified domain")
			}
		}
		removed, err := s.repo.DeleteClaim(ctx, orgID, domain)
		if err != nil {
			return err
		}
		if !removed {
			return httpx.NotFound("This domain is not claimed by this organization")
		}
		return nil
	}); err != nil {
		return err
	}
	s.invalidate()
	s.auditOrg(actor, orgID, actionDomainRemoved, map[string]any{"domain": domain})
	return nil
}

// Discovery is what the login page learns about an email: nothing that identifies the org.
type Discovery struct {
	Found        bool   `json:"found"`
	Alias        string `json:"alias,omitempty"`
	ProviderName string `json:"providerName,omitempty"`
}

// Discover maps an email to its organization's IdP. Only verified domains and active IdPs count.
func (s *Service) Discover(ctx context.Context, email string) Discovery {
	snap, err := s.snapshot(ctx)
	if err != nil {
		return Discovery{}
	}
	p := snap.byOrg[snap.domainOrg[domainOf(email)]]
	if p == nil || !p.Active() {
		return Discovery{}
	}
	return Discovery{Found: true, Alias: p.Alias, ProviderName: p.ProviderName}
}

// DiscoverGuest finds a guest sign-in provider without revealing the invitation or its address.
func (s *Service) DiscoverGuest(ctx context.Context, invitation, alias string) Discovery {
	if s.repo == nil || invitation == "" && alias == "" {
		return Discovery{}
	}
	filter := pgdoc.M{"alias": alias}
	if invitation != "" {
		inv, err := s.orgs.PendingInvite(ctx, invitation)
		if err != nil || inv == nil {
			return Discovery{}
		}
		domain := domainOf(user.NormalEmail(inv.Email))
		if domain == "" || s.isReserved(domain) {
			return Discovery{}
		}
		if owner, err := s.repo.VerifiedOwner(ctx, domain); err != nil || owner != "" {
			return Discovery{}
		}
		filter = pgdoc.M{"organizationId": inv.OrganizationID}
	}
	p, err := s.repo.findProvider(ctx, filter)
	if err != nil || p == nil || !p.Active() || p.GuestAccess == "" {
		return Discovery{}
	}
	if _, ok := s.guestTenant(p); !ok {
		return Discovery{}
	}
	if retired, err := s.repo.aliasRetired(ctx, p.Alias); err != nil || retired {
		return Discovery{}
	}
	return Discovery{Found: true, Alias: p.Alias, ProviderName: p.ProviderName}
}

// OutsideRequiredSSO reports whether orgID requires SSO (an active provider with enforcement on) and
// email is outside its verified domains. A project invitation to such an address needs
// organization:manage_members (projectinvite, TD3). The domain is read from user.NormalEmail's form,
// so a look-alike of a verified domain is outside.
func (s *Service) OutsideRequiredSSO(ctx context.Context, orgID, email string) (bool, error) {
	snap, err := s.snapshot(ctx)
	if err != nil {
		return false, err
	}
	if p := snap.byOrg[orgID]; p == nil || !p.Active() || !p.EnforceSSO {
		return false, nil
	}
	e := user.NormalEmail(email)
	at := strings.LastIndexByte(e, '@')
	return at < 0 || snap.domainOrg[e[at+1:]] != orgID, nil
}

// Provision is the JIT step, run from POST /user after the guard already accepted the token.
// An existing member's role never changes. Provider groups are synchronized for both new and existing members.
func (s *Service) Provision(ctx context.Context, rc *httpx.RequestContext, u *user.User) error {
	if rc == nil || rc.IdP == "" {
		return nil
	}
	snap, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	p := snap.byAlias[rc.IdP]
	if rc.Guest != nil {
		// A stale "all" must not turn a pending invitation into membership.
		p, err = s.repo.ProviderForOrg(ctx, rc.Guest.OrganizationID)
		if err != nil || p == nil || p.Alias != rc.IdP || !p.Active() || p.GuestAccess == "" {
			return err
		}
	}
	if p == nil {
		return nil
	}
	if p.AutoProvision && (rc.Guest == nil || p.GuestAccess == GuestsAll) {
		if err := s.provisionMember(ctx, p, rc, u); err != nil {
			return err
		}
	}
	if err := s.syncProviderGroups(ctx, p.OrganizationID, rc, u); err != nil {
		// Do not log claim contents or database errors that can contain row data.
		s.log.Warn("sso: could not synchronize provider groups", "org", p.OrganizationID)
	}
	return nil
}

func (s *Service) provisionMember(ctx context.Context, p *Provider, rc *httpx.RequestContext, u *user.User) error {
	// A guard may have accepted an older snapshot just before deletion on another replica. Do not
	// grant membership from that snapshot once the primary has a durable retirement fence.
	if gone, err := s.repo.aliasRetired(ctx, p.Alias); err != nil {
		return err
	} else if gone {
		return nil
	}
	member, err := s.orgs.FindMember(ctx, p.OrganizationID, u.Sub)
	if err != nil || member != nil {
		return err
	}
	role := pickRole(p, rc.IdPGroups)
	if err := s.roleGrantable(ctx, p.OrganizationID, role); err != nil {
		ev := s.orgEvent(u, p.OrganizationID, actionAutoProvisioned, map[string]any{"alias": p.Alias, "role": role})
		ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, err.Error()
		s.audit.LogAsync(ev)
		return nil
	}
	meta := map[string]any{"alias": p.Alias, "role": role, "email": u.Email}
	if g := rc.Guest; g != nil {
		meta["tenantId"], meta["objectId"], meta["homeTenantId"] = g.TenantID, g.ObjectID, g.HomeTenantID
	}
	if err := s.users.GrantToGuest(ctx, u, func(ctx context.Context) error {
		if _, err := s.orgs.AddMember(ctx, p.OrganizationID, u.Sub, role); err != nil {
			return err
		}
		if len(p.DefaultProjectIDs) > 0 && s.projects != nil {
			// A project deleted or moved since the list was saved is left out, not a reason to join none.
			ids, err := s.orgs.ProjectIDsInOrg(ctx, p.OrganizationID, p.DefaultProjectIDs)
			if err == nil {
				meta["projectIds"] = ids
				err = s.projects.AddMemberToOrgProjects(ctx, p.OrganizationID, u.Sub, ids)
			}
			if err != nil {
				s.log.Warn("sso: default projects not applied", "org", p.OrganizationID, "err", err)
			}
		}
		return nil
	}); err != nil {
		if pgdoc.IsDup(err) || errors.Is(err, user.ErrGuestReleased) { // a concurrent login provisioned it, or the provider went
			return nil
		}
		return err
	}
	s.audit.LogAsync(s.orgEvent(u, p.OrganizationID, actionAutoProvisioned, meta))
	return nil
}

// OnMemberRemoved revokes the API and registry tokens of someone removed from an enforcing org, when that
// org's enforcement applied to them (covered). The tokens of a person the org merely added, whose
// account and address are their own, are not the org's to delete: they work in other organizations.
func (s *Service) OnMemberRemoved(ctx context.Context, orgID, sub string) {
	p, err := s.repo.ProviderForOrg(ctx, orgID)
	if err != nil || p == nil || !p.Active() || !p.EnforceSSO {
		return
	}
	subs, err := s.coveredSubs(ctx, p, []string{sub})
	if err != nil {
		s.log.Error("sso: revoking API tokens", "sub", sub, "err", err)
		return
	}
	if len(subs) == 0 {
		return
	}
	if err := s.revokeTokens(ctx, subs); err != nil {
		s.log.Error("sso: revoking API tokens", "sub", sub, "err", err)
	}
}

// tokens are the tables of credentials that can act as a person.
func (s *Service) tokens() []*pgdoc.Store {
	return []*pgdoc.Store{s.pat, s.pat.DB().C("registry_tokens"), s.pat.DB().C("access_tokens")}
}

// revokeTokens deletes the tokens of these people. Those of a service account, a cluster or a build are nobody's and have no sub.
// One table that fails keeps no token in the other, unless the caller has a transaction.
func (s *Service) revokeTokens(ctx context.Context, subs []string) (err error) {
	for _, t := range s.tokens() {
		filter := pgdoc.M{"sub": pgdoc.M{"$in": subs}}
		if t.Name() == "access_tokens" {
			filter = pgdoc.M{"principal.type": "user", "principal.id": pgdoc.M{"$in": subs}}
		}
		_, e := t.DeleteMany(ctx, filter)
		err = errors.Join(err, e)
	}
	return err
}

// coveredSubs keeps the subs the provider's enforcement applies to (covered). Someone with no
// account has no address and no binding to judge by, and is left out.
func (s *Service) coveredSubs(ctx context.Context, p *Provider, subs []string) ([]string, error) {
	out := make([]string, 0, len(subs))
	for _, sub := range subs {
		u, err := s.users.FindBySub(ctx, sub)
		if err != nil {
			return nil, err
		}
		if u == nil {
			continue
		}
		owner := ""
		if d := domainOf(u.Email); d != "" {
			if owner, err = s.repo.VerifiedOwner(ctx, d); err != nil {
				return nil, err
			}
		}
		if covered(p, owner, u.SSOAlias) {
			out = append(out, sub)
		}
	}
	return out, nil
}

// revokeMemberTokens runs in the transaction that turns enforcement on, so that it is not on with a token left. The guard refuses
// these tokens anyway; deleting them means they do not come back to life if enforcement is ever turned off. Only the members the
// enforcement applies to (covered) lose theirs: the guard refuses nobody else.
func (s *Service) revokeMemberTokens(ctx context.Context, p *Provider) error {
	members, err := s.orgs.Members(ctx, p.OrganizationID)
	if err != nil {
		return err
	}
	subs := make([]string, 0, len(members))
	for _, m := range members {
		if !slices.Contains(p.BreakGlassSubs, m.Sub) {
			subs = append(subs, m.Sub)
		}
	}
	if subs, err = s.coveredSubs(ctx, p, subs); err != nil || len(subs) == 0 {
		return err
	}
	return s.revokeTokens(ctx, subs)
}

// OperatorView is one row of the operator's list.
type OperatorView struct {
	OrganizationID   string   `json:"organizationId"`
	OrganizationName string   `json:"organizationName,omitempty"`
	Alias            string   `json:"alias"`
	Protocol         string   `json:"protocol"`
	ProviderName     string   `json:"providerName"`
	Enabled          bool     `json:"enabled"`
	EnforceSSO       bool     `json:"enforceSso"`
	OperatorDisabled bool     `json:"operatorDisabled"`
	GuestAccess      string   `json:"guestAccess"`
	Domains          []string `json:"domains"`
}

// OperatorList returns every configured provider, drafts excluded, with its verified domains.
func (s *Service) OperatorList(ctx context.Context) ([]OperatorView, error) {
	providers, err := s.repo.AllProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]OperatorView, 0, len(providers))
	for i := range providers {
		p := &providers[i]
		if !p.Configured() {
			continue
		}
		v := OperatorView{OrganizationID: p.OrganizationID, Alias: p.Alias, Protocol: p.Protocol, ProviderName: p.ProviderName,
			Enabled: p.Enabled, EnforceSSO: p.EnforceSSO, OperatorDisabled: p.OperatorDisabled, GuestAccess: p.GuestAccess, Domains: []string{}}
		if o, err := s.orgs.FindByID(ctx, p.OrganizationID); err == nil && o != nil {
			v.OrganizationName = o.Name
		}
		ds, err := s.repo.DomainsForOrg(ctx, p.OrganizationID)
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			if d.VerifiedAt != nil {
				v.Domains = append(v.Domains, d.Domain)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// OperatorSetDisabled is the emergency stop: the broker is switched off in Keycloak, the guard
// refuses its sessions, enforcement stops applying, and the org cannot re-enable it.
func (s *Service) OperatorSetDisabled(ctx context.Context, actorSub, orgID string, disabled bool) error {
	p, err := s.repo.ProviderForOrg(ctx, orgID)
	if err != nil {
		return err
	}
	if p == nil || !p.Configured() {
		return httpx.NotFound("SSO is not configured")
	}
	if gone, err := s.repo.aliasRetired(ctx, p.Alias); err != nil {
		return err
	} else if gone {
		return errRetired
	}
	if err := s.repo.exclusive(ctx, orgID, p.Alias, false, func(stored *Provider) error {
		if stored == nil {
			return httpx.NotFound("SSO is not configured")
		}
		p = stored
		p.OperatorDisabled = disabled
		if err := s.syncInstance(ctx, p, ""); err != nil {
			return keycloakError(err)
		}
		return s.repo.SaveProvider(ctx, p)
	}); err != nil {
		return err
	}
	s.invalidate()
	action := actionOperatorEnabled
	if disabled {
		action = actionOperatorDisabled
	}
	ev := audit.AdminEvent(actorSub, "")
	if rc := httpx.RC(ctx); rc != nil {
		ev.Actor.Role = rc.OperatorRole
	}
	ev.EventContext, ev.Action, ev.ResourceType, ev.ResourceID = audit.ContextOrganization, action, resourceSSO, p.Alias
	ev.OrganizationID, ev.Outcome = orgID, audit.OutcomeSuccess
	s.audit.LogAsync(ev)
	return nil
}

// OperatorReleaseDomain frees a verified domain after a dispute.
func (s *Service) OperatorReleaseDomain(ctx context.Context, actorSub, raw string) error {
	domain, err := normalizeDomain(raw)
	if err != nil {
		return err
	}
	owner, err := s.repo.VerifiedOwner(ctx, domain)
	if err != nil {
		return err
	}
	removed, err := s.repo.DeleteVerified(ctx, domain)
	if err != nil {
		return err
	}
	if !removed {
		return httpx.NotFound("No organization holds this domain")
	}
	s.invalidate()
	ev := audit.AdminEvent(actorSub, "")
	if rc := httpx.RC(ctx); rc != nil {
		ev.Actor.Role = rc.OperatorRole
	}
	ev.EventContext, ev.Action, ev.ResourceType, ev.ResourceID = audit.ContextOrganization, actionDomainRemoved, resourceSSO, domain
	ev.OrganizationID, ev.Outcome = owner, audit.OutcomeSuccess
	s.audit.LogAsync(ev)
	return nil
}

// syncInstance makes the instance's enabled match the database (on only with its mappers: a save that broke off may have
// left it off without them) and, with firstLogin the realm job's flow,
// moves an instance still on another flow (made before the realm had it) onto it. Never back. It also takes the
// instance off the account console's list of providers to link, keeps the provider from changing the address of an
// existing account (sync mode IMPORT, see representation), and turns a SAML instance's check of signatures on.
// Trust Email that the database does not have (a save that Keycloak took and the database refused) goes off, or the
// accounts would be marked as if the provider vouched for nothing. Never on here: the mark has to be there first (push).
// One without a certificate has nothing to check with, so Keycloak then refuses its sign-ins: the log says so until
// the provider is saved with metadata that names one.
func (s *Service) syncInstance(ctx context.Context, p *Provider, firstLogin string) error {
	rep, found, err := s.kc.GetIdP(ctx, p.Alias)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("instance is missing")
	}
	move := firstLogin == flowFirstLogin && rep["firstBrokerLoginFlowAlias"] != flowFirstLogin
	cfg := cfgOf(rep)
	old := cfg != nil && (cfg[showInAccount] != whenLinked || cfg["syncMode"] != "IMPORT") // made before the platform set them
	unchecked := p.Protocol == protoSAML && cfg != nil && cfg["validateSignature"] != "true"
	if p.Protocol == protoSAML && p.Active() && !hasSigningCert(str(cfg[signingCertificate])) {
		s.log.Error("sso: an organization's SAML provider has no signing certificate, so Keycloak refuses its sign-ins: save it again "+
			"once its metadata names one, or remove it", "alias", p.Alias, "organization", p.OrganizationID)
	}
	trusts := rep["trustEmail"] == true && !p.TrustEmail
	if rep["enabled"] == p.Active() && !move && !old && !unchecked && !trusts {
		return nil
	}
	if p.Active() && rep["enabled"] != true {
		if err := s.ensureMappers(ctx, p); err != nil {
			return err
		}
	}
	if unchecked {
		s.log.Warn("sso: an organization's SAML provider did not check signatures; the check is turned on", "alias", p.Alias, "organization", p.OrganizationID)
		cfg["validateSignature"] = "true"
	}
	rep["enabled"] = p.Active()
	if trusts {
		s.log.Warn("sso: an organization's provider had Trust Email on in Keycloak only; it is turned off", "alias", p.Alias, "organization", p.OrganizationID)
		rep["trustEmail"] = false
	}
	if old {
		cfg[showInAccount], cfg["syncMode"] = whenLinked, "IMPORT"
	}
	if move {
		s.log.Info("sso: an organization provider moves to the flow "+flowFirstLogin, "alias", p.Alias, "from", rep["firstBrokerLoginFlowAlias"])
		rep["firstBrokerLoginFlowAlias"] = flowFirstLogin
	}
	return s.kc.UpdateIdP(ctx, p.Alias, rep)
}

// Reconcile pins the safety fields of the providers for everybody, makes Keycloak match the database
// (instances lost in a Keycloak restore come back from the stored secret, organization providers move to
// the realm job's first-login flow once the realm has it), gives the realm the portal's mail server
// and removes the accounts left behind that hold nothing.
func (s *Service) Reconcile(ctx context.Context) error {
	platform, firstErr := s.pinPlatform(ctx)
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	providers, err := s.repo.AllProviders(ctx)
	if err != nil {
		return errors.Join(firstErr, err)
	}
	retired, err := s.repo.retiredAliases(ctx)
	if err != nil {
		return errors.Join(firstErr, err) // never recreate a deletion-in-progress when its durable fence cannot be read
	}
	firstLogin := ""
	for i := range providers {
		p := &providers[i]
		if _, gone := retired[p.Alias]; gone || !p.Configured() {
			continue
		}
		rep, found, err := s.kc.GetIdP(ctx, p.Alias)
		switch {
		case err != nil:
			keep(err)
			continue
		case !found:
			s.log.Warn("sso: recreating a missing keycloak instance", "alias", p.Alias)
			err = s.recreate(ctx, p)
		default:
			if issuer := str(cfgOf(rep)[issuerKey(p.Protocol)]); p.Issuer == "" && issuer != "" {
				keep(s.repo.setIssuer(ctx, p.ID, issuer))
			}
			if firstLogin == "" {
				firstLogin = s.orgFirstLogin(ctx)
			}
			err = s.repo.exclusive(ctx, p.OrganizationID, p.Alias, true, func(stored *Provider) error {
				if stored == nil { // removed since the list was read
					return nil
				}
				// Marked only once the provider cannot change an address any more: the marks are for the addresses of now.
				if err := s.syncInstance(ctx, stored, firstLogin); err != nil {
					return err
				}
				if err := s.kc.EnsureGroupsMapper(ctx, stored.Alias, stored.Protocol, cmp.Or(stored.GroupsClaim, defaultGroupsClaim)); err != nil {
					return err
				}
				if !stored.MarksAccounts {
					return s.markAccounts(ctx, stored)
				}
				if stored.TrustEmail {
					return nil
				}
				// Looked at on every pass: a save that broke off or was refused may have left the mapper with the alias. Keycloak
				// does not trust the addresses any more here (syncInstance).
				return s.kc.EnsureOriginMapper(ctx, stored.Alias, false)
			})
		}
		keep(unlessBusy(err))
	}
	keep(s.SyncMail(ctx)) // after the organization providers moved off the stock flow, which links by mail
	keep(s.SweepForeignUsers(ctx, platform))
	return firstErr
}

// unlessBusy drops the error of a pass over a provider that somebody changes or removes now: the next pass looks again.
func unlessBusy(err error) error {
	if errors.Is(err, errSaving) || errors.Is(err, errRetired) {
		return nil
	}
	return err
}

// recreate makes the lost instance of a configured provider again.
func (s *Service) recreate(ctx context.Context, p *Provider) error {
	imported, err := s.metadata(ctx, p)
	if err != nil {
		return err
	}
	return s.repo.exclusive(ctx, p.OrganizationID, p.Alias, true, func(stored *Provider) error {
		_, err := s.push(ctx, p, stored, imported, s.crypt.Decrypt(p.ClientSecretEnc))
		return err
	})
}

// SweepForeignUsers deletes the Keycloak accounts that can never be used and hold an address against
// its real owner, whose own provider would hit "account already exists":
//   - made when an organization's provider asserted an email outside its own verified domains (the
//     guard refuses their tokens);
//   - made by a provider for everybody (platform, the realm's aliases outside org-) for an address in
//     the verified domain of an organization that enforces SSO (the guard answers sso_required).
//
// An account is only removed when it has nothing else: no ProxCloud user, no credential, no second link.
func (s *Service) SweepForeignUsers(ctx context.Context, platform []string) error {
	snap, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	for _, p := range snap.byAlias {
		// Under the provider's lock: a removal reads the accounts page by page, and one deleted meanwhile would hide another.
		if err := unlessBusy(s.repo.exclusive(ctx, p.OrganizationID, p.Alias, true, func(stored *Provider) error {
			if stored == nil { // removed since the snapshot
				return nil
			}
			return s.sweep(ctx, p.Alias, false, snap.foreignTo(p.OrganizationID))
		})); err != nil {
			return err
		}
	}
	enforcing := map[string]bool{}
	for _, p := range snap.enforcing {
		enforcing[p.OrganizationID] = true
	}
	if len(enforcing) == 0 {
		return nil
	}
	for _, alias := range platform {
		if err := s.sweep(ctx, alias, false, func(email string) (string, bool) {
			orgID := snap.domainOrg[domainOf(email)]
			return orgID, enforcing[orgID]
		}); err != nil {
			return err
		}
	}
	return nil
}

// foreignTo picks the addresses outside the organization's verified domains.
func (snap *snapshot) foreignTo(orgID string) func(email string) (string, bool) {
	return func(email string) (string, bool) { return orgID, snap.domainOrg[domainOf(email)] != orgID }
}

// sweep removes the accounts linked to alias whose address stray picks (with the organization to audit
// under) when they hold nothing. It leaves young accounts and those it cannot check to the next pass. With last, the
// provider is being removed and there is none: it takes young ones too and answers the error of a check, or of a list
// that changed while it was read.
func (s *Service) sweep(ctx context.Context, alias string, last bool, stray func(email string) (string, bool)) error {
	users, err := s.kc.UsersOfIdP(ctx, alias, last)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-10 * time.Minute).UnixMilli()
	for _, ku := range users {
		if !last && ku.CreatedTimestamp > cutoff {
			continue // the user may still be completing their first sign-in
		}
		orgID, ok := stray(ku.Email)
		if !ok {
			continue
		}
		existing, err := s.users.FindBySub(ctx, ku.ID)
		if err == nil && existing == nil {
			ok, err = s.kc.IsDisposable(ctx, ku.ID, alias)
		}
		if err != nil && last {
			return err
		}
		if err != nil || existing != nil || !ok {
			continue
		}
		if err := s.kc.DeleteUser(ctx, ku.ID); err != nil {
			return err
		}
		ev := audit.SystemEvent()
		ev.EventContext, ev.Action, ev.ResourceType, ev.ResourceID = audit.ContextOrganization, actionForeignRemoved, resourceSSO, alias
		ev.OrganizationID, ev.Outcome = orgID, audit.OutcomeSuccess
		ev.ResourceMetadata = map[string]any{"email": ku.Email}
		s.audit.LogAsync(ev)
	}
	return nil
}

// Run keeps Keycloak reconciled; it also covers Keycloak coming up after the API.
func (s *Service) Run(ctx context.Context) {
	for {
		if err := s.Reconcile(ctx); err != nil {
			s.log.Warn("sso: reconcile", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconcileEvery):
		}
	}
}

func (s *Service) orgEvent(u *user.User, orgID, action string, metadata map[string]any) audit.AuditEvent {
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext, ev.Action, ev.ResourceType = audit.ContextOrganization, action, resourceSSO
	ev.ResourceID, ev.OrganizationID, ev.Outcome = orgID, orgID, audit.OutcomeSuccess
	ev.ResourceMetadata = metadata
	return ev
}

func (s *Service) auditOrg(u *user.User, orgID, action string, metadata map[string]any) {
	s.audit.LogAsync(s.orgEvent(u, orgID, action, metadata))
}
