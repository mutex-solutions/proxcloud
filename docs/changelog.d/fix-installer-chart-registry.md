### Fixed

- **The chart registry that the installer runs takes charts only from the installer.** Every pod of the services cluster could write to it
  without a login, and ArgoCD installs the charts of Kubernetes clusters and databases from there. Now only ArgoCD reaches it, and only to read. The
  registry that `images.build: true` puts on the management cluster is the same. **A site in split mode gets this with
  `make services INVENTORY=inventory/mysite`, not with `make upgrade`.** That also pushes the two charts of the release again and makes ArgoCD fetch
  them again. Older chart versions that clusters and databases still use are not pushed again:
  [compare them once](../install.md#the-sites-own-chart-registry). A site with a `services.chart_repo` of its own does not install from this registry.
- `make upgrade` shows the error when it cannot read which database charts that registry has. It said only that the chart was not found.
