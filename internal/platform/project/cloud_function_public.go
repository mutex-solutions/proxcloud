package project

// cloud_function_public.go — public endpoints of functions (docs/managed-functions.md#public-endpoints):
//
//	POST /api/v1/project/{id}/functions/{fn}/token   mint the function's caller token (shown once)
//
// A function is served on the public address while its Deployment carries the mark (function.LabelExposure and its two
// annotations, the label also on the pod template). The mark is written from the record only while every one of these
// holds: the member chose exposure public, the location offers functions, its public block is on and names the
// project, the function is not suspended and its project can be billed. Whatever takes one of them away strips the
// mark: the member's update, a suspend, the provider's save (SyncFunctionMarks) and the minute's deploy sync, which
// also catches what changes on no request (a project that stops being billable). The stored choice alone serves
// nothing.
//
// The caller token is 32 random bytes the server mints, never taken from a request. The record and the mark keep its
// SHA-256; the token itself is in the answer of the route that minted it and nowhere else: no other answer, record,
// cloud row, audit event, log line or MCP result.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// errNotPublic answers a call with the public proxy's token for a function that is not served on the public address.
const errNotPublic = "the function is not public"

// publicNotOffered is the answer to a public endpoint asked for where the location offers none to the project.
func publicNotOffered(key string) error {
	return httpx.BadRequest(key + ": a public endpoint is not offered here")
}

// publicAllowed reports that the member chose a public endpoint and the location offers one to the project.
func publicAllowed(fn *functionDoc, fc sandbox.FunctionsConfig) bool {
	return fn.Exposure == function.ExposurePublic && fc.Public.Allows(fn.ProjectID)
}

// publicRefused refuses what a body asks of a public endpoint (exposure public, a publicRateLimit) where the location
// does not offer one to the project: its public block is off or does not name the project. It also refuses a limit
// above the location's: a function may lower it, never raise it. What the body does not name is not looked at: a
// choice the operator has taken away since is kept, and serves nothing.
func publicRefused(given map[string]json.RawMessage, spec *function.Spec, fc sandbox.FunctionsConfig) error {
	_, named := given["exposure"]
	exposure := named && spec.Exposure == function.ExposurePublic
	raw, limited := given["publicRateLimit"]
	limited = limited && string(raw) != "null"
	switch {
	case !exposure && !limited:
		return nil
	case !fc.Public.Allows(spec.ProjectID) && exposure:
		return publicNotOffered("exposure")
	case !fc.Public.Allows(spec.ProjectID):
		return publicNotOffered("publicRateLimit")
	}
	if own, lim := spec.PublicRateLimit, fc.Public.WithDefaults().RateLimit; limited && own != nil && (own.RPS > lim.RPS || own.Burst > lim.Burst) {
		return httpx.BadRequest(fmt.Sprintf("publicRateLimit: at most %d requests a second and a burst of %d here", lim.RPS, lim.Burst))
	}
	return nil
}

// functionMark is the mark the function's Deployment is to carry (nil: none), given whether its location offers
// functions and whether its project can be billed (asked last, as it reads the project). The rate limit is the
// location's, or the function's own where that is lower; the auth annotation the hash of its token, AuthNone, or
// absent while a token function has no token (the public proxy then refuses every request).
func functionMark(fn *functionDoc, fc sandbox.FunctionsConfig, offered bool, billable func() bool) *function.Exposure {
	if !offered || fn.Suspended || !publicAllowed(fn, fc) || !billable() {
		return nil
	}
	limit := fc.Public.WithDefaults().RateLimit
	if own := fn.PublicRateLimit; own != nil && own.Check() == nil {
		limit = sandbox.RateLimit{RPS: min(limit.RPS, own.RPS), Burst: min(limit.Burst, own.Burst)}
	}
	auth := fn.TokenSHA256
	if fn.Auth == function.AuthNone {
		auth = function.AuthNone
	}
	return &function.Exposure{RateLimit: fmt.Sprintf("%d/%d", limit.RPS, limit.Burst), AuthSHA256: auth}
}

// markNow is functionMark of the function as its location and its project are now. A read that fails gives no mark.
func (h *Handler) markNow(ctx context.Context, fs *function.Service, fn *functionDoc) *function.Exposure {
	if fs == nil || fn.Exposure != function.ExposurePublic {
		return nil
	}
	es, err := h.esSvc.Get(ctx, fn.ServiceID)
	if err != nil {
		slog.Warn("function: read the provider for the public mark", "function", fn.ID, "err", err)
		return nil
	}
	return functionMark(fn, fs.Config(), h.functionsOffered(es, fs), func() bool {
		return h.projectBillable(ctx, fn.ProjectID, map[string]bool{})
	})
}

// markFunction writes the mark of markNow on the function's Deployment, or takes it away. A function without a
// Deployment yet is left to its first apply, which renders the mark (applyFunction).
func (h *Handler) markFunction(ctx context.Context, fs *function.Service, fn *functionDoc) error {
	if fs == nil {
		return nil
	}
	err := fs.SetExposure(ctx, fn.ProjectID, fn.ID, h.markNow(ctx, fs, fn))
	if errors.Is(err, function.ErrNotFound) {
		return nil
	}
	return err
}

