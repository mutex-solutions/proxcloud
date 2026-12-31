### Fixed

- A machine that was [detached](../metal-worker.md#detach-the-machine) from a managed Kubernetes cluster can be bound to the same cluster again, as after an upgrade. Before, the second bind waited for ever for the policies that the detach had deleted. The fix is in cluster chart 0.3.5.
- A suspension pauses the autoscaler of a cluster that a physical worker is held for or bound to, and it starts again after the resume. Before, the hold refused the pause, and the autoscaler could add billed VM workers while the project was suspended.
- The guide of the [Metal worker check](../metal-worker.md) names the switch and the call that record a machine without cards.

### Added

- `cluster_lost: true` with `force: true` detaches a machine from a cluster whose control plane never answers again. The firewall rules are removed and the cluster API stays blocked for the machine; nothing is read or deleted in the cluster. See [Detach the machine](../metal-worker.md#detach-the-machine).
