package platformlife

import "github.com/mutex-solutions/proxcloud/internal/platform/externalservice"

// StagedVaultProvider is a non-secret preview only. Do not write or attach
// it to projects. Even a complete workload record does not prove custody or
// a restorable snapshot. There is deliberately no active provider factory.
func (in *Installation) StagedVaultProvider(region string) (*externalservice.ExternalService, error) {
	r := in.recordedVault()
	if r == nil || !label.MatchString(region) || len(region) > 63 {
		return nil, ErrVaultPreserved
	}
	return &externalservice.ExternalService{
		Name: in.Name + " Vault", Type: externalservice.TypeCloud, Status: externalservice.StatusDisabled,
		Config: map[string]any{
			ProviderMarker: in.ID, "provider": FeatureVault, "region": region,
			"regions":  map[string]any{region: map[string]any{}},
			"services": map[string]any{FeatureVault: map[string]any{region: false}},
			"vault":    map[string]any{"host": r.Host}, externalservice.AttachPolicyKey: false,
		},
	}, nil
}
