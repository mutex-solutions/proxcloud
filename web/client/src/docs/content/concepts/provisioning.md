# How Provisioning Works

ProxCloud is a self-service and billing layer that sits in front of a Proxmox VE cluster. When you create a server, volume, or network in the portal, ProxCloud provisions it on the real cluster underneath and then keeps its own view of that resource in step with reality. This page explains that machinery — useful when you're wondering why a status changed, or how the console stays current.

## Projects map onto the cluster

Each ProxCloud project is backed by its own resource pool on the Proxmox VE cluster. ProxCloud manages that pool using its own **service credentials** (a PVE API token) — you don't need Proxmox accounts of your own for the platform to work. When you act in the portal, ProxCloud translates the request into Proxmox VE API calls made with those credentials, so the resource is created in the pool that belongs to your project.

## Keeping the console in sync

The state you see on a resource — a server starting, a volume attaching — reflects the real cluster:

- **Periodic sync.** When the operator enables scheduled jobs, a background job polls the Proxmox VE API and reconciles ProxCloud's cached view against it. The scheduler is off on a fresh deployment until the operator turns it on.

During an outage or a permission problem the console may be stale. A resource the sync cannot read is kept, not removed, and the next successful sync brings the console back in step with the cluster. A change made directly in Proxmox appears after that sync.

## Activation and lifecycle

Provisioning is gated on an active account: because every resource meters into a bill, the platform won't provision billable resources until billing is activated (see [How Metering and Billing Work](/docs/concepts/billing-and-metering)). On a user's first sign-in ProxCloud creates their platform record and runs any sign-up or activation logic; from there the create, sync, and delete lifecycle applies to every resource type the platform mirrors.
