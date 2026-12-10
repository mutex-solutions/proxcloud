## 2026-12-04: the VM template pipeline can install an OS from its release ISO (#676, Omarchy, no new element)

**What changed:** no container or relation. The container "VM template pipeline" (`images/build.py`) gained a
second way to make the template VM, selected by one key of a catalog entry (`"iso": True`):

- Clone mode, as before: vendor cloud image, base template, `images/packer/template.pkr.hcl` (`proxmox-clone`).
- ISO mode, new: Proxmox downloads the pinned release ISO to a store with `iso` content,
  `images/packer/iso/omarchy.pkr.hcl` (`proxmox-iso`, the same pinned plugin) creates the VM, the ISO installs
  itself from a `cidata` drive that Packer makes for the build, and `images/packer/scripts/base-omarchy.sh` adds
  the guest agent and cloud-init. `build.py` makes the login of the build (an SSH key and a random password) and
  deletes the installer ISO after the template is published. The same `cidata` drive also seeds the live ISO's
  own cloud-init, which gives the installed system a static address for the build (no DHCP needed).
- Shared by both, unchanged: pool `pc-templates`, the removal of the build identity, the smoke test, the removal
  of the build NIC, the tags, the prune, the manifest, `.github/workflows/vm-templates.yml` (one more choice,
  `omarchy`, by name only).
- `internal/cloud/pve/write.go`: `DefaultUserOf("omarchy")` is `omarchy`.

**Why:** Omarchy has no cloud image and no server edition; its supported install is the ISO. Like the clone
mode, the ISO mode needs only the static build address, gateway and nameserver. Nothing was built: the first
build is owed (`docs/template-os-baseline.md`).

**Diagrams updated:** none; the description of the VM template pipeline in the C2 container table names both
modes.
