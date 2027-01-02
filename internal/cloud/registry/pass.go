// Package registry holds the rules of the platform's container registry that need no request and no database: what a
// proven login may do in which repository (Login.Grant), and the pass that says so to the registry (Sign).
//
// The registry asks for a pass on every pull and push (the token authentication of the distribution project); the
// portal hands it out (internal/platform/project/registry_tokens.go). Customer images are <project id>/<name>.
// Sandbox templates have their own tree: t/<project id>/<template id>.
package registry

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Issuer is the `iss` of every pass. The registry is set to take no other.
const Issuer = "proxcloud"

// PassLifetime bounds how long a revoked token or a lost right still counts.
const PassLifetime = 5 * time.Minute

// WritePhaseTimeout bounds each of the registry front's two manifest write
// phases: waiting to write, then forwarding to the registry.
const WritePhaseTimeout = 10 * time.Minute

// FunctionBuildCleanups is separate from the legacy registry cleanup queue so
// older API replicas cannot consume candidates that require build checks.
const FunctionBuildCleanups = "registry_function_build_cleanups"

// TeardownCleanups holds what the deletion of a project still has to remove, apart from the ordinary queue for the same
// reason: the cleanup job of an older replica forgets a row whose image has a tag.
const TeardownCleanups = "registry_teardown_cleanups"

// clockSkew is how far a pass is dated back: the registry refuses one issued in its future, and its clock is not the
// portal's.
const clockSkew = time.Minute

// Kinds of login, the claim proxcloud.kind.
const (
	KindServiceAccount = "service_account" // a project service account login
	KindUser           = "user"            // a token a member made
	KindCluster        = "cluster"         // the pull token of a customer's cluster
	KindBuild          = "build"           // one build attempt: one repository, one tag
	KindFunction       = "function"        // a function's instances: pull
	KindSandbox        = "sandbox"         // a project's sandboxes: pull templates only
	KindMirror         = "mirror"          // the worker: one repository, metered like a customer
	KindPortal         = "portal"          // the portal itself: reads, deletes, the list of all repositories, the usage. Never a login
)

// FunctionsPath is the part of a project's repositories that function builds write and no customer does, the repository
// of that name itself included.
const FunctionsPath = "functions/"

// PinPrefix begins the tags that the portal writes to keep the image of a deployment from the registry's clean-up.
const PinPrefix = "proxcloud-"

// Reasons of a refusal, as docker prints them behind "denied: ".
const (
	RefusedPush       = "this token may only pull"
	refusedRepository = "this token has no access to the repository"
	refusedAction     = "a registry login can pull and push, nothing else"
	refusedFunctions  = "images in " + FunctionsPath + " are written by the platform's builds only"
)

// Access is one entry of a pass: what its holder may do in one repository.
type Access struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// Claims is a pass. Audience is the registry's host. Zot reads the standard claims and Access; Portal is for what
// stands in front of it.
type Claims struct {
	Issuer   string      `json:"iss"`
	Subject  string      `json:"sub"`
	Audience string      `json:"aud"`
	IssuedAt int64       `json:"iat"`
	Expires  int64       `json:"exp"`
	Access   []Access    `json:"access"`
	Portal   PortalClaim `json:"proxcloud"`
}

// PortalClaim is the claim `proxcloud`: whose storage an upload counts against and how much it may hold, the kind of
// login, and for a build the one tag its manifest may be written under.
type PortalClaim struct {
	Mirrors    []string `json:"mirrors,omitempty"`
	Project    string   `json:"project"`
	Kind       string   `json:"kind"`
	QuotaBytes int64    `json:"quotaBytes"`
	Tag        string   `json:"tag,omitempty"`
}

