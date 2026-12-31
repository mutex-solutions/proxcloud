package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	runnerFlows       = "github_runner_flows"
	runnerGrants      = "github_runner_links"
	runnerProofMethod = "user-list-organization-runners/v1"
)

func (h *Handler) ConfigureRunnerLinks(ctx context.Context, db *pgdoc.DB, enc *textcrypt.Encryptor, keys *textcrypt.BlobKeys, console, allow string) error {
	return configureLinks(ctx, &h.runnerLinks, db, enc, keys, console, allow, runnerFlows, runnerGrants)
}

type runnerFlow struct {
	ghFlow
	Organization string `json:"organization"`
}

type runnerGrant struct {
	Generation string     `json:"generation"`
	Revision   string     `json:"revision"`
	LinkedBy   string     `json:"linkedBy"`
	Method     string     `json:"method"`
	GrantedAt  time.Time  `json:"grantedAt"`
	Proof      ghEnvelope `json:"proof"`
}

func (g runnerGrant) aad(project string) []byte {
	b, _ := json.Marshal([]any{"github/runners/v1", g.Method, project, g.Generation, g.Revision, g.LinkedBy, g.GrantedAt.UTC()})
	return b
}

func (h *Handler) runnerStep(ctx context.Context, project string, fn func(context.Context, ghStep) error) error {
	return h.linkStep(ctx, h.runnerLinks, githubapp.Runners, project, rbac.ProjectCloudResourceManage, fn)
}

func (h *Handler) runnerConnect(w http.ResponseWriter, r *http.Request, project, org string, installed bool) {
	var location string
	err := h.runnerStep(r.Context(), project, func(ctx context.Context, s ghStep) error {
		if !githubapp.ValidOrganization(org) {
			return httpx.BadRequest("Provide a GitHub organization login")
		}
		state, u, err := s.client.BeginLink(s.scope, s.g.redirect, installed)
		if err != nil {
			return ghUnavailable
		}
		location = u
		return s.g.db.C(runnerFlows).Upsert(ctx, project, runnerFlow{ghFlow{Digest: ghDigest(state), Phase: "exchange", Expires: time.Now().Add(30 * time.Minute).Unix()}, org})
	})
	if !httpx.WriteError(w, err) {
		httpx.OK(w, map[string]string{"url": location})
	}
}

func runnerFlowAt(ctx context.Context, s ghStep, state, phase string) (runnerFlow, error) {
	var flow runnerFlow
	if s.client.VerifyState(s.scope, state) != nil {
		return flow, ghStale
	}
	ok, err := s.g.db.C(runnerFlows).GetForUpdate(ctx, s.scope.Project, &flow)
	if err != nil {
		return flow, err
	}
	if !ok || !flow.matches(state, phase, time.Now()) || !githubapp.ValidOrganization(flow.Organization) {
		return flow, ghStale
	}
	return flow, nil
}

func (h *Handler) runnerCallback(w http.ResponseWriter, r *http.Request, project, code, state string) {
	var org string
	var client *githubapp.Client
	err := h.runnerStep(r.Context(), project, func(ctx context.Context, s ghStep) error {
		f, err := runnerFlowAt(ctx, s, state, "exchange")
		if err != nil {
			return err
		}
		client, org, f.Phase = s.client, f.Organization, "claimed"
		return s.g.db.C(runnerFlows).Upsert(ctx, project, f)
	})
	if httpx.WriteError(w, err) {
		return
	}
	pools := runners.NewStore(h.runnerLinks.db)
	if err := pools.Ensure(r.Context()); httpx.WriteError(w, err) {
		return
	}
	network, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	proof, err := client.ExchangeRunner(network, code, h.runnerLinks.redirect, org)
	if err != nil {
		httpx.WriteError(w, httpx.NewError(403, 403, "GitHub organization administrator access could not be verified; connect again"))
		return
	}
	err = h.runnerStep(r.Context(), project, func(ctx context.Context, s ghStep) error {
		f, err := runnerFlowAt(ctx, s, state, "claimed")
		if err != nil {
			return err
		}
		if !strings.EqualFold(f.Organization, proof.Organization) {
			return ghStale
		}
		row := runnerGrant{Generation: s.scope.Generation, Revision: pgdoc.NewID(), LinkedBy: s.scope.Subject, GrantedAt: time.Now().UTC(), Method: runnerProofMethod}
		b, err := json.Marshal(proof)
		if err != nil {
			return err
		}
		row.Proof.Key, row.Proof.Blob, err = s.g.keys.Seal(b, row.aad(project))
		if err != nil {
			return ghUnavailable
		}
		if err = s.g.db.C(runnerGrants).Upsert(ctx, project, row); err != nil {
			return err
		}
		if err = pools.Regrant(ctx, project, proof.InstallationID, row.Revision); err != nil {
			return err
		}
		_, err = s.g.db.C(runnerFlows).DeleteOne(ctx, pgdoc.M{"_id": project})
		return err
	})
	if !httpx.WriteError(w, err) {
		httpx.OK(w, map[string]string{"purpose": "runners", "organization": proof.Organization, "projectId": project})
	}
}

