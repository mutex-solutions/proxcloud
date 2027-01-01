### Added

- Operators can [add a physical server as a Proxmox node](../metal-hosts.md) from **System > Physical servers > New nodes** or the [Metal operator API](../api.md#new-proxmox-servers). The portal checks the server against all registered clusters and rental stock. After you type the chassis serial and select the disk to erase, it checks again, installs Proxmox VE once and removes the BMC login.
- `make server-media` prepares one image for the site. `make servers` joins the installed server and adds it to the inventory. The node stays closed to placement until a temporary VM tests its network and the live cluster checks pass. The [installer timer](../install.md#add-a-portal-installed-proxmox-server) resumes interrupted work.

### Fixed

- The form for the engine login of a physical server keeps spaces at the beginning or end of the password. After a refused request it asks for the password again and no longer holds the one that was sent.

### Upgrade notes

- No action is required on existing sites. New nodes require a `hosts` section in the Metal site file, per-project EVPN and the updated install engine (`proxcloud-ironic` 0.1.2 or later with `networks.hosts`, or the corresponding Compose package). Before downgrading, open or cancel any server in progress, stop the timer and [restore the earlier site settings](../metal-hosts.md#before-you-go-back-to-an-older-version).
