### Upgrade notes

- **Managed services: the upgrade to this release's BOM moves platform chart `proxcloud-platform` from 0.1.3 to
  0.1.4** (#713, #686). The chart differs from 0.1.3 in one rule of the ClusterRole of the portal's account on the
  management cluster: `delete` on MachineDeployments, which the removal of a node group's workers needs. A platform
  installed from this release has the rule. An installed platform gets it when the operator starts the upgrade
  (`docs/managed-services.md`, "Upgrade between BOMs"): from the BOM of 0.14.0 the plan has four rows, the release
  (record only) and `capi`, `capi-tenant` and `platform` from 0.1.3 to 0.1.4 (class chart). No machine is replaced
  and no pod of a tenant restarts. Until that upgrade a removed node group keeps its workers, as before this release,
  and the API log has a warning each time.

### Changed

- **The platform BOM pins platform chart `proxcloud-platform` 0.1.4** (#713, `deploy/platform/platform-bom.yaml`:
  the components `capi`, `capi-tenant` and `platform`, digest
  `sha256:5351624ffd0a90ce2ba803760a5e018bb7c6e7bad4591ec3635552036ec97e7a`, the manifest the registry serves for
  the tag `proxcloud-platform-v0.1.4`). The three entries list 0.1.2 and 0.1.3 in `upgradeFrom`: 0.1.3 is what the
  BOMs of 0.9.0 to 0.14.0 pin, 0.1.2 what those of 0.8.0 to 0.8.2 pin, and each chart version differs from the one
  before it in the provider's ClusterRole alone. Checked: `bom_verify.py` on this BOM and on every previous BOM,
  and the plan from each previous BOM by name (`TestPreviousBOMsMoveCertManager`). The move was not run on a lab.
