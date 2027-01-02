### Fixed

- A volume change that was running when the node of a protected server died no longer blocks the project for good. After the
  failover the portal looked for the server only on its old node, so the project's volume changes, server resizes and deletes
  at that location, and the deletion of the project, were refused even once that node was back. The services sync now finds
  the server on its new node and settles the change as soon as the old node answers again. An operation that is stuck like
  this already settles by itself after the upgrade.
