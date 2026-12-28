### Upgrade notes

- **Load balancers are fast only after you publish the new image.** Upgrade the portal first. Then build or import the current
  `debian-13` image (or `ubuntu-2604`, if `lbImage` names it), run its smoke test and publish it on **every node** a load balancer can
  land on. Until then nothing changes: new appliances install their packages at first boot as before, and the API log says so for each
  one. Load balancers that exist are not rebuilt and not touched. [The steps](images/README.md#load-balancer-packages-debian-13-ubuntu-2604).
- **Do not publish the new image under an older portal.** A portal before v0.20.0 starts HAProxy on an appliance of this image but does
  not enable it, so after a restart of that appliance HAProxy stays down until the next services sync. A pair keeps serving from its
  other appliance meanwhile; a single appliance does not.
- **Servers made from `debian-13` and `ubuntu-2604` now have `haproxy`, `socat`, `keepalived`, `nftables` and `ipvsadm` installed**, at
  most 0.1 GiB. HAProxy and keepalived are switched off and nothing listens. A package scanner will list them.

### Added

- **A customer's first load balancer no longer waits for a package download.** The `debian-13` and `ubuntu-2604` images carry what a
  load balancer appliance runs, switched off (`images/packer/scripts/lb-packages.sh`). An appliance cloned from such an image is ready at
  its first boot: the portal finds the packages installed and loads its configuration at once, also on a site whose appliances reach no
  package mirror, where a load balancer could not be made before. The sandbox entry is cloned from the same image and gains the same.
  In a test guest of both distributions the two first pushes took 6 seconds with no mirror; before, a new pair on a test site was whole
  after 7 to 10 minutes, and once after 25 behind a slow mirror. No pair has been timed on a site with the new image yet.
- **The portal says why an appliance is slow.** When an appliance's image does not carry the packages (an older template, `debian-12`,
  `ubuntu-2404`, an image of your own), the old install at first boot still runs. The API log then has one line for each install that is
  started, with the node, the VM and what to publish, and the load balancer's page shows the reason while it lasts.

### Changed

- The apply of a load balancer's configuration enables HAProxy as well as starting it (`haproxyReload` in
  `internal/cloud/pve/lb.go`), so an appliance of the new image has HAProxy up after a restart. The unit is asked first: an appliance
  whose HAProxy is enabled already, which is every one that exists, gets no call.
- The real-guest tests run the image's script in a guest of both distributions (`TestLBApplianceOfAPreparedImage`, shard `other-b`).
