### Fixed

- A build of the experimental `omarchy` image no longer stops with
  `Permission check failed (/vms/<id>, VM.Config.Options)` after the ISO was downloaded.
- A PersistentVolumeClaim made from another claim or from a snapshot now says in its events that volume clones and
  snapshots are not available on this platform. Before, it stayed pending with a Proxmox permission error, which no role
  can repair: Proxmox copies a disk for `root@pam` alone.
- A Proxmox token policy that gives new API tokens an end date no longer leads to clusters and block volumes that stop
  working on that day. The portal refuses such a token at once and names the policy.
- The Proxmox permissions guide lists the two datacenter options that the platform needs open: the token policy and the
  restriction of tags.
