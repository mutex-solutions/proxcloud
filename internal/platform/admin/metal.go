package admin

import (
	"context"
	"net/http"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetMetalProviderHold wires the provider fence even with the operator API off.
func (h *Handler) SetMetalProviderHold(f func(context.Context, string) (string, error)) {
	h.metalProviderHold = f
}

// Call under the provider write lock (or provider row lock for ordinary edits).
func (h *Handler) checkMetalProvider(ctx context.Context, id string) error {
	if h.metalProviderHold == nil {
		return nil
	}
	l, err := h.metalProviderHold(ctx, id)
	if err == nil && l != "" {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Provider change is blocked by Metal lease or machine "+l)
	}
	return err
}
