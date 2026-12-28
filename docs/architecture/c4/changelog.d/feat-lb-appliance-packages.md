## 2026-12-29: the load balancer's packages are in the image

**What changed**
- Code level, `Service.PushHAProxy` and the pair's pushes ([c4-code.md](c4-code.md)): the `debian-13` and `ubuntu-2604` images carry the
  appliance's packages with their services switched off (`images/packer/scripts/lb-packages.sh`), so the ready check answers "ready" at the
  first boot and the install line does not run. The apply enables HAProxy besides starting it. An install that is started is logged with
  its reason. No component, container, flow or trust boundary changed: the same clone, the same guest agent calls, the same image setting.

**Why**
- Each appliance installed its packages from the distribution's mirror at first boot: minutes for every new load balancer, and none at
  all on a site whose appliances reach no mirror. The sandbox entry is cloned from the same image and had the same wait.

**Diagrams updated:** none (the row of `Service.PushHAProxy` in [c4-code.md](c4-code.md) changed).
