package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
)

// The exchange of a workload's identity token (the proof) for a project token, OAuth 2.0 Token Exchange (RFC 8693).
const (
	exchangeGrantType   = "urn:ietf:params:oauth:grant-type:token-exchange"
	exchangeProofType   = "urn:ietf:params:oauth:token-type:jwt"
	exchangeIssuedType  = "urn:ietf:params:oauth:token-type:access_token"
	exchangeFormBytes   = 32 << 10
	workloadTokenLife   = time.Hour
	maxWorkloadTokens   = 200 // valid ones of one service account
	maxWorkloadReviews  = 4   // at once at one customer's cluster, in this replica
	exchangeRefusedText = "The token was not accepted for this audience. A project manager sees the reason beside the workload."
)

var workloadRuleIDRe = regexp.MustCompile(`^wi_[0-9a-f]{24}$`)

// errProofRefused is a no. The reason is for the managers of the rule, never for the caller: a fixed sentence, without a
// word from the proof or the cluster.
type errProofRefused struct{ reason string }

func (e errProofRefused) Error() string { return e.reason }

// proof is who showed it: the pod or the run, for the name of the token.
type proof struct{ Name, RepositoryID string }

func madeByWorkload(ruleID string) string { return "workload:" + ruleID }

// exchangeError answers as OAuth does (RFC 6749, 5.2), not in the envelope: the clients of this route are OAuth clients.
func exchangeError(w http.ResponseWriter, status int, code, text string) {
	if status != http.StatusBadRequest {
		w.Header().Set("Retry-After", "60")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": text})
}

// workloadExchange is public: the proof is the credential. A caller without a good one learns nothing, also not whether
// the rule exists. Only a form that is not one gets another text.
func (h *Handler) workloadExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	address := sso.ClientIP(r)
	if !h.exchangesByAddress.Allow(address) {
		exchangeError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many requests. Try again in a minute.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, exchangeFormBytes)
	if r.ParseForm() != nil {
		exchangeError(w, http.StatusBadRequest, "invalid_request", "The form cannot be read, or is larger than 32 KiB.")
		return
	}
	for _, field := range []string{"grant_type", "subject_token", "subject_token_type", "audience"} {
		if v := r.PostForm[field]; len(v) != 1 || v[0] == "" { // the body alone: a URL ends up in logs
			exchangeError(w, http.StatusBadRequest, "invalid_request", "Send "+field+" once, in an application/x-www-form-urlencoded body.")
			return
		}
	}
	if r.PostForm.Get("grant_type") != exchangeGrantType || r.PostForm.Get("subject_token_type") != exchangeProofType {
		exchangeError(w, http.StatusBadRequest, "invalid_request", "Use the grant_type "+exchangeGrantType+" and the subject_token_type "+exchangeProofType+".")
		return
	}
	ruleID, ok := strings.CutPrefix(r.PostForm.Get("audience"), workloadAudiencePrefix)
	if !ok || !workloadRuleIDRe.MatchString(ruleID) {
		ruleID = "" // no rule has it
	} else if !h.exchangesByRule.Allow(ruleID + "|" + address) {
		// Per address: the audience is no secret, so a limit of the rule alone could be used up by anybody.
		exchangeError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many requests. Try again in a minute.")
		return
	}
	secret, err := h.exchangeWorkload(r.Context(), ruleID, r.PostForm.Get("subject_token"), address)
	var refused errProofRefused
	if errors.As(err, &refused) {
		exchangeError(w, http.StatusBadRequest, "invalid_request", exchangeRefusedText)
		return
	}
	if err != nil {
		slog.Warn("workload identity: an exchange could not be checked", "rule", ruleID, "err", err)
		exchangeError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "The token could not be checked right now. Try again in a moment.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": secret, "issued_token_type": exchangeIssuedType,
		"token_type": "Bearer", "expires_in": int(workloadTokenLife.Seconds())})
}