// syncMarks brings the marks of a provider's function Deployments (live, as just listed) to what their records ask for
// now. A mark is written only after the record is read again: the member may have made the function private since
// the records were listed. A Deployment without a record is left to the deploy sync, which deletes it.
func (h *Handler) syncMarks(ctx context.Context, es *externalservice.ExternalService, fs *function.Service, byID map[string]*functionDoc, live map[string]function.Deployed) {
	offered := h.functionsOffered(es, fs)
	billable := map[string]bool{}
	var unread error // of the last want: whether its project can be billed is not known, so its mark stays as it is
	want := func(fn *functionDoc) *function.Exposure {
		unread = nil
		return functionMark(fn, fs.Config(), offered, func() (ok bool) {
			ok, unread = h.readProjectBillable(ctx, fn.ProjectID, billable)
			return ok
		})
	}
	for id, d := range live {
		fn := byID[id]
		if fn == nil {
			continue
		}
		mark := want(fn)
		if unread != nil {
			slog.Warn("function: read the project for the public mark", "function", id, "project", fn.ProjectID, "err", unread)
			continue
		}
		if d.Marked(mark) {
			continue
		}
		if mark != nil {
			var cur functionDoc
			if found, err := h.fns.Get(ctx, id, &cur); err != nil || !found {
				continue
			}
			if mark = want(&cur); unread != nil || d.Marked(mark) {
				continue
			}
		}
		if err := fs.SetExposure(ctx, d.ProjectID, id, mark); err != nil && !errors.Is(err, function.ErrNotFound) {
			slog.Warn("function: public mark", "function", id, "public", mark != nil, "err", err)
			continue
		}
		slog.Info("function: public mark", "function", id, "project", fn.ProjectID, "public", mark != nil)
	}
}

// SyncFunctionMarks brings the marks of a provider's public functions to what the provider allows now. The provider's
// save calls it (admin.Handler.SetFunctionMarks), so a public endpoint the operator takes away stops at the save
// while the cluster can be reached; a provider without a public function costs the save no cluster call. The
// minute's deploy sync does the same for every function of every provider.
func (h *Handler) SyncFunctionMarks(ctx context.Context, providerID string) error {
	if h.fns == nil || h.functionFor == nil {
		return nil
	}
	es, fs, err := h.functionSvc(ctx, providerID)
	if errors.Is(err, errNoPlacement) || errors.Is(err, function.ErrDisabled) {
		return nil // no cluster, or not a sandbox provider: nothing carries a mark
	}
	if err != nil {
		return err
	}
	var fns []functionDoc
	if err := h.fns.Find(ctx, pgdoc.M{"serviceId": providerID, "exposure": function.ExposurePublic}, &fns); err != nil || len(fns) == 0 {
		return err
	}
	live, err := fs.ListAll(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]*functionDoc, len(fns))
	for i := range fns {
		byID[fns[i].ID] = &fns[i]
	}
	h.syncMarks(ctx, es, fs, byID, live)
	return nil
}

// publicReportRefused reports whether an activity report of the public proxy names a function of these providers
// that is not served on the public address. A function without a record (deleted since) is stamped by nothing either
// way.
func (h *Handler) publicReportRefused(ctx context.Context, svcIDs, ids []string) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	var fns []functionDoc
	if err := h.fns.Find(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}, "serviceId": pgdoc.M{"$in": svcIDs}}, &fns); err != nil {
		return false, err
	}
	configs := map[string]*sandbox.FunctionsConfig{}
	for i := range fns {
		fc, seen := configs[fns[i].ServiceID]
		if !seen {
			if _, fs, err := h.functionSvc(ctx, fns[i].ServiceID); err == nil {
				c := fs.Config()
				fc = &c
			}
			configs[fns[i].ServiceID] = fc
		}
		if fc == nil || !publicAllowed(&fns[i], *fc) {
			return true, nil
		}
	}
	return false, nil
}

// newFunctionToken mints a caller token: 32 random bytes, and the hex SHA-256 of the token as it is sent.
func newFunctionToken() (token, sum string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand does not fail
	token = base64.RawURLEncoding.EncodeToString(b)
	s := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(s[:])
}

// functionToken mints the function's caller token; a new one replaces the old at once. The token is in this answer
// and never again; the record keeps its SHA-256, which the mark carries to the public proxy. It is answered where the
// location offers a public endpoint to the project, whatever the function's exposure, so that a token can be ready
// before the function is made public. It takes no body.
func (h *Handler) functionToken(w http.ResponseWriter, r *http.Request) {
	c, ok := h.functionCaller(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	fn, ok := h.functionOf(w, r, c)
	if !ok || !c.offered(w) {
		return
	}
	if !c.fs.Config().Public.Allows(fn.ProjectID) {
		h.fail(w, publicNotOffered("token"))
		return
	}
	ctx := r.Context()
	token, sum := newFunctionToken()
	now := time.Now().UTC()
	found, err := h.fns.SetByID(ctx, fn.ID, pgdoc.M{"tokenSha256": sum, "tokenSetAt": now, "updatedAt": now}, nil)
	if err != nil || !found {
		h.functionFail(w, cmp.Or(err, function.ErrNotFound))
		return
	}
	fn.TokenSHA256, fn.TokenSetAt, fn.UpdatedAt = sum, &now, &now
	// Not shown when the mark cannot be written: a token nobody has is no loss, the next mint replaces it.
	if err := h.markFunction(ctx, c.fs, fn); err != nil {
		h.functionFail(w, err)
		return
	}
	h.functionAudit(c, fn, nil, "CLOUD_RESOURCE_ACTION", "SET_TOKEN")
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]any{"token": token, "tokenSetAt": now})
}
