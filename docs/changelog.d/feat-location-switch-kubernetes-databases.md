### Added

- Kubernetes and Databases now follow the project location switch. Empty lists show how many clusters or databases are elsewhere. When several providers serve a location, you can still choose one when creating a resource.
- The Kubernetes form uses the worker location for sizes, quota and networks. Restoring a database backup creates a copy on the source database's provider (`web/client/src/pages/platform/DatabasesPage.tsx`).
