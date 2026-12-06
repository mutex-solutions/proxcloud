### Fixed

- **Kubernetes: a node group edit made while a group replaces its workers could leave the project over its quota**
  (#715, refs #667, `internal/platform/project/cloud_kamaji_create.go`). A group holds more workers than its count for a
  time: one more while it replaces its workers one by one (after an upgrade, for example), the old ones next to the new
  ones while it moves to another Proxmox node, and those of a scale-down that are not gone yet. They are servers and are
  in the replicas the cluster reports, so an edit to that many workers asked the quota for nothing: with a limit of 3
  servers, a group of 3 that was replacing a worker could be edited to 4. Such an edit is now counted as what the
  project holds once it has settled, the usage less the cluster's workers plus the new groups, each of the cluster's
  workers once. **A refusal that is new:** an edit to more workers than the count its node groups hold, and no more than
  the cluster holds as servers and reports as replicas, answers `409 Quota exceeded for <key>` when the project would
  end over a limit; `in use` in that answer leaves out the workers that are leaving. The workers another cluster of the
  project is replacing stay in the usage until they are gone, as for any create: with two clusters of 3 that both
  replace a worker and a limit of 7 servers, an edit of the first to 4 is refused, though the project ends at 7 once the
  second has its three workers again. The same edit within the limits passes as before, and so does an edit to no more
  workers than the node groups' count, than the cluster holds as servers and than the replicas it last reported, over a
  limit too. An edit that was refused before is refused with the same answer. The new check reads the project's usage:
  while that cannot be read, an edit it checks answers `503 Quota usage is temporarily unavailable`, like every edit
  that asks for something; before, it passed. One case to know: the count is read from the cluster's row, which is up to
  15 minutes old. While the row is older than a scale-up and was read while the group held more replicas than its count,
  an edit to more workers than that old count, one that changes nothing or scales down too, is taken for one that adds
  workers, and is refused if the project would end over a limit (for example after a limit was lowered, or after a
  server was created while the cluster's new workers were no servers yet): with a row of count 3 and 4 replicas, a group
  scaled to 5 since and a limit lowered to 3, an edit down to 4 answers 409, and passes once the row is refreshed; a
  list of the project's clusters refreshes the row. Not changed: the workers a removed node group left behind still
  count as the cluster's own while they exist. The server rows do not say which workers are leaving, and counting those
  out would refuse an edit that changes nothing in the minutes after one node group took the place of another.
