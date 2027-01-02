package sso

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// KCAdmin talks to the Keycloak Admin API of the customer realm with the proxcloud-idp-admin
// service account. Its roles are confined to identity providers and users, plus view-realm; it
// cannot edit clients or flows. In the Keycloak ProxCloud installs it also has manage-realm, for the
// mail server (realmmail.go). The operator console's Create user uses it too.
type KCAdmin struct {
	base, realm, clientID, secret string
	http                          *http.Client

	mu    ctxLock
	token string
	exp   time.Time
}

// NewKCAdmin derives the realm from the issuer and the endpoint from discoveryURI when this
// process reaches Keycloak under another name than the browser does.
func NewKCAdmin(issuer, discoveryURI, clientID, secret string) (*KCAdmin, error) {
	from := issuer
	if discoveryURI != "" {
		from = discoveryURI
	}
	base, realm, ok := strings.Cut(strings.TrimRight(from, "/"), "/realms/")
	if !ok || realm == "" || strings.Contains(realm, "/") {
		return nil, fmt.Errorf("sso: cannot derive a realm from %q", from)
	}
	return &KCAdmin{base: base, realm: realm, clientID: clientID, secret: secret,
		http: &http.Client{Timeout: 20 * time.Second}}, nil
}

func (k *KCAdmin) accessToken(ctx context.Context) (string, error) {
	if err := k.mu.lock(ctx); err != nil {
		return "", err
	}
	defer k.mu.unlock()
	if k.token != "" && time.Now().Before(k.exp) {
		return k.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {k.clientID}, "client_secret": {k.secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		k.base+"/realms/"+url.PathEscape(k.realm)+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := k.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("sso: keycloak token: status %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return "", err
	}
	k.token, k.exp = tok.AccessToken, time.Now().Add(time.Duration(tok.ExpiresIn-30)*time.Second)
	return k.token, nil
}

// kcStatusError is an answer of Keycloak that is no success.
type kcStatusError struct {
	status int
	text   string
}

func (e *kcStatusError) Error() string { return e.text }

// call performs one admin request. 404 comes back as found=false instead of an error. A null where out is asked for is an
// error: it would read as an empty list, and an account without credentials may be deleted.
func (k *KCAdmin) call(ctx context.Context, method, path, contentType string, body io.Reader, out any) (found bool, err error) {
	tok, err := k.accessToken(ctx)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+"/admin/realms/"+url.PathEscape(k.realm)+path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, &kcStatusError{status: resp.StatusCode, text: fmt.Sprintf("sso: keycloak %s %s: status %d: %s", method, path, resp.StatusCode, msg)}
	}
	if out == nil {
		return true, nil
	}
	var answer json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return true, err
	}
	if string(answer) == "null" {
		return true, fmt.Errorf("sso: keycloak %s %s: the answer is null", method, path)
	}
	return true, json.Unmarshal(answer, out)
}

func (k *KCAdmin) callJSON(ctx context.Context, method, path string, in, out any) (bool, error) {
	if in == nil {
		return k.call(ctx, method, path, "", nil, out)
	}
	buf, err := json.Marshal(in)
	if err != nil {
		return false, err
	}
	return k.call(ctx, method, path, "application/json", bytes.NewReader(buf), out)
}

// read is a GET of something that must be there: a 404 is an error, not an empty answer.
func (k *KCAdmin) read(ctx context.Context, path string, out any) error {
	found, err := k.callJSON(ctx, http.MethodGet, path, nil, out)
	if err == nil && !found {
		err = fmt.Errorf("sso: keycloak GET %s: not found", path)
	}
	return err
}

func idpPath(alias string) string { return "/identity-provider/instances/" + url.PathEscape(alias) }

