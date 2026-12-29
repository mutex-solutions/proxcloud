### Added

- Projects on shared managed sandboxes can build templates with RUN steps from the SDK, CLI or console. **Templates → Build** starts from the location's built-in base even in an empty project. No bucket or previous import is needed.

### Upgrade notes

- RUN builds are off by default. Enable them under **Managed services → Sandboxes** and apply the settings. The project needs the paired registry. One build runs at a time per installation. Turning builds off keeps existing templates usable. COPY and named snapshots stay off.