// Called inside a project/registration-locked transaction. A grant for a
// different project, old generation or former portal manager cannot authorize.
func (h *Handler) runnerGrant(ctx context.Context, project *Project, gen string) (runnerGrant, githubapp.RunnerOrganization, error) {
	var row runnerGrant
	var proof githubapp.RunnerOrganization
	g := h.runnerLinks
	ok, err := g.db.C(runnerGrants).GetForUpdate(ctx, project.ID, &row)
	if err != nil {
		return row, proof, err
	}
	if !ok || row.Generation != gen {
		return runnerGrant{}, proof, nil
	}
	if row.Method != runnerProofMethod || row.LinkedBy == "" || row.GrantedAt.IsZero() || row.Revision == "" {
		return row, proof, ghUnavailable
	}
	allowed, err := h.policy.HasProjectPermission(ctx, row.LinkedBy, project, rbac.ProjectCloudResourceManage)
	if err != nil {
		return row, proof, err
	}
	if !allowed {
		_, err := g.db.C(runnerGrants).DeleteOne(ctx, pgdoc.M{"_id": project.ID})
		return runnerGrant{}, proof, err
	}
	b, err := g.keys.Open(row.Proof.Key, row.Proof.Blob, row.aad(project.ID))
	if err != nil || json.Unmarshal(b, &proof) != nil || !githubapp.ValidOrganization(proof.Organization) || proof.OrganizationID <= 0 || proof.GitHubUserID <= 0 || proof.InstallationID <= 0 {
		return row, githubapp.RunnerOrganization{}, ghUnavailable
	}
	return row, proof, nil
}

func (h *Handler) runnerLinkStatus(w http.ResponseWriter, r *http.Request, project string) {
	w.Header().Set("Cache-Control", "no-store")
	var proof githubapp.RunnerOrganization
	var modes map[string][]string
	err := h.runnerStep(r.Context(), project, func(ctx context.Context, s ghStep) error {
		var err error
		_, proof, err = h.runnerGrant(ctx, s.project, s.scope.Generation)
		modes = h.runnerNetworkModes(s.project, proof.Organization)
		return err
	})
	if !httpx.WriteError(w, err) {
		httpx.OK(w, map[string]any{"purpose": "runners", "organization": proof.Organization, "networkModes": modes})
	}
}

// runnerAuthorization reads only the runner registration and project grant.
// Do not hold SQL locks over GitHub. Re-read the grant revision at commit.
func (h *Handler) runnerAuthorization(ctx context.Context, p *Project) (*githubapp.Client, runnerGrant, githubapp.RunnerOrganization, error) {
	g := h.runnerLinks
	if g == nil || !g.projects[p.ID] || p.Status != StatusEnabled || p.Deleting() {
		return nil, runnerGrant{}, githubapp.RunnerOrganization{}, runners.Refused("project is disabled or not on the runner project list", nil)
	}
	c, gen, err := g.app(ctx, githubapp.Runners)
	if err != nil {
		return nil, runnerGrant{}, githubapp.RunnerOrganization{}, err
	}
	row, proof, err := h.runnerGrant(ctx, p, gen)
	return c, row, proof, err
}

func (h *Handler) resolveRunner(ctx context.Context, project, pool string, config runners.Config) (runners.Admission, error) {
	return h.resolveRunnerPlacement(ctx, project, pool, config, nil)
}

