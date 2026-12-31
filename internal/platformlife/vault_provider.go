package platformlife

import "github.com/mutex-solutions/proxcloud/internal/platform/externalservice"

// VaultReleaseMatches requires the exact installed BOM and applied chart, not
// the latest BOM, chart name alone or a purported digest in a request.
func (in *Installation) VaultReleaseMatches() bool {
	return in != nil && in.Status.Phase == PhaseReady && in.vaultRuntimeMatches()
}

func (in *Installation) vaultRuntimeMatches() bool {
	if in == nil || in.Status.BOM == nil || in.Status.TargetBOM != nil || in.Status.Phase != PhaseReady && in.Status.Phase != PhaseApplying || in.recordedVault() == nil {
		return false
	}
	b, ok := Lookup(in.Status.BOM.SHA256)
	if !ok || b.Release != in.Status.BOM.Release {
		return false
	}
	c := b.Feature(FeatureVault)
	if c == nil || b.validateVaultComponent(*c) != nil {
		return false
	}
	n := 0
	for _, applied := range in.Status.Components {
		if applied.Name != FeatureVault {
			continue
		}
		if applied.Cluster != ClusterWorkload || !applied.Managed || applied.Version != c.Chart.Version || applied.Digest != c.Chart.Digest || applied.AppliedAt == nil {
			return false
		}
		n++
	}
	return n == 1
}

// StagedVaultProvider returns a disabled, non-secret preview. Only the guarded
// publisher may promote it after checking the exact release, recovery custody,
// continuity, backup and physical headroom. A workload record alone is not proof.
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
