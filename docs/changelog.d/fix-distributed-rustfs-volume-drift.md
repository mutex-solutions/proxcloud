### Fixed

- Distributed RustFS preflight and reapply now reject missing bound drives after installation, or bindings that do not match the four configured local failure domains. The run does not replace missing data with empty claims, delete volumes or change the standalone path.
