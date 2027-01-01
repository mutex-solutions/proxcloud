## 2026-12-31: One-click app bundles

`apps/` embeds reviewed manifests and guest files in the release. `internal/apps` checks the same format when building a bundle and when opening a stored archive. It separates secret files from form values, renders DNS requests and limits privileged records to capabilities granted in Go. Loading a bundle does not offer an app or run a script.
