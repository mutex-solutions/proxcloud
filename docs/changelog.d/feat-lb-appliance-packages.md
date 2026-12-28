### Upgrade notes

- **Load balancers are fast only after you publish the new image.** Upgrade the portal first. Then build or import the current
  `debian-13` image (or `ubuntu-2604`, if `lbImage` names it), run its smoke test and publish it on **every node** a load balancer can
  land on. Until then nothing changes: new appliances install their packages at first boot as before, and the API log says so for each
  one. Load balancers that exist are not rebuilt and not touched. [The steps](images/README.md#load-balancer-packages-debian-13-ubuntu-2604).
- **The new image also works under an older portal**, so a routine template update before the portal upgrade, and a portal rollback
  after it, are safe. A portal before v0.20.0 starts HAProxy on an appliance and does not enable it. The image therefore has a small unit
  of its own, `proxcloud-lb-haproxy.service`, that starts HAProxy at boot where the configuration is one a portal wrote: it looks
  in `/etc/haproxy/haproxy.cfg` for the line `  default-server inter 3s fall 2 rise 2`, which every portal since v0.4.0 writes into the
  defaults section and the package's own file does not have. The image's `min_portal` is unchanged.
- **Servers made from `debian-13` and `ubuntu-2604` now have `haproxy`, `socat`, `keepalived`, `nftables` and `ipvsadm` installed**, at
  most 0.1 GiB. HAProxy and keepalived are switched off and nothing listens. `proxcloud-lb-haproxy.service` is enabled and is skipped at
  every boot of such a server, because its configuration is not a portal's; that is no failed unit. A package scanner will list the
  packages.
- **A new load balancer VM no longer upgrades its packages at first boot.** The portal sets `ciupgrade=0` on an appliance before its
  first start, and the installer on a new sandbox entry (Proxmox's default is on). The distribution's own daily upgrades still run on
  the appliance afterwards. A customer's server keeps Proxmox's default. Appliances and a sandbox entry that exist are not written to.

### Added

- **A customer's first load balancer no longer waits for a package download.** The `debian-13` and `ubuntu-2604` images carry what a
  load balancer appliance runs, switched off (`images/packer/scripts/lb-packages.sh`). An appliance cloned from such an image is ready at
  its first boot: the portal finds the packages installed and loads its configuration at once, also on a site whose appliances reach no
  package mirror, where a load balancer could not be made before. The sandbox entry is cloned from the same image and gains the same.
  The first boot also runs no package upgrade any more (`ciupgrade=0` on the appliance), which on a prepared image was the last
  download left and could still hold the first configuration while HAProxy or keepalived was upgraded.
  In a test guest of both distributions the two first pushes took 6 seconds with no mirror; before, a new pair on a test site was whole
  after 7 to 10 minutes, and once after 25 behind a slow mirror. No pair has been timed on a site with the new image yet.
- **The portal says why an appliance is slow.** When an appliance's image does not carry the packages (an older template, `debian-12`,
  `ubuntu-2404`, an image of your own), the old install at first boot still runs. The API log then has one line for each install that is
  started, with the node, the VM and what to publish, and the load balancer's page shows the reason while it lasts.

### Changed

- The apply of a load balancer's configuration enables HAProxy as well as starting it (`haproxyReload` in
  `internal/cloud/pve/lb.go`), so an appliance has HAProxy up after a restart also where its image has the packages and not the unit
  above (an image of your own). The unit is asked first: an appliance whose HAProxy is enabled already, which is every one that exists,
  gets no call.
- On an appliance of an image without the packages, the install no longer waits for a first-boot upgrade of every other package. Not
  timed yet.
- The real-guest tests run the image's script in a guest of both distributions (`TestLBApplianceOfAPreparedImage`, shard `other-b`).
