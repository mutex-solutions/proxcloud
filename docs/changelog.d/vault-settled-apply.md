### Fixed

- A platform with a running managed Vault takes settings, node changes, Apply and upgrades again. Before, every save and every run was refused from the first Vault step on. The Vault settings, seal, provider and disk stay as they are, and a run stops before it changes anything when the namespace `vault` has a disk that is not the recorded one.
- While the Vault setup is not finished or a recovery is open, a refused save or run now names the step that goes on.
