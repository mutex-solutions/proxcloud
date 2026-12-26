## 2026-12-26: the cluster chart can give a node group GPUs

**What changed**
- The cluster chart 0.3.3 reads `machineGPUs` of a node group (`templates/node-groups.yaml`). The cards travel as the annotation
  `vm.proxcloud.io/hostpci: "<mapping>:<count>"` in the machine template, which Cluster API copies to every machine. The nodes get
  three labels and, when asked for, the taint `nvidia.com/gpu=present:NoSchedule`; the autoscaler's capacity annotations name the cards.
- A cluster with such a group gets NVIDIA's device plugin through CAAPH (`addons.nvidiaDevicePlugin`). With the taint its API servers run
  `ExtendedResourceToleration`, and MetalLB's speaker tolerates it.

**Why**
- Cluster API's Proxmox provider has no field for PCI devices. An annotation needs no change of its CRD, and the name of the machine
  template is hashed with it, so another number of cards replaces the machines of that group and of no other.
- Without a GPU group the chart renders what 0.3.2 rendered, but for its own version on the control plane's Deployment, so the
  portal's part can follow later.

**Diagrams updated:** none, as no container and no edge changes. `c2-containers.md`: the row of the chart `proxmox-kamaji-cluster`.

**Not verified:** with a Proxmox provider that attaches the cards, or on a machine with one.