// runnerProjectPolicy returns a definite drain reason, or the original error
// for unverified billing. It never treats a storage outage as suspension.
func (h *Handler) runnerProjectPolicy(ctx context.Context, p *Project) error {
	if p.IsDisabled() {
		if p.DisabledByOperator {
			return runnerPolicyError(runners.DrainProjectDisabled)
		}
		return runnerPolicyError(runners.DrainBillingSuspended)
	}
	if err := h.sandboxBillingGate(ctx, p); err != nil {
		if err == errBillingSuspended {
			return runnerPolicyError(runners.DrainBillingSuspended)
		}
		return err
	}
	return nil
}

type runnerPolicyError runners.DrainReason

func (e runnerPolicyError) Error() string { return string(e) }

func (h *Handler) resolveRunnerPlacement(ctx context.Context, project, pool string, config runners.Config, placed *runners.VM) (runners.Admission, error) {
	b, err := h.proveRunnerGroup(ctx, project, config)
	if err != nil {
		return runners.Admission{Binding: b}, err // carries identity, not authorization, to the listener
	}
	return h.placeRunner(ctx, project, pool, config, b, placed)
}

// proveRunnerGroup reads on GitHub that the project's organization still has the private group. Each call costs two
// requests of the hourly quota that all pools of the installation share.
func (h *Handler) proveRunnerGroup(ctx context.Context, project string, config runners.Config) (runners.Binding, error) {
	var b runners.Binding
	if h.runnerGate == nil || h.runnerLinks == nil || !h.runnerLinks.projects[project] {
		return b, runners.Refused("no qualified site, or the project is not on the runner project list", nil)
	}
	var c *githubapp.Client
	var row runnerGrant
	var proof githubapp.RunnerOrganization
	db := h.runnerLinks.db
	err := db.WithTx(ctx, func(tc context.Context) error {
		var p Project
		ok, err := db.C("project").GetForUpdate(tc, project, &p)
		if err != nil || !ok {
			return runners.Refused("project could not be read", err)
		}
		// A named refusal is for the log. The error beside it still gives the listener its drain verdict and retry delay.
		if err := h.runnerProjectPolicy(tc, &p); err != nil {
			return errors.Join(runners.Refused("project is disabled, or its billing is suspended or could not be read", err), err)
		}
		if c, row, proof, err = h.runnerAuthorization(tc, &p); err != nil {
			return errors.Join(runners.Refused("GitHub App registration or the project's organization link", err), err)
		}
		return nil
	})
	if err != nil {
		return b, err
	}
	if row.Revision == "" || !strings.EqualFold(proof.Organization, config.Organization) {
		return b, runners.Refused("the project's organization link", nil)
	}
	b = runners.Binding{ProjectID: project, Organization: proof.Organization, Group: config.Group, InstallationID: proof.InstallationID, AdminVerified: true, CheckedAt: time.Now().UTC(), GrantRevision: row.Revision}
	b.GroupID, err = c.PrivateRunnerGroup(ctx, proof, config.Group)
	if err != nil {
		return b, errors.Join(runners.Refused("runner group is missing, public or could not be verified on GitHub", err), err)
	}
	b.PrivateOnly = true
	return b, nil
}

// placeRunner asks the site alone. The site refuses a binding that is five minutes old.
func (h *Handler) placeRunner(ctx context.Context, project, pool string, config runners.Config, b runners.Binding, placed *runners.VM) (a runners.Admission, err error) {
	if gate, ok := h.runnerGate.(*qualifiedRunnerSite); ok && placed != nil {
		a, err = gate.resolve(ctx, project, pool, config, b, placed)
	} else {
		a, err = h.runnerGate.ResolveRunner(ctx, project, pool, config, b)
	}
	if err == nil && config.NetworkID != "" {
		h.limitRunnerNetwork(ctx, project, pool, config, &a)
	}
	a.Binding = b // the site adapter has no authority to choose an installation or group
	return a, err
}

func (h *Handler) checkRunnerRevision(ctx context.Context, p *Project, b runners.Binding) error {
	_, row, proof, err := h.runnerAuthorization(ctx, p)
	if err != nil || b.GrantRevision == "" || row.Revision != b.GrantRevision || proof.InstallationID != b.InstallationID || !strings.EqualFold(proof.Organization, b.Organization) {
		return runners.Refused("the project's organization link changed", nil)
	}
	return nil
}
