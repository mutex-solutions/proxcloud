### Changed

- **The reviewed baseline of the Ubuntu 26.04 Kubernetes node image names the December Ubuntu updates**
  (`images/vm_export/baselines/ubuntu-2604-k8s.json`): `cloud-init` `26.2-0ubuntu1~26.04.2` (was
  `26.2-0ubuntu1~26.04.1`; in `resolute-security` since 2026-11-18,
  [USN-9153-1](https://ubuntu.com/security/notices/USN-9153-1)) and `qemu-guest-agent` `1:10.2.1+ds-1ubuntu3.4` (was
  `1:10.2.1+ds-1ubuntu3.3`; in `resolute-updates` since 2026-12-03). The exports of the node templates 1.35.11, 1.36.7
  and 1.37.3 built on 2026-12-05 stopped at the review with `review refused: packages.cloud-init,
  packages.qemu-guest-agent` and published nothing, as the gate is meant to: a changed package set needs a reviewed
  baseline. The comparison is unchanged: both versions stay exact, no field left the diff, and a template with the
  November versions is now the one refused (`ReviewTests`). The review prints field names only and the inventory stays
  private, so the two versions come from the Ubuntu archive (the only newer ones published before the builds), not
  from a reading of the templates: the next export of each template is the check, and it refuses again if a template
  holds anything else. No export was run by this change.
