### Fixed

- On sites with several Proxmox providers, `LIST_FLAVORS` hides GPU sizes with no mapping at the selected location. It keeps sizes for Kubernetes nodes and sizes with a missing storage profile. Sites with one provider keep the full catalog.
- Resize still offers sizes with the server's GPU model and count after the operator removes the last mapping.