func (h *Handler) exchangeWorkload(ctx context.Context, ruleID, jwt, address string) (string, error) {
	if h.accessTokens == nil {
		return "", errors.New("project tokens are not configured")
	}
	rules := h.accessTokens.DB().C(workloadRules)
	var rule workloadRule
	if _, err := rules.Get(ctx, ruleID, &rule); err != nil {
		return "", err
	}
	secret, err := func() (string, error) {
		// An unknown rule reads the same tables, so that its answer takes about as long.
		x, err := h.readWorkload(ctx, rule, h.svc.repo.col.Get)
		if err != nil {
			return "", err
		}
		// No project lock while the issuer is asked.
		by, err := h.verifyWorkload(ctx, &x.project, x.rule, jwt)
		if err != nil {
			return "", err
		}
		return h.mintWorkloadToken(ctx, x.rule, by, address)
	}()
	var refused errProofRefused
	if errors.As(err, &refused) && rule.ID != "" {
		touch(rules, rule.ID, "lastRefusedAt", rule.LastRefusedAt, pgdoc.M{"lastRefusal": refused.reason})
	}
	return secret, err
}

// workload is a rule and what it stands on.
type workload struct {
	rule    workloadRule
	project Project
	account serviceAccount
}

// readWorkload reads all that has to hold apart from the proof. The project comes first: when getProject locks its row, the
// rest cannot change before the transaction ends.
func (h *Handler) readWorkload(ctx context.Context, rule workloadRule, getProject func(context.Context, string, any) (bool, error)) (workload, error) {
	var x workload
	var sa storedServiceAccount
	db := h.accessTokens.DB()
	hasProject, err := getProject(ctx, cmp.Or(rule.ProjectID, "-"), &x.project)
	if err != nil {
		return x, err
	}
	hasRule, err := db.C(workloadRules).Get(ctx, cmp.Or(rule.ID, "-"), &x.rule)
	if err != nil {
		return x, err
	}
	hasAccount, err := db.C("service_accounts").Get(ctx, cmp.Or(rule.ServiceAccountID, "-"), &sa)
	if err != nil {
		return x, err
	}
	access, err := h.svc.AccessSwitches(ctx)
	if err != nil {
		return x, err
	}
	x.account = sa.view(&x.project)
	reason := ""
	switch {
	case !hasProject || !hasRule || x.rule.ProjectID != x.project.ID || x.rule.OrganizationID != x.project.OrganizationID:
		reason = "The rule does not count any more."
	case !access.WorkloadIdentity:
		reason = "The operator has switched off workload identity."
	case !hasAccount || sa.ProjectID != x.project.ID || x.rule.ServiceAccountID != sa.ID || x.account.Disabled:
		reason = "The service account is switched off."
	case sa.Level == "full" || !sa.covers("read"):
		reason = "The level of the service account is not allowed for workloads."
	case x.project.Deleting():
		reason = "The project is being deleted."
	case x.project.IsDisabled():
		reason = "The project is suspended."
	case h.tokenMaxDays <= 0:
		reason = "The operator has disabled new project tokens."
	}
	if reason != "" {
		return x, errProofRefused{reason}
	}
	return x, nil
}

// verifyWorkload says who holds the proof. errProofRefused is a no. Any other error means that it could not be asked.
func (h *Handler) verifyWorkload(ctx context.Context, p *Project, rule workloadRule, jwt string) (proof, error) {
	switch rule.Kind {
	case workloadKubernetes:
		return h.verifyPod(ctx, p, rule, jwt)
	case workloadGitHub:
		return h.verifyGitHub(ctx, rule, jwt)
	}
	return proof{}, errProofRefused{"This version does not know this kind of workload."}
}

