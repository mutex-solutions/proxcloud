### Fixed

- **Kubernetes: a hand-edited non-numeric `machineCount` no longer drains a moved node group's old workers early**
  (refs #721, #714, `internal/cloud/kamaji/service.go`). The chart values are normally JSON numbers, but a hand edit
  can leave `machineCount` as a string. The prune read it as 0 while the chart could still render the group, and
  deleted the group's old MachineDeployments at once, before replacements were ready. A group whose present
  `machineCount` is not a number is now left alone until the values are readable; groups that left the values are
  still pruned as before.
