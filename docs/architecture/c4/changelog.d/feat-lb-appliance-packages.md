## 2026-12-29: the load balancer's packages are in the image

**What changed**
- Code level, `Service.PushHAProxy` and the pair's pushes ([c4-code.md](c4-code.md)): the `debian-13` and `ubuntu-2604` images carry the
  appliance's packages with their services switched off (`images/packer/scripts/lb-packages.sh`), so the ready check answers "ready" at the
  first boot and the install line does not run. The apply enables HAProxy besides starting it. An install that is started is logged with
  its reason. No component, container, flow or trust boundary changed: the same clone, the same guest agent calls, the same image setting.
- Code level, `Service.CreateServer`: a load balancer's appliance is configured with `ciupgrade=0` before its first start, and the
  installer's stage 56 does the same for a new sandbox entry.
- The image has a unit of its own, `proxcloud-lb-haproxy.service`, that starts HAProxy at boot where `/etc/haproxy/haproxy.cfg` is a
  configuration a portal wrote: it has the `default-server` line that the renderer's defaults end in (`haproxyTimeouts`).

**Why**
- Each appliance installed its packages from the distribution's mirror at first boot: minutes for every new load balancer, and none at
  all on a site whose appliances reach no mirror. The sandbox entry is cloned from the same image and had the same wait.
- Proxmox's cloud-init upgrades every package at a VM's first boot unless told not to, so an appliance of the new image still fetched
  from the mirror, and an upgrade of HAProxy held its first configuration.
- A portal before v0.20.0 starts HAProxy and does not enable it. Such a portal can import the new image in a routine template update;
  without the unit its appliances would have no HAProxy after a restart.

**Diagrams updated:** none (the row of `Service.PushHAProxy` in [c4-code.md](c4-code.md) changed).
