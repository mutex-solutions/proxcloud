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
}
