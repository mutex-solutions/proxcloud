### Fixed

- A load balancer can be deleted at once after the portal was restarted while it replaced the appliances. Before, the
  delete removed both appliances and then answered "The server is still being created" for up to 25 minutes, and the
  public address stayed held and billed for that time. The unfinished VM now goes first. If Proxmox still works on it or its
  host is down, the delete answers `409` and the load balancer keeps serving. Deleting the project works the same way.
