# GitHub Runner Sites

Projects can run GitHub Actions jobs in short-lived VMs of a Proxmox provider. Everything is off until you admit the provider. Open **System > GitHub runners**. The top of the page names the next step.

You need **View external services** and **View cloud resources** to see the page, and the matching manage permissions to prepare or check a site.

## Register the App

Choose **Register the App**. Runners need a GitHub App of their own with one permission: organization **Self-hosted runners: write**. The client secret and private key are stored encrypted and never shown again. The App does not read images. The runner image comes in under **Template updates**.

## Prepare the network

1. Choose the provider and enter all nodes that will run runner VMs.
2. Enter a free private network and a gateway in it.
3. Choose **Prepare the network** and confirm. Proxmox reloads the network configuration of the whole cluster. You can repeat this step.

## Check the site

Fill in what you know and choose **Check and draft the record**. The check changes nothing. It lists what is missing in the order in which to fix it: the provider, the network, the image, the settings, then the cases.

- **Networks a job must not reach**: your own public ranges, such as node addresses and customer networks. Private ranges are always closed.
- **Results of the cases**: what you measured on this site. A measured case is valid for at most 90 days. **On trial** is for a case that you have not measured yet, for at most 14 days. Run only your own test workflows until all cases are measured.

## Admit the site

When every check passes, the page shows a **commitment** and a **site file**. Nothing is admitted yet:

1. Let someone other than the person who measured compare the record with the results.
2. Save the site file on every API replica and add the commitment to your approvals file.
3. Switch the runner controller on and restart the API. The provider then shows as **Admitted** or **On trial**.

If you change a value, the old answer disappears and you need a new draft with a new commitment. Draft again before a trial or a case ends, after an upgrade of Proxmox, after you save the provider's connection, and after a new image. The files and settings are described in `docs/github-runners.md` of the repository.

## Watch the pools

The **Pools** table lists the pools of all projects.

- **Failed boots** counts VMs in a row that did not come online in five minutes. From three on, new VMs are delayed. Check the image, the network and the free space on the nodes.
- **State** also shows why a pool was drained: for example its runner group was opened to public repositories, or the App was removed. A project manager fixes the cause and requests resume.

Pools work only with runner groups that are closed to public repositories. Project managers create pools in the client console under **Platform > GitHub runners**.
