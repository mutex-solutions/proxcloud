package billingjob

import (
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The last metered hours of a Vault are charged after it was taken out of service and after it was deleted.
func TestVaultChargedAfterItsEnd(t *testing.T) {
	for _, tc := range []struct {
		status, provider string
		gone, want       bool
	}{
		{externalservice.StatusPrivate, "vault", false, true},
		{externalservice.StatusDisabled, "vault", false, true},
		{externalservice.StatusDisabled, "vault", true, true},
		{externalservice.StatusPublic, "vault", false, false},
		{externalservice.StatusPrivate, "registry", false, false},
	} {
		es := &externalservice.ExternalService{Type: externalservice.TypeCloud, Status: tc.status, Config: map[string]any{"provider": tc.provider, "platformInstallationId": "pi-1234abcd", externalservice.AttachPolicyKey: false}}
		if tc.gone {
			es.Config[externalservice.DataGoneKey] = "2026-12-31T00:00:00Z"
		}
		if vaultCharged(es) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
}
