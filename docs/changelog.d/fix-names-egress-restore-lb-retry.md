### Fixed

- **A restore keeps the outbound filter of a server as it is set now.** A backup holds the filter of its time. A server that was
  opened since came back closed, while the portal showed it as open, and one that was filtered since ran unfiltered until the
  next services sync. The restore now sets the filter before the server starts. If that fails, the server stays stopped and the
  answer says so. A server whose restore failed before it began is not started either when its security groups or its outbound
  filter could not be set again.
- **The audit log names the resource.** Events of networks, servers, volumes, security groups, clusters, databases, shares, DNS
  zones, images and load balancers showed only an internal id. They now show the name, so a search by name finds them. Events
  from before the upgrade keep the id.
- The search of the console finds databases and bare metal servers by name.
- **One failed call to Proxmox no longer sets a load balancer to `ERROR`.** A change that did not arrive is held and sent again
  after about 20 seconds, as for an appliance that is busy. Until now it waited for the next services sync. A missing privilege
  is still an `ERROR`.
- **The permission `organization:update` works in a custom role.** Its holder could open the organization settings, and saving
  them answered that only an owner or admin may do that.
- `UPDATE_OBJECT` keeps the object's `Content-Type`, `Cache-Control`, `Content-Disposition`, `Content-Encoding` and
  `Content-Language`. Until now a change of the metadata dropped them, and a browser downloaded a page instead of showing it.

### Upgrade notes

- **A server whose outbound filter was switched off after a backup, and that was then restored from that backup, can still be
  cut off from the internet.** Its **Security** tab shows the filter as off. The upgrade does not repair such a server. Send
  the server action `SET_EGRESS_POLICY` with `egressPolicy: allow` once, or switch **Filter outbound traffic** on and off again.
