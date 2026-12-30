package externalservice

import "regexp"

var vaultInstallationID = regexp.MustCompile(`^pi-[0-9a-f]{8}$`)

// VaultReference identifies a staged, disabled provider. It contains no
// upstream address, key or readiness flag and cannot authorize a data call.
type VaultReference struct{ InstallationID, Region string }

func (e *ExternalService) StagedVaultReference() (VaultReference, bool) {
	if e == nil || e.Type != TypeCloud || e.Provider() != "vault" || e.Status != StatusDisabled || e.Secret != nil || e.AttachToNewProjects() {
		return VaultReference{}, false
	}
	id, region := e.OwningInstallation(), str(e.Config["region"])
	regions, _ := e.Config["regions"].(map[string]any)
	svc, _ := e.Config["services"].(map[string]any)
	vault, _ := svc["vault"].(map[string]any)
	if !vaultInstallationID.MatchString(id) || region == "" || len(regions) != 1 || regions[region] == nil || len(svc) != 1 || len(vault) != 1 || vault[region] != false || e.Config[DataGoneKey] != nil {
		return VaultReference{}, false
	}
	return VaultReference{InstallationID: id, Region: region}, true
}
