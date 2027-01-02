### Fixed

- Coding tasks: deleting a model key while a run used it threw away the result of that run. The delete now answers `409` until the run has ended or was stopped.
- Coding tasks: scheduling the deletion of a project and cancelling it again left a running task without a worker, so its result was lost and it could not be stopped. A run at work is now followed and saved meanwhile, and one that has not started yet starts after the cancel.
- Coding tasks: a run that the provider's sandbox timeout cut short also shortened every later turn of its task. Each turn now starts from the time limit that was asked for.
- The price preview of a sandbox without a GPU left out price rules for sandboxes without a GPU, which the bill applies.

### Changed

- A coding task takes at most 100 turns. Start a new task after that.
