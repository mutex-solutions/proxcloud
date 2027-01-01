### Fixed

- A provider set to **Disabled** now refuses every new order, not only sandboxes and buckets. Before, a server, volume,
  network, cluster, database, file share or DNS zone could still be created there. Restores and clones into something
  new, snapshots, backups on request, public IPs and changes to a larger size are refused as well. The answer is `503`
  with "This location takes no new work now."; a bucket answered `409` before. What runs goes on, and can be stopped,
  made smaller and deleted. Orders are taken again as soon as the provider is public or private.
