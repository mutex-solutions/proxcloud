## 2026-12-31: App updates and interrupted packages

The app runner keeps the reason `update` for every run after an update that failed, until a run succeeds, as it does for `install`. The stored run already holds the reason, so an update that failed before this change is repeated too. The `apply` scripts finish an interrupted `dpkg` and get the packages that a cut update left missing before they install packages again.
