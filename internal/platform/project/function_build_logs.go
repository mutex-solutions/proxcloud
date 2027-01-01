package project

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type buildLog struct {
	Phase     string `json:"phase"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

func archiveBuildLogs(stages []sandbox.BuildLogStage) ([]buildLog, bool) {
	seen := map[string]bool{}
	var out []buildLog
	complete := len(stages) > 0
	for _, s := range stages {
		switch s.Phase {
		case "fetch", "kaniko", "run-image", "creator", "prepare-output", "push":
		default:
			continue
		}
		if seen[s.Phase] || s.Unavailable {
			complete = false
			continue
		}
		seen[s.Phase] = true
		var text strings.Builder
		for _, line := range s.Lines {
			clean := strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, line)
			clean = sandbox.RedactBuildText(clean)
			if text.Len()+len(clean)+1 > sandbox.BuildStageLogBytes {
				s.Truncated = true
				break
			}
			text.WriteString(clean)
			text.WriteByte('\n')
		}
		out = append(out, buildLog{Phase: s.Phase, Text: text.String(), Truncated: s.Truncated})
	}
	return out, complete && len(out) > 0
}

// Every terminal attempt has a committed final interval and revoked push
// login by now. Persist the archive or loss in a separate transaction BEFORE
// deletion, and never clean a replacement pod by name alone.
func (h *Handler) cleanBuilds(ctx context.Context) {
	var rows []buildRecord
	if err := h.buildStore().Find(ctx, pgdoc.M{"cleanupPending": true}, &rows, pgdoc.Sort(pgdoc.SortKey{Field: "cleanupCheck", Kind: pgdoc.KNum, NullsFirst: true}), pgdoc.Limit(16)); err != nil {
		return
	}
	for i := range rows {
		if ctx.Err() != nil {
			return
		}
		b := &rows[i]
		if len(b.Attempts) == 0 || b.OpenAttempt != "" {
			continue
		}
		a := &b.Attempts[len(b.Attempts)-1]
		if a.EndedAt == nil || a.PodUID == "" || a.CleanedAt != nil {
			continue
		}
		job := b.job()
		now := time.Now().UTC()
		if _, err := h.buildStore().SetByID(ctx, b.ID, pgdoc.M{"cleanupCheck": now.Unix()}, nil); err != nil {
			continue
		}
		if a.ArchivedAt == nil {
			read, cancel := context.WithTimeout(ctx, buildClusterTimeout)
			stages, err := h.buildExecutor.Logs(read, job)
			cancel()
			logs, complete := archiveBuildLogs(stages)
			lost := err != nil || !complete
			if lost && now.Sub(*a.EndedAt) < buildCaptureGrace {
				continue
			}
			a.Log, a.Lost, a.ArchivedAt = logs, lost, &now
		} else {
			if now.Sub(*a.EndedAt) < buildPodGrace {
				continue
			}
			write, cancel := context.WithTimeout(ctx, buildClusterTimeout)
			err := h.buildExecutor.Cleanup(write, job)
			cancel()
			if err != nil && now.Sub(*a.EndedAt) < buildCleanupLimit {
				continue
			}
			if err != nil { // the pod ended by its own deadline and its login has expired
				slog.Warn("function builds: gave up the cleanup of an attempt, its cluster cannot be read", "build", b.ID, "service", b.ServiceID, "err", err)
			}
			a.CleanedAt, b.CleanupPending = &now, false
		}
		// Retrying is blocked until cleanup completes. Supersession and the
		// deployment claim may run concurrently; never replace their state here.
		_, _ = h.buildStore().SetFieldsOne(ctx, pgdoc.M{"_id": b.ID, "cleanupPending": true, "openAttempt": nil, "lastAttempt": a.DispatchedAt}, pgdoc.M{"attempts": b.Attempts, "cleanupPending": b.CleanupPending}, nil)
	}
}

func (h *Handler) functionBuildLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	if !h.buildProjects[id] {
		httpx.WriteError(w, ghOff)
		return
	}
	var b buildRecord
	err := h.ghStep(r.Context(), id, rbac.ProjectCloudResourceRead, func(tc context.Context, step ghStep) error {
		ok, err := h.fns.Exists(tc, pgdoc.M{"_id": chi.URLParam(r, "fn"), "projectId": id})
		if err != nil {
			return err
		}
		if ok {
			ok, err = h.buildStore().FindOne(tc, pgdoc.M{"_id": chi.URLParam(r, "build"), "projectId": id, "functionId": chi.URLParam(r, "fn")}, &b)
			if err != nil {
				return err
			}
		}
		if !ok {
			return httpx.NotFound("function build not found")
		}
		return nil
	})
	if httpx.WriteError(w, err) {
		return
	}
	attempts := []map[string]any{}
	for _, a := range b.Attempts {
		attempts = append(attempts, map[string]any{"archived": a.ArchivedAt != nil, "lost": a.Lost, "stages": a.Log})
	}
	httpx.OK(w, map[string]any{"attempts": attempts})
}