// Sign makes the pass (a JWT, EdDSA), valid from now for PassLifetime, or until notAfter when that is sooner. Issuer
// and the two times are Sign's; the caller's are overwritten.
func Sign(key ed25519.PrivateKey, c Claims, now time.Time, notAfter *time.Time) (token string, expires time.Time, err error) {
	expires = now.Add(PassLifetime)
	if notAfter != nil && notAfter.Before(expires) {
		expires = *notAfter
	}
	expires = expires.Truncate(time.Second) // the claim holds whole seconds
	c.Issuer, c.IssuedAt, c.Expires = Issuer, now.Add(-clockSkew).Unix(), expires.Unix()
	if c.Access == nil {
		c.Access = []Access{}
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", expires, err
	}
	b64 := base64.RawURLEncoding.EncodeToString
	signed := b64([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) + "." + b64(body)
	return signed + "." + b64(ed25519.Sign(key, []byte(signed))), expires, nil
}

// ClusterAudience is for pod-bound ServiceAccount tokens, not the passes sent to Zot.
const ClusterAudience = "registry.proxcloud.io"

// A provider ID may contain dots. The last component is the cluster's DNS label.
var clusterUser = regexp.MustCompile(`^cluster\.([A-Za-z0-9._-]{1,64})\.([a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?)$`)
var clusterJWT = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// ClusterLogin checks only the shape, at both doors. Only the portal verifies the token.
func ClusterLogin(user, secret string) (serviceID, clusterID string, ok bool) {
	parts := clusterUser.FindStringSubmatch(user)
	if parts == nil || len(secret) >= 4096 || !clusterJWT.MatchString(secret) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// repositoryRe is the name grammar of the distribution specification with at least two parts. No wildcard passes it.
var repositoryRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)+$`)

var tagRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

// InProject reports an ordinary project repository. The whole t/ tree is reserved, even malformed names.
func InProject(projectID, name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return first != "t" && first == projectID && len(name) <= 255 && repositoryRe.MatchString(name)
}

var templateRepoRe = regexp.MustCompile(`^t/([a-z0-9]{1,40})/[0-9a-f]{20}$`)

// TemplateRepo reports an exact sandbox template repository of projectID, without a host, tag or digest.
func TemplateRepo(projectID, name string) bool {
	parts := templateRepoRe.FindStringSubmatch(name)
	return parts != nil && parts[1] == projectID
}

// ValidTag reports a tag the distribution specification allows.
func ValidTag(tag string) bool { return tagRe.MatchString(tag) }

var signatureTag = regexp.MustCompile(`^sha256-([0-9a-f]{64})\.(sig|att|sbom)$`)

// SignatureSubject returns the subject digest of a legacy cosign tag, or an empty string.
func SignatureSubject(tag string) string {
	if m := signatureTag.FindStringSubmatch(tag); m != nil {
		return "sha256:" + m[1]
	}
	return ""
}

// Login is what a proven login may do.
type Login struct {
	Mirrors []string
	Kind    string
	Project string
	// NoPush is why an otherwise writable login may not push.
	NoPush string
	// Repository is required for a build and limits it to this one source or destination.
	Repository string
}

func (l Login) allowsRepository(name string) bool {
	if l.Repository != "" && l.Repository != name {
		return false
	}
	switch l.Kind {
	case KindUser, KindServiceAccount, KindCluster, KindFunction:
		return InProject(l.Project, name)
	case KindSandbox:
		return TemplateRepo(l.Project, name)
	case KindBuild:
		return l.Repository != "" && (InProject(l.Project, name) || TemplateRepo(l.Project, name))
	}
	return false
}

// Grant answers the part of the scopes ("repository:<name>:<action>,<action>") the login has. refused, a sentence for
// the client, is set when a push that was asked for is refused, or when nothing at all is granted. A pull that is
// refused beside a granted push is left out: the client asks for it to save an upload (a layer mounted from another
// repository), and uploads the layer instead. No scope is a bare login: nothing granted, nothing refused.
func (l Login) Grant(scopes []string) (access []Access, refused string) {
	for _, scope := range scopes {
		typ, rest, _ := strings.Cut(scope, ":")
		name, actions := rest, []string(nil)
		if i := strings.LastIndexByte(rest, ':'); i >= 0 {
			name, actions = rest[:i], strings.Split(rest[i+1:], ",")
		}
		pull, push := slices.Contains(actions, "pull"), slices.Contains(actions, "push")
		why := ""
		switch {
		case typ != "repository" || !l.allowsRepository(name):
			why = refusedRepository
		case push && l.NoPush != "":
			why = l.NoPush
		case push && MirrorName(l.Project, name, l.Mirrors) != "":
			why = "only the mirror worker may push to a mirror"
		case push && l.Kind != KindUser && l.Kind != KindServiceAccount && l.Kind != KindBuild:
			why = RefusedPush
		case push && l.Kind != KindBuild && strings.HasPrefix(name+"/", l.Project+"/"+FunctionsPath):
			why = refusedFunctions
		case !pull && !push:
			why = refusedAction
		}
		if why != "" {
			if push {
				return nil, why
			}
			if refused == "" {
				refused = why
			}
			continue
		}
		a := Access{Type: "repository", Name: name}
		if pull || push && TemplateRepo(l.Project, name) {
			// The front checks the current digest with HEAD before a template write.
			a.Actions = append(a.Actions, "pull")
		}
		if push {
			a.Actions = append(a.Actions, "push")
		}
		access = append(access, a)
	}
	if len(access) > 0 {
		refused = ""
	}
	return access, refused
}
