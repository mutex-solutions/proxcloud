### Added

- On a managed platform with shared sandbox nodes and a project registry, operators can enable sandbox template imports in Managed services. Projects with both services attached can import an image by digest from their own registry without supplying credentials. The source image stays in place.

### Upgrade notes

- Managed imports are off by default. Upgrading without enabling them leaves existing template imports and builds unchanged. The new import mode requires an enabled project registry and shared sandbox placement; it does not enable RUN builds. Apply checks that the pinned worker can start on a sandbox node. Turning imports off stops new imports without removing existing templates, their pull access or the import infrastructure.
- The registry shows the measured space used by sandbox templates. Bytes retained after template deletion still count toward quota but are not billed once no template refers to them.