// verifyPod lets the rule's own cluster say whose token it is. The token goes nowhere else, and only when it says itself
// that it is meant for this rule alone: a cluster answers the audiences that both sides name, so a token for us and for
// somebody else would look right there.
func (h *Handler) verifyPod(ctx context.Context, p *Project, rule workloadRule, token string) (proof, error) {
	refuse := func(reason string) (proof, error) { return proof{}, errProofRefused{reason} }
	user := "system:serviceaccount:" + rule.Namespace + ":" + rule.Account
	var claims registryPodClaims
	signed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || signed.UnsafeClaimsWithoutVerification(&claims) != nil {
		return refuse("The token is not one of a Kubernetes service account.")
	}
	switch {
	case !slices.Equal(claims.Audience, jwt.Audience{rule.audience()}):
		return refuse("The token is for another audience, or for more than one.")
	case claims.Expiry == nil || !claims.Expiry.Time().After(time.Now()):
		return refuse("The token has expired.")
	case claims.Subject != user:
		return refuse("The pod runs in another namespace or as another service account.")
	}
	ctx, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	entry, _ := h.workloadReviews.LoadOrStore(rule.ClusterID, make(chan struct{}, maxWorkloadReviews))
	places := entry.(chan struct{})
	select {
	case places <- struct{}{}:
		defer func() { <-places }()
	case <-ctx.Done():
		return proof{}, ctx.Err()
	}
	tenant, err := h.openTenantCluster(ctx, p, rule.ClusterID)
	if errors.Is(err, vault.ErrNotFound) {
		return refuse("The cluster is no longer in this project.")
	}
	if err != nil {
		return proof{}, err
	}
	got, err := tenant.ReviewToken(ctx, token, rule.audience())
	if err != nil {
		return proof{}, err
	}
	if !got.Authenticated || !slices.Equal(got.Audiences, []string{rule.audience()}) || got.Username != user {
		return refuse("The cluster does not accept the token.")
	}
	return proof{Name: cmp.Or(claims.Kubernetes.Pod.Name, rule.Namespace+"/"+rule.Account)}, nil
}

// mintWorkloadToken makes the project token. Everything is read again under the lock of the project, which a move, a
// deletion and every change of the account or the rule take as well. The tables are there: the rule was written with them.
func (h *Handler) mintWorkloadToken(ctx context.Context, rule workloadRule, by proof, address string) (string, error) {
	db := h.accessTokens.DB()
	var secret string
	err := db.WithTx(ctx, func(ctx context.Context) error {
		x, err := h.readWorkload(ctx, rule, h.svc.repo.col.GetForUpdate)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		updates := pgdoc.M{"lastUsedAt": now}
		if x.rule.Kind == workloadGitHub {
			// Another exchange may have pinned the rule while this proof was being checked.
			if x.rule.RepositoryID == "" {
				updates["repositoryId"] = by.RepositoryID
			} else if x.rule.RepositoryID != by.RepositoryID {
				return errProofRefused{"The GitHub repository ID does not match this rule."}
			}
		}
		owner := tokenPrincipal{serviceAccountKind, x.account.ID}
		ended := owner.tokens(x.project.ID)
		ended["source"], ended["expiresAt"] = workloadSource, pgdoc.M{"$lte": now}
		if _, err := h.accessTokens.DeleteMany(ctx, ended); err != nil {
			return err
		}
		live := owner.tokens(x.project.ID)
		live["source"] = workloadSource
		if n, err := h.accessTokens.Count(ctx, live); err != nil {
			return err
		} else if n >= maxWorkloadTokens {
			return errProofRefused{"The service account already has 200 valid tokens of workloads. Use one token for its whole hour."}
		}
		var t accessToken
		t, secret, err = newAccessToken(accessToken{Principal: owner, ProjectID: x.project.ID, Level: x.account.Level, Name: by.Name,
			CreatedAt: now, ExpiresAt: now.Add(workloadTokenLife), MadeBy: madeByWorkload(x.rule.ID), Source: workloadSource})
		if err != nil {
			return err
		}
		if _, err := h.accessTokens.InsertOne(ctx, storedAccessToken{accessToken: t}); err != nil {
			return err
		}
		if _, err := db.C(workloadRules).SetByID(ctx, x.rule.ID, updates, nil); err != nil {
			return err
		}
		ev := audit.ClientUserEvent(x.account.ID, x.account.Name)
		ev.Actor.Type, ev.Actor.IPAddress = audit.ActorServiceAccount, address
		ev.EventContext, ev.Action, ev.ResourceType, ev.ResourceID = audit.ContextProject, audit.ActionCreate, "ACCESS_TOKEN", t.ID
		ev.OrganizationID, ev.ProjectID, ev.Outcome = x.project.OrganizationID, x.project.ID, audit.OutcomeSuccess
		ev.ResourceMetadata = map[string]any{"name": t.Name, "level": t.Level, "expiresAt": t.ExpiresAt, "serviceAccountId": x.account.ID, "workloadRuleId": x.rule.ID}
		return h.audit.Log(ctx, ev)
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}
