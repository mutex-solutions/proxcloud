### Fixed

- **Image adoption on a platform with placement `shared`** (#788, `deploy/charts/proxcloud-sandbox` 0.2.3,
  `templates/identities.yaml`): on a platform the portal installed with sandboxes on the platform cluster, the cluster
  refused the job `sandboxTemplateAdopt` (`403`, an ERROR line `sandbox image adoption: read prepull pods` every five
  minutes), so with `imageAdoption` `on` the templates kept their old images; upgrade point 3 of the notes of `v0.14.2`
  could not work there. The job lists the prepull pods of `sandbox-system`, and in mode shared the sandbox chart gave
  the portal's identity pod reads only inside `sb-*` and `fn-*` namespaces. Chart 0.2.3 adds a Role
  `proxcloud-sandbox-prepull` in `sandbox-system` with one rule, `list` on `pods` (no `get`, no `watch`, no write, no
  Secret, no other namespace), bound to that identity. Placement `separate` and a site the installer set up hold the
  read in their cluster-wide rules and were not affected. After the upgrade to a release whose BOM pins the chart an
  operator does nothing: with `imageAdoption` `on` the templates `base` and `code-interpreter-v1` follow the new images
  at the job's next run, within five minutes of the apply. The chart is not pinned by this change: it is tagged and
  published first.
