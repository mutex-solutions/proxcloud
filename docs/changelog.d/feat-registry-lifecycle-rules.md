### Upgrade notes

- Upgrade the registry front before enabling life cycle rules. Automatic removal waits until the front confirms it can protect signatures when a new tag points to the signed image.

### Added

- **Projects can preview and save registry life cycle rules through the API.** Protect tags, keep the newest tags, or remove tags by time since push or last pull. Rules are off by default. The first run waits an hour after a change, then runs daily. A change cancels unfinished work. Run history shows the outcome for each tag for 30 days.
- Life cycle rules remove tags only. Space returns after the registry cleans up untagged images. Protect tags your clusters need for restarts and rollbacks: a node can use a local copy without recording a pull.
