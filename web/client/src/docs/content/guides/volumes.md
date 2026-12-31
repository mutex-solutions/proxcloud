# Block Volumes and Snapshots

Block storage gives your servers extra disks beyond the root disk they boot from. The **Storage** group in the sidebar covers volumes alongside object storage buckets — the latter has [its own guide](/docs/guides/object-storage).

## Volumes

A **volume** (under **Storage → Volumes**) is a disk you can attach to your servers. The **Create volume** dialog asks for an optional name (without one, a volume is named after its server and slot), a size in GiB, a storage type and a server. Pick **No server (standalone)** to create a volume that belongs to no server yet and attach it later; ProxCloud keeps it on a holder VM of the project that you never see, since on Proxmox VE every disk belongs to a VM. The storage types are the storage profiles your operator publishes for the region; their specs (shared, thin, snapshots, replication) are shown next to each name. If there is only one type, it is selected automatically. The disk is created on the storage of the server's host, so if that storage is too full the dialog shows "Not enough free space" and nothing is created; pick a smaller size or another type. The volume starts out empty — format and mount it from inside the guest OS as you would any disk.

![The Create volume dialog with a capacity type and its warning](/docs-img/create-volume.png)

A type labelled **HDD, not for databases** (for example *Capacity HDD (NFS)*) is bulk storage on a shared HDD NAS. It suits large data that is read and written in big chunks. It never holds a server's boot disk or a managed database, and you cannot snapshot a server into an image while such a volume is attached (detach it first, and protect the data with backups instead). The volume moves with its server and survives a host failure, but the NAS itself is a single point of failure. Your operator may price it differently from the other types.

Once it exists, a volume's actions menu lets you:

- **Extend** it. Disks can only grow; Proxmox can't shrink a disk.
- **Detach** it. The disk stays with the server as an unused disk, keeps its data, and is still billed.
- **Attach** it again, to the same server or to another server in your project. A volume on shared storage (Ceph RBD, NFS) can go to any server. A volume on local storage (local ZFS) only moves between servers on the same node. ProxCloud lists only the servers it can attach to and refuses the others with the reason.
- **Change type** (retype) it, which moves the disk to another storage type on its server's node. The disk keeps its data and the old copy is removed once the move succeeds. The action shows only when your operator publishes more than one storage type.
- **Delete** it once it is detached. An attached volume must be detached first.

A running server has to let go of a volume. While it is still booting, or when its operating system does not react, it does not, and ProxCloud answers "The server did not let go of the volume". Nothing has changed then. Wait until the server has booted and try again, or stop the server first. Unmount the volume inside the server before you detach it.

![The Volumes list with a boot disk and a data disk](/docs-img/volumes-list.png)

Deleting a server deletes its boot disk. By default, its data volumes are kept, detached and still billed. The **Also delete this server's volumes** checkbox starts unchecked every time you open the dialog. If a request to keep volumes is refused after it starts, ask your operator to check the server's high availability (HA) protection before trying again.

## Snapshots

To capture a server as an image, open its **Images** tab and create one: ProxCloud clones the whole server into a project image that you can launch new servers from. The server's **Snapshots** tab is something else: disk snapshots you can roll the server back to (see [Working with Servers](/docs/guides/servers)).

There are no snapshots of a single volume.
