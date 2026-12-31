package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultOperateRouteFences(t *testing.T) {
	const operator = "operator"
	console := &httpx.RequestContext{Sub: "user", Issuer: operator, Azp: "console"}
	for _, tc := range []struct {
		name     string
		identity *httpx.RequestContext
		want     int
		platform bool
	}{
		{"anonymous", nil, 403, true}, {"sigv4", &httpx.RequestContext{Sub: "admin", SigV4KeyID: "a"}, 403, true}, {"project", &httpx.RequestContext{Sub: "admin", ProjectToken: &httpx.ProjectToken{}}, 403, true},
		{"pat", &httpx.RequestContext{Sub: "admin", PAT: true}, 403, true}, {"customer realm", &httpx.RequestContext{Sub: "user", Issuer: "customer"}, 403, true},
		{"platform off", console, 404, false}, {"no audit", console, 503, true},
	} {
		h := Handler{adminIssuer: operator, adminClientID: "console"}
		if tc.platform {
			h.platform = &platformlife.Store{}
		}
		handlers := map[string]http.HandlerFunc{"custody": h.platformVaultCustody, "confirm": h.platformVaultCustodyConfirm, "snapshot": h.platformVaultSnapshot, "export": h.platformVaultExport, "restart": h.platformVaultRestartVoters, "renew": h.platformVaultRenewCertificates}
		if tc.name == "customer realm" || tc.identity == console {
			handlers["status"], handlers["voters"] = h.platformVaultStatus, h.platformVaultVoters
		}
		for route, handle := range handlers {
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
			if tc.identity != nil {
				req = req.WithContext(httpx.WithRC(req.Context(), tc.identity))
			}
			w := httptest.NewRecorder()
			handle(w, req)
			if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
				t.Error(tc.name, route, w.Code, w.Header())
			}
		}
	}
	for _, action := range []string{"custody", "custody/confirm", "snapshot", "export", "prepare", "voters/restart", "certificates/renew"} {
		if !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/" + action) {
			t.Error("generic audit would capture the answer of", action)
		}
	}
	if auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/runs") {
		t.Error("runs lost their audit row")
	}
}

// auditRows is an audit log that loses the rows of one outcome.
type auditRows struct {
	rows []string
	lose string
}

func (a *auditRows) log(_ context.Context, outcome string) error {
	if a.rows = append(a.rows, outcome); outcome == a.lose {
		return errors.New("audit store")
	}
	return nil
}

func TestVaultKitAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		lose string
		want int
		body string
	}{
		{"kit", nil, "", 200, "encrypted kit"},
		{"reason", platformlife.VaultInstallStop("A recovery kit waits."), "", 409, "A recovery kit waits."},
		{"busy", platformlife.ErrVaultBusy, "", 409, "Another Vault operation"},
		{"unknown failure", errors.New("upstream-private"), "", 409, "No recovery kit"},
		{"no audit", platformlife.ErrVaultCustody, audit.OutcomeFailure, 503, "audit"},
	} {
		w, rows := httptest.NewRecorder(), &auditRows{lose: tc.lose}
		issueVaultKit(t.Context(), w, "pi-0123abcd", rows.log, func(context.Context) ([]byte, error) { return []byte("encrypted kit"), tc.err })
		if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.body) || strings.Contains(w.Body.String(), "upstream-private") || (tc.err != nil) != slices.Equal(rows.rows, []string{audit.OutcomeFailure}) {
			t.Error(tc.name, w.Code, w.Body, rows.rows)
		}
		if tc.err != nil && strings.Contains(w.Body.String(), "encrypted kit") || tc.err == nil && !strings.Contains(w.Header().Get("Content-Disposition"), "vault-recovery-kit-pi-0123abcd.pgp") {
			t.Error(tc.name, w.Header())
		}
	}
}

func TestVaultSnapshotGoesOnWithoutTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	w, rows, release, ended := httptest.NewRecorder(), &auditRows{}, make(chan struct{}), make(chan error, 1)
	recorded := make(chan struct{})
	snapshotVault(ctx, w, time.Millisecond, func(ctx context.Context, outcome string) error {
		err := rows.log(ctx, outcome)
		if outcome != "INTENT" {
			ended <- ctx.Err()
			close(recorded)
		}
		return err
	}, func(ctx context.Context) error { <-release; return ctx.Err() })
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"running":true`) {
		t.Fatal(w.Code, w.Body)
	}
	cancel()
	close(release)
	<-recorded
	if err := <-ended; err != nil || !slices.Equal(rows.rows, []string{"INTENT", audit.OutcomeSuccess}) {
		t.Fatal("outcome not recorded", err, rows.rows)
	}

	w, rows = httptest.NewRecorder(), &auditRows{}
	snapshotVault(t.Context(), w, time.Minute, rows.log, func(context.Context) error { return platformlife.ErrVaultBusy })
	if w.Code != 409 || !slices.Equal(rows.rows, []string{"INTENT", audit.OutcomeFailure}) {
		t.Fatal("a refusal must reach the operator", w.Code, rows.rows)
	}
	w, rows = httptest.NewRecorder(), &auditRows{lose: "INTENT"}
	snapshotVault(t.Context(), w, time.Minute, rows.log, func(context.Context) error { t.Error("ran without its audit row"); return nil })
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}

func TestVaultExportAnswer(t *testing.T) {
	for _, mode := range []string{"whole", "cut", "refused"} {
		t.Run(mode, func(t *testing.T) {
			rows := &auditRows{}
			srv := httptest.NewServer(middleware.Recoverer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				exportVault(r.Context(), w, "pi-0123abcd", time.Minute, rows.log, func(dst *vaultExportBody) (platformlife.VaultExportReceipt, error) {
					if mode == "refused" {
						return platformlife.VaultExportReceipt{}, platformlife.VaultInstallStop("There is no verified snapshot.")
					}
					if _, err := io.WriteString(dst, "bundle"); err != nil {
						t.Error(err)
					}
					if mode == "cut" {
						return platformlife.VaultExportReceipt{}, platformlife.ErrVaultExport
					}
					return platformlife.VaultExportReceipt{SHA256: "sum"}, nil
				})
			})))
			defer srv.Close()
			resp, err := http.Get(srv.URL)
			if mode == "cut" && err != nil {
				return // cut off before the headers arrived
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			switch mode {
			case "whole":
				if err != nil || resp.StatusCode != 200 || string(body) != "bundle" || resp.Trailer.Get(vaultExportSum) != "sum" || resp.Header.Get("Content-Type") != "application/x-tar" {
					t.Fatal(resp.StatusCode, string(body), err, resp.Trailer)
				}
			case "cut":
				if err == nil {
					t.Fatal("a partial export looks whole")
				}
			case "refused":
				if resp.StatusCode != 409 || !strings.Contains(string(body), "no verified snapshot") || resp.Header.Get("Trailer") != "" || strings.Contains(resp.Header.Get("Content-Disposition"), "tar") {
					t.Fatal(resp.StatusCode, string(body), resp.Header)
				}
			}
		})
	}
}

func TestVaultExportEndsForAStalledClient(t *testing.T) {
	ended := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrapped := middleware.NewWrapResponseWriter(w, r.ProtoMajor) // as the access log does
		exportVault(r.Context(), wrapped, "pi-0123abcd", 200*time.Millisecond, (&auditRows{}).log, func(dst *vaultExportBody) (platformlife.VaultExportReceipt, error) {
			var err error
			for chunk := make([]byte, 1<<20); err == nil; {
				_, err = dst.Write(chunk)
			}
			ended <- err
			return platformlife.VaultExportReceipt{}, platformlife.ErrVaultExport
		})
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() // never read
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("a client that reads nothing holds the export")
	}
}
