## 2026-12-31: Runner pools keep their scale set across a resize and a reconnect

- What: `runnerChange` replaces only the configuration and size of a paused pool. The runners callback moves the project's pools of the same installation to the new grant revision in its own transaction. `leaveRunnerSet` drops the scale set of a pool without VM slots after the App confirms that the installation is gone, with a system audit event that carries the set's ID.
- Why: a pool that had run once could not be resized, and a new connection or an uninstalled App locked its quota and its project for good.
