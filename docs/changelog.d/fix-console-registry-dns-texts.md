### Changed

- **The finished card of managed services lists the container registry's provider and who gets it**, also when a run could not apply
  the choice of the settings to it. A project that was opened before the registry came is attached only by **All projects** or by
  hand: its menu had the entry, the page said that the registry is not available, and nothing told the operator why. The provider's
  page shows the registry's name and the quota of a project, and **Managed services shown to tenants** can hide the registry.
  Nothing is attached or hidden by the update.
- **Cloud resources in the operator console shows what a project has in the container registry**, by its name and size, and functions by
  their name and status. The filter also knows Kubernetes clusters, sandboxes, their snapshots, functions and the registry.

### Fixed

- **The registry's page no longer says 0 before anybody has counted.** It says *Not measured yet*. That stays so while the site's job
  scheduler is off, and the note about the scheduler now names the registry: nothing is measured, and a failed delete of an image is
  not tried again. The message after such a delete says so too ([docs/api.md](docs/api.md)).
- **A DNS token can be replaced on the page Certificates on every site.** Where the portal gets no certificates the page said that
  nothing uses the tokens, and had no button. A token can also open a domain at Cloudflare under **DNS**.
- **The record editor of a DNS zone says which values the portal needs**, in the list, before a delete, and after a save or a delete
  that left some of them. Its two dialogs said that everything is replaced or deleted. A late answer to a save no longer clears what
  was typed since.
- **The finished card of managed services says what is so now.** It said that new projects get a provider that is disabled, and after a change
  from **All projects** to **None** that no project was attached. It shows a provider by its present name. The choice under
  **Tenants** names what it goes for, and says that a project gets the providers when it is first opened.
- **A first install with the container registry names one order for the Cloudflare token**: save with the registry off, store the
  token, then switch it on and save again. The page had two sentences that contradicted each other.
- **The check against upstream tries a scan three times** (`.github/scripts/bom_upstream.py`) when it ends without a report. One image
  download that broke off turned it red.
