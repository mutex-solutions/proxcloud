package admin

import (
	"context"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetMetalProviderHold wires the provider fence even with the operator API off.
func (h *Handler) SetMetalProviderHold(f func(context.Context, string) (string, error)) {
	h.metalProviderHold = f
}

// SetMetalClasses wires the machine classes of the rental site for the check of missing prices.
func (h *Handler) SetMetalClasses(serviceID, site string, classes []metal.Class) {
	h.metalServiceID, h.metalSite, h.metalClasses = serviceID, site, classes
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

// metalGate covers the whole console mount, including reads.
func (h *Handler) metalGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.require(w, r, "admin:service:manage") {
			next.ServeHTTP(w, r)
		}
	})
}
