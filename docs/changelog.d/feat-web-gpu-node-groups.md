### Upgrade notes

- **A site that updates and does nothing** has the same images, clusters and servers. The consoles look different in four places: **Create
  server** no longer lists a flavor whose GPU model has no cards for servers, and the form of node groups none whose GPUs nodes cannot get:
  the API refused both before. The GPU quota in the console also counts what node groups hold. The provider's **GPU** tab has the
  GeForce switch, which is off.
- **Begin the alias of an NVIDIA model with `nvidia-`** in `gpus`. By that name the console knows whose GPU it is; node groups are only
  possible for such a model.

### Added

- **Node groups with GPUs in the customer console** (`web/client/src/pages/platform/KubernetesPage.tsx`). The create form and **Edit node groups** offer
  the flavors with a GPU that nodes can get, and block one by the free cards for nodes, not by those for servers. There is no node image to
  pick. The form says what each node gets, that the cards for the maximum are held from the start, and that such a group keeps its flavor. The cluster page
  shows the GPUs per node. The dialogs of an upgrade and of a platform update say that nodes with GPUs are replaced the old one first.
- **The add-on NVIDIA device plugin** (`nvidiaDevicePlugin`), on by default, for clusters with such a group. A customer turns it off to run
  NVIDIA's GPU Operator. The API refused the name before.
- **Images with the NVIDIA driver in Create server** (`CreateServerPage.tsx`). A flavor with an NVIDIA GPU puts `ubuntu-2604-nvidia` and `ubuntu-2404-nvidia` first and
  picks the newest one the site offers while the customer has picked none. A plain image is marked with a button to switch. The form and the
  rebuild dialog link NVIDIA's licence. A model that the API refused these images for shows the reason and offers them no more.
- **GPUs for Kubernetes nodes on the provider's GPU tab** of the admin console: per Proxmox node how many cards are in use and by whom, how many are
  free, and what is wrong ([docs](web/admin/src/docs/content/platform-admin/cloud/connect-a-cloud.md#cards-for-kubernetes-nodes)).
- **Offer the images for GeForce cards too**, a switch on the same tab for `config.nvidiaDriver.geforce`, with what NVIDIA's licence says about it. It is one
  switch for servers and for node groups, and the dialog **Add NVIDIA driver** has it too.
  Its own call, `PUT /api/v1/admin/service/{id}/nvidia-driver`, changes that key alone, so the switch and a save of the GPU mappings at the same
  time both stay ([docs](docs/api.md#provider-region--apiv1adminservice)).
- **Quota & usage** shows the GPUs that node groups hold as reserved, and the free cards for Kubernetes nodes. A project's **Quota** tab in the admin
  console counts them too, and its free GPUs and the usage bars of the dashboard have the cards for Kubernetes nodes.

### Fixed

- **The form of node groups asks the right Proxmox** in a project with several: flavors, quota and free GPUs are those of the one that gets the
  nodes of the chosen location, or the one that a running cluster has its nodes on. They were those of the project's first one.
- **Manage add-ons** sends only what was changed in the dialog. It sent every add-on as the page had read it, and took back what somebody else
  had changed meanwhile.
- The dialogs of an upgrade and of a platform update say what happens to data: persistent volumes are kept, and what is on the own disk of a
  replaced node is lost. The second one said that data is untouched.
- A long flavor name with its size no longer makes the dialog of node groups scroll sideways.
