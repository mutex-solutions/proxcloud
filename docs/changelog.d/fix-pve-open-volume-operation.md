### Fixed

- An open volume operation no longer makes a whole Proxmox project free of charge. While the type of a large volume was
  changed, or after the API stopped during a volume change, a disk resize or a server delete, everything the project had
  on that provider was written off after 30 minutes. Its servers are now read and billed through it. This holds from the
  upgrade on: time that was written off before is not charged later.
- The services sync settles a volume operation that a stopped API left open, once its task has ended. Before, it
  waited for the project's next volume action or an operator, and the project's rows and isolation rules were not
  refreshed until then. A holder VM that was created but not yet named no longer blocks the project either.
- A volume that stayed marked as moving after the API stopped is released by the sync, without a change in the database.
  It takes 3 hours, and proof that no operation is open and no Proxmox task runs. The volume keeps its id, name and dates
  where the operation journal shows where its disk went.