// ImportConfig has Keycloak parse a discovery document or SAML metadata that this process already
// fetched behind the SSRF guard, so Keycloak itself never dereferences a tenant-supplied URL here.
func (k *KCAdmin) ImportConfig(ctx context.Context, providerID string, doc []byte) (map[string]string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("providerId", providerID); err != nil {
		return nil, err
	}
	f, err := w.CreateFormFile("file", "metadata")
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(doc); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	out := map[string]string{}
	if _, err := k.call(ctx, http.MethodPost, "/identity-provider/import-config", w.FormDataContentType(), &buf, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetIdP returns the raw instance or found=false.
func (k *KCAdmin) GetIdP(ctx context.Context, alias string) (map[string]any, bool, error) {
	var out map[string]any
	found, err := k.callJSON(ctx, http.MethodGet, idpPath(alias), nil, &out)
	return out, found, err
}

// ListIdPs returns every instance of the realm, full representations.
func (k *KCAdmin) ListIdPs(ctx context.Context) ([]map[string]any, error) {
	var out []map[string]any
	_, err := k.callJSON(ctx, http.MethodGet, "/identity-provider/instances?briefRepresentation=false&max=1000", nil, &out)
	return out, err
}

// Realm returns the realm's settings. Without view-realm Keycloak answers a few keys only.
func (k *KCAdmin) Realm(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	_, err := k.callJSON(ctx, http.MethodGet, "", nil, &out)
	return out, err
}

// UpdateRealm changes the given settings of realm, which is what Realm just answered. Needs manage-realm.
// Keycloak (measured on 26.8.4) leaves the settings a write does not name, but for six it puts back to its
// defaults: the PAR and CIBA ones without attributes, the two device code ones without their own field. So those
// go back as they were read. Not the whole realm: that also writes settings it only shows the default of.
func (k *KCAdmin) UpdateRealm(ctx context.Context, realm, settings map[string]any) error {
	body := maps.Clone(settings)
	for _, f := range []string{"attributes", "oauth2DeviceCodeLifespan", "oauth2DevicePollingInterval"} {
		if v, ok := realm[f]; ok {
			body[f] = v
		}
	}
	found, err := k.callJSON(ctx, http.MethodPut, "", body, nil)
	if err == nil && !found {
		return errors.New("sso: keycloak does not have the realm")
	}
	return err
}

var errFlowListNotFound = errors.New("sso: Keycloak flow-list endpoint not found")

// flowListFailure labels failures without sending the upstream response body or endpoint to logs.
// A transport timeout (TLS handshake, dial) is a net.Error that does not wrap context.DeadlineExceeded.
func flowListFailure(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, errFlowListNotFound):
		return "endpoint_not_found"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "request_failed"
	}
}

// FlowAliases returns the aliases of the realm's top-level authentication flows (needs view-realm).
// A missing endpoint is a failed read, not a successful empty list.
func (k *KCAdmin) FlowAliases(ctx context.Context) (map[string]bool, error) {
	var flows []struct {
		Alias string `json:"alias"`
	}
	found, err := k.callJSON(ctx, http.MethodGet, "/authentication/flows", nil, &flows)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errFlowListNotFound
	}
	out := map[string]bool{}
	for _, f := range flows {
		out[f.Alias] = true
	}
	return out, nil
}

// CreateIdP creates an instance.
func (k *KCAdmin) CreateIdP(ctx context.Context, rep map[string]any) error {
	_, err := k.callJSON(ctx, http.MethodPost, "/identity-provider/instances", rep, nil)
	return err
}

// UpdateIdP replaces an instance. A 404 is an error: nothing was written.
func (k *KCAdmin) UpdateIdP(ctx context.Context, alias string, rep map[string]any) error {
	found, err := k.callJSON(ctx, http.MethodPut, idpPath(alias), rep, nil)
	if err == nil && !found {
		err = fmt.Errorf("sso: keycloak PUT %s: not found", idpPath(alias))
	}
	return err
}

// DeleteIdP removes an instance; a missing one is fine.
func (k *KCAdmin) DeleteIdP(ctx context.Context, alias string) error {
	_, err := k.callJSON(ctx, http.MethodDelete, idpPath(alias), nil, nil)
	return err
}

const (
	groupsMapperName      = "idp_groups"
	groupsAliasMapperName = "idp_groups_alias"
)

type idpMapper struct {
	ID     string            `json:"id,omitempty"`
	Name   string            `json:"name"`
	Alias  string            `json:"identityProviderAlias"`
	Kind   string            `json:"identityProviderMapper"`
	Config map[string]string `json:"config"`
}

