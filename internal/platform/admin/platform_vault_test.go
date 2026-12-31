package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func TestVaultPreservationReturnsConflict(t *testing.T) {
	w := httptest.NewRecorder()
	if !platformStoreErr(w, fmt.Errorf("private-diagnostic: %w", platformlife.ErrVaultPreserved)) || w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), platformlife.CodeVaultPreserved) || strings.Contains(w.Body.String(), "private-diagnostic") {
		t.Error("expected a sanitized Vault preservation conflict")
	}
	w = httptest.NewRecorder()
	if !platformStoreErr(w, fmt.Errorf("private-diagnostic: %w", platformlife.VaultInstallStop("send vault/continue"))) || w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), platformlife.CodeVaultPreserved) || !strings.Contains(w.Body.String(), "send vault/continue") || strings.Contains(w.Body.String(), "private-diagnostic") {
		t.Error("the operator does not see the next step", w.Body)
	}
}

func TestVaultProviderCannotBeEditedOrPublished(t *testing.T) {
	v := map[string]any{"provider": "vault"}
	for _, pair := range [][2]map[string]any{{v, nil}, {nil, v}, {v, v}, {{"provider": "registry"}, v}} {
		if vaultProviderEditErr(pair[0], pair[1]) == nil || kindChangeErr(pair[0], pair[1]) == nil {
			t.Fatal("generic API accepted Vault provider mutation")
		}
	}
	if vaultProviderEditErr(nil, map[string]any{"provider": "registry"}) != nil {
		t.Fatal("unrelated provider blocked")
	}
	w := httptest.NewRecorder()
	if !platformStoreErr(w, fmt.Errorf("private-diagnostic: %w", platformlife.ErrVaultUnavailable)) || w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "private-diagnostic") {
		t.Fatal("activation rejection not sanitized")
	}
}