// EnsureGroupsMapper writes the groups and their source on each broker sign-in. Both are account
// attributes, so a refreshed token may read groups from another session; the alias identifies the writer.
func (k *KCAdmin) EnsureGroupsMapper(ctx context.Context, alias, protocol, claim string) error {
	groups := idpMapper{Name: groupsMapperName,
		Config: map[string]string{"user.attribute": groupsMapperName, "syncMode": "FORCE"}}
	if protocol == protoSAML {
		groups.Kind = "saml-user-attribute-idp-mapper"
		groups.Config["attribute.name"] = claim
	} else {
		groups.Kind = "oidc-user-attribute-idp-mapper"
		// Keycloak treats dots as path separators. Escape them in URL claims, not nested claims.
		if strings.Contains(claim, "://") && !strings.Contains(claim, `\`) { // already escaped by hand
			claim = strings.ReplaceAll(claim, ".", `\.`)
		}
		groups.Config["claim"] = claim
	}
	// A scoped copy lets the API confirm provenance even when concurrent broker
	// logins write the two shared attributes independently or an old mapper still runs.
	scoped := groups
	scoped.Name = groupsAttribute(alias)
	scoped.Config = maps.Clone(groups.Config)
	scoped.Config["user.attribute"] = scoped.Name
	origin := idpMapper{Name: groupsAliasMapperName, Kind: "hardcoded-attribute-idp-mapper",
		Config: map[string]string{"attribute": groupsAliasMapperName, "attribute.value": alias, "syncMode": "FORCE"}}
	return k.ensureAttributeMappers(ctx, alias, scoped, origin, groups)
}

// entraClaims are the claims of an Entra ID token that the access token carries on, by user attribute.
var entraClaims = [][2]string{{"entra_tid", "tid"}, {"entra_oid", "oid"}, {"entra_idp", "idp"}, {"entra_email", "email"}, {"entra_edov", "xms_edov"}}

// EnsureEntraMappers copies what Entra says about a person into user attributes on every login. FORCE also empties an
// attribute whose claim is missing at a later login.
func (k *KCAdmin) EnsureEntraMappers(ctx context.Context, alias string) error {
	mappers := make([]idpMapper, 0, len(entraClaims))
	for _, c := range entraClaims {
		mappers = append(mappers, idpMapper{Name: c[0], Kind: "oidc-user-attribute-idp-mapper",
			Config: map[string]string{"claim": c[1], "user.attribute": c[0], "syncMode": "FORCE"}})
	}
	return k.ensureAttributeMappers(ctx, alias, mappers...)
}

// ensureAttributeMappers makes the mappers of an instance, or updates those it has by the same name when they differ. A 404
// is an error here: the instance or the mapper went meanwhile, and a provider without its mappers must not count as saved.
func (k *KCAdmin) ensureAttributeMappers(ctx context.Context, alias string, mappers ...idpMapper) error {
	path := idpPath(alias) + "/mappers"
	var existing []idpMapper
	if found, err := k.callJSON(ctx, http.MethodGet, path, nil, &existing); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("sso: keycloak does not have the identity provider %s", alias)
	}
	for _, want := range mappers {
		want.Alias = alias
		method, target := http.MethodPost, path
		if i := slices.IndexFunc(existing, func(m idpMapper) bool { return m.Name == want.Name }); i >= 0 {
			have := existing[i]
			if have.Kind == want.Kind && maps.Equal(have.Config, want.Config) {
				continue
			}
			want.ID = have.ID
			method, target = http.MethodPut, path+"/"+url.PathEscape(have.ID)
		}
		if found, err := k.callJSON(ctx, method, target, want, nil); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("sso: keycloak %s mapper %s of %s: not found", method, want.Name, alias)
		}
	}
	return nil
}

func groupsAttribute(alias string) string { return groupsMapperName + "." + alias }

// ProviderGroups reads the groups no other organization's provider can write.
func (k *KCAdmin) ProviderGroups(ctx context.Context, sub, alias string) ([]string, bool, error) {
	var user struct {
		Attributes map[string][]string `json:"attributes"`
	}
	found, err := k.callJSON(ctx, http.MethodGet, "/users/"+url.PathEscape(sub), nil, &user)
	return user.Attributes[groupsAttribute(alias)], found, err
}

// KCUser is the slice of a Keycloak user the foreign-user sweep needs.
type KCUser struct {
	ID               string `json:"id"`
	Email            string `json:"email"`
	CreatedTimestamp int64  `json:"createdTimestamp"` // milliseconds since the Unix epoch
}

// usersPage is the page size of UsersOfIdP.
const usersPage = 1000

// UsersOfIdP lists every Keycloak user linked to an IdP, page by page (Keycloak sorts them by username). A user deleted
// meanwhile moves the next page up, which hides the one at its start. With whole that is an error: each page then starts
// with the last user of the page before.
// ponytail: holds them all in memory; a callback per page when a provider links millions.
func (k *KCAdmin) UsersOfIdP(ctx context.Context, alias string, whole bool) ([]KCUser, error) {
	var out []KCUser
	for {
		again := 0 // users of the page before that this one repeats
		if whole && len(out) > 0 {
			again = 1
		}
		var page []KCUser
		path := fmt.Sprintf("/users?idpAlias=%s&briefRepresentation=true&first=%d&max=%d", url.QueryEscape(alias), len(out)-again, usersPage)
		if err := k.read(ctx, path, &page); err != nil {
			return nil, err
		}
		if again == 1 && (len(page) == 0 || page[0].ID != out[len(out)-1].ID) {
			return nil, fmt.Errorf("sso: the users of %s changed while they were read", alias)
		}
		out = append(out, page[again:]...)
		if len(page) < usersPage {
			return out, nil
		}
	}
}

// FederatedIdentity is one identity-provider link on a Keycloak account: the provider's alias and
// the account's fixed id and name at that provider.
type FederatedIdentity struct {
	IdentityProvider string `json:"identityProvider"`
	UserID           string `json:"userId"`
	UserName         string `json:"userName"`
}

// FederatedIdentities lists a user's identity-provider links; an unknown user has none.
func (k *KCAdmin) FederatedIdentities(ctx context.Context, userID string) ([]FederatedIdentity, error) {
	var links []FederatedIdentity
	_, err := k.callJSON(ctx, http.MethodGet, "/users/"+url.PathEscape(userID)+"/federated-identity", nil, &links)
	return links, err
}

// IsDisposable reports whether a user has exactly this one IdP link and no credential, meaning the
// account holds nothing but what that IdP asserted. A user who is gone is an error, as any answer that is missing.
func (k *KCAdmin) IsDisposable(ctx context.Context, userID, alias string) (bool, error) {
	path := "/users/" + url.PathEscape(userID)
	var links []FederatedIdentity
	if err := k.read(ctx, path+"/federated-identity", &links); err != nil {
		return false, err
	}
	if len(links) != 1 || links[0].IdentityProvider != alias {
		return false, nil
	}
	var creds []json.RawMessage
	if err := k.read(ctx, path+"/credentials", &creds); err != nil {
		return false, err
	}
	return len(creds) == 0, nil
}

// DeleteUser removes a Keycloak user.
func (k *KCAdmin) DeleteUser(ctx context.Context, userID string) error {
	_, err := k.callJSON(ctx, http.MethodDelete, "/users/"+url.PathEscape(userID), nil, nil)
	return err
}

// kcAccount is a Keycloak user as read, with every field of its representation: a write sends all of them back, so that
// unrelated ones do not change on PUT.
type kcAccount struct {
	rep        map[string]json.RawMessage
	attributes map[string]json.RawMessage
	verified   bool
}

// account reads a Keycloak user, nil when there is none. Its errors say nothing of the representation: they are logged.
func (k *KCAdmin) account(ctx context.Context, userID string) (*kcAccount, error) {
	var rep map[string]json.RawMessage
	found, err := k.callJSON(ctx, http.MethodGet, "/users/"+url.PathEscape(userID), nil, &rep)
	if err != nil {
		return nil, errors.New("sso: keycloak could not read the account")
	}
	if !found {
		return nil, nil
	}
	var id string
	if json.Unmarshal(rep["id"], &id) != nil || id != userID {
		return nil, errors.New("sso: keycloak returned a different user")
	}
	a := &kcAccount{rep: rep}
	switch string(rep["emailVerified"]) {
	case "true":
		a.verified = true
	case "false":
	default:
		return nil, errors.New("sso: keycloak did not return email verification state")
	}
	if raw := rep["attributes"]; raw != nil && json.Unmarshal(raw, &a.attributes) != nil {
		return nil, errors.New("sso: keycloak returned attributes in another form")
	}
	return a, nil
}

// origin is the account's mark (originAttribute), "" for none.
func (a *kcAccount) origin() string {
	var v []string
	if json.Unmarshal(a.attributes[originAttribute], &v) != nil || len(v) != 1 {
		return ""
	}
	return v[0]
}

// errAccountRefused: Keycloak does not take the account's own representation back. It checks the whole profile at each write,
// and a provider may have given a name that the realm does not allow.
var errAccountRefused = errors.New("sso: keycloak refused the account")

// putAccount writes the account back. Its errors name the account and Keycloak's status, not what Keycloak said.
func (k *KCAdmin) putAccount(ctx context.Context, userID string, a *kcAccount) error {
	if a.attributes != nil {
		raw, err := json.Marshal(a.attributes)
		if err != nil {
			return err
		}
		a.rep["attributes"] = raw
	}
	if _, err := k.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(userID), a.rep, nil); err != nil {
		var answer *kcStatusError
		switch {
		case !errors.As(err, &answer):
			return fmt.Errorf("sso: keycloak could not change the account %s", userID)
		case answer.status == http.StatusBadRequest:
			return fmt.Errorf("%w %s: status %d", errAccountRefused, userID, answer.status)
		}
		return fmt.Errorf("sso: keycloak could not change the account %s: status %d", userID, answer.status)
	}
	return nil
}

// MarkEmailUnverified clears the proof that a removed provider gave a Keycloak account, and with it the provider's mark:
// what the person proves afterwards is their own.
func (k *KCAdmin) MarkEmailUnverified(ctx context.Context, userID string) error {
	a, err := k.account(ctx, userID)
	if err != nil || a == nil || !a.verified {
		return err
	}
	a.rep["emailVerified"] = json.RawMessage(`false`)
	delete(a.attributes, originAttribute)
	return k.putAccount(ctx, userID, a)
}

// originAttribute marks a Keycloak account that a sign-in through an organization's provider made, with the provider's
// alias. Only an administrator sees or edits it (files/keycloak-sso.json). An account that existed before, and was linked
// after a sign-in to it, never gets the mark: its address was proven, or not, without the provider.
const originAttribute = "sso_origin"

// EnsureOriginMapper has Keycloak mark the accounts that a provider makes. IMPORT: at their creation only. With Trust
// Email off the provider proves no address, and the mark says so.
func (k *KCAdmin) EnsureOriginMapper(ctx context.Context, alias string, trustEmail bool) error {
	value := alias
	if !trustEmail {
		value = "unproven"
	}
	return k.ensureAttributeMappers(ctx, alias, idpMapper{Name: originAttribute, Kind: "hardcoded-attribute-idp-mapper",
		Config: map[string]string{"attribute": originAttribute, "attribute.value": value, "syncMode": "IMPORT"}})
}

// originDeclared says whether the realm has the attribute: Keycloak does not show or take one it does not know.
func (k *KCAdmin) originDeclared(ctx context.Context) (bool, error) {
	var profile struct {
		Attributes []struct {
			Name string `json:"name"`
		} `json:"attributes"`
	}
	_, err := k.callJSON(ctx, http.MethodGet, "/users/profile", nil, &profile)
	for _, a := range profile.Attributes {
		if a.Name == originAttribute {
			return true, err
		}
	}
	return false, err
}

// markOrigin sets the mark of an account from before the mapper whose address counts as verified.
func (k *KCAdmin) markOrigin(ctx context.Context, userID, alias string) error {
	a, err := k.account(ctx, userID)
	if err != nil || a == nil || !a.verified || a.origin() != "" {
		return err
	}
	if a.attributes == nil {
		a.attributes = map[string]json.RawMessage{}
	}
	a.attributes[originAttribute] = json.RawMessage(`["` + alias + `"]`) // platform-issued: org- and hex digits
	return k.putAccount(ctx, userID, a)
}

// CreateUser makes an enabled account with a verified email (the operator vouches for it) and a
// temporary password, returning its id and that password. An account already holding the email is
// reused: its id comes back with no password.
func (k *KCAdmin) CreateUser(ctx context.Context, email, first, last string) (id, tempPassword string, err error) {
	if id, err = k.userIDByEmail(ctx, email); err != nil || id != "" {
		return id, "", err
	}
	secret := make([]byte, 18)
	if _, err := rand.Read(secret); err != nil {
		return "", "", err
	}
	tempPassword = base64.RawURLEncoding.EncodeToString(secret)
	if _, err := k.callJSON(ctx, http.MethodPost, "/users", map[string]any{
		"username": email, "email": email, "firstName": first, "lastName": last,
		"enabled": true, "emailVerified": true,
		"credentials": []map[string]any{{"type": "password", "value": tempPassword, "temporary": true}},
	}, nil); err != nil {
		return "", "", err
	}
	if id, err = k.userIDByEmail(ctx, email); err != nil {
		return "", "", err
	}
	if id == "" {
		return "", "", fmt.Errorf("sso: keycloak does not list the user it just created: %s", email)
	}
	return id, tempPassword, nil
}

func (k *KCAdmin) userIDByEmail(ctx context.Context, email string) (string, error) {
	var out []KCUser
	if _, err := k.callJSON(ctx, http.MethodGet, "/users?exact=true&email="+url.QueryEscape(email), nil, &out); err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "", nil
	}
	return out[0].ID, nil
}
