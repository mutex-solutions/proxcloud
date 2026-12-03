# Launch Your First Server

This walkthrough takes you from an empty account to a running virtual machine. It assumes you've already [activated billing](/docs/getting-started/account-setup) — without an active profile the create buttons stay disabled.

## Step 1 — Have a project to work in

You're always inside a project, and your first sign-in gave you a default one, so you can start there. Open the project switcher at the top of the sidebar and either create a new project or select an existing one (you can also manage projects under **Organization → Projects**). Give a new project a name that tells you what it holds — `demo`, `staging`, a client name — and it becomes your active context, scoping the sidebar to it.

Projects also anchor teamwork and billing: members are added per project, and costs roll up per project. To pull colleagues in, see [Teammates and Invitations](/docs/guides/team-members).

## Step 2 — Line up what the server needs

A server is assembled from a few smaller pieces. You can create them as you go through the launch form, but it helps to know what they are:

- **Image** — the operating system the machine boots from: a template published by your operator, or one you saved from your own server. Browse **Compute → Images** to see what's available.
- **Flavor** — the compute size (vCPUs, RAM, optional GPU) and a default root-disk size. The flavor also decides which storage the root disk lands on. You pick this in the launch form.
- **Storage** — the root-disk size. It can't be smaller than the image requires.
- **Network** — one of your project's private networks. A server can only be launched onto a network your project owns, so if the project has none yet, create one under **Network → Networks** first.
- **Key pair** — the SSH key you'll log in with. Under **Compute → Key pairs**, upload a public key you already have or let the portal generate one and download the private half. You can't retrieve a generated private key later, so save it immediately.
- **Security group** — the firewall around the server. A default group usually exists; open **Network → Security groups** to allow the ports you need (for example SSH on 22).

## Step 3 — Launch the server

Go to **Compute → Servers** and click **Create server**. The launch form is a single page with numbered sections — work down it top to bottom:

1. Pick a **location** (region). ProxCloud chooses the Proxmox node for you.
2. Choose the **image** to boot and a **flavor** for its compute size.
3. Under **Storage**, set the root-disk size. Extra data disks are added after launch from **Storage → Volumes** (see [Block Volumes](/docs/guides/volumes)).
4. Attach it to one of your **networks**, and under **Access** select a **key pair** for SSH login.
5. Still under **Access**, tick a **security group** that opens the ports you'll use. Every project has a default group.
6. Give it a **name** and click **Create server**. ProxCloud clones the image into a new VM in your project, turns on its firewall before the first boot, and starts it. It moves through **BUILD** and settles on **ACTIVE** once it's up. (For what's happening behind that, see [How Provisioning Works](/docs/concepts/provisioning).)

   The console takes you to **Servers** as soon as the create is accepted; building the server can take a minute or more, and the list refreshes by itself until it is ready. If the page shows an error instead (a slow connection or a proxy that gave up), click **Create server** again without changing the form: you get the server that is already being built, not a second one. If a build fails, the server shows **ERROR** and its page says why: delete it and create it again.

![The Create server page with an image and a flavor selected](/docs-img/create-server.png)

*Illustration: current console UI with synthetic demo data; no live cloud operation was performed.*

The new server appears in the list right away, first in a **build** state:

![The Servers list with a running server and its addresses](/docs-img/servers-list.png)

*Illustration: current console UI with synthetic demo data; no live cloud operation was performed.*

## Step 4 — Reach it from the internet

A new server can already reach the internet: its private network gives it outbound access through SNAT. To reach it *from* the internet, it needs a **public NIC** — a second network interface on one of the public networks your operator has enabled for your project, carrying one public address. The address is pinned to the server by its firewall, so it can't be used by anything else.

Open the server's **Network** tab and, in the **Public IP** card, pick a public network and click **Attach public IP**; **Detach** returns the address to the pool. The NIC plugs in at once, but the guest configures it at its next boot, so **reboot the server** after attaching or detaching. While a server has a public NIC, its outbound traffic leaves through the public address. The card shows only when your operator has given the project a public network.

The same is available through the API: the server action `ATTACH_PUBLIC_NETWORK` (`POST /api/v1/project/{id}/cloud/{serverId}/action`, data `networkId` = one of the networks listed by `GET /api/v1/project/{id}/public-networks`) and `DETACH_PUBLIC_NETWORK`.

### If your site has no public network

Not every site offers one. The create form and the server's **Overview** tab ("How to reach this server") say what yours offers. Without a public network nothing outside your project's networks can open SSH to the server, whether you chose a key pair or a password. You still get in two ways:

- **From your browser.** Open **More actions → Set password**, set a password for the image's default user, then open **More actions → Console (VNC)**, the **Serial** tab, and press **Enter** for the login prompt. A key pair cannot be used there.
- **From another server on the same network**, with `ssh <user>@<private address>` and your key.

A public address needs a public network, which your operator adds to the site and allows for your project.

Once the server has a public address:

1. Make sure one of its security groups allows SSH (port 22) from your address.
2. SSH in with the private key from your key pair — for example `ssh -i mykey.pem <user>@<public-ip>`. The default login user depends on the image you chose.

## Step 5 — Operate and tidy up

From the server's page you can run power actions — **Start**, **Stop**, **Reboot** — and, from **More actions**, delete it. Deleting destroys the VM and its boot disk, so it stops accruing charges, and returns any public address to the pool. Data volumes are kept, detached and still billed, unless you tick **Also delete this server's volumes**; the server's backups are deleted with it.

![A server detail page with its power actions and addresses](/docs-img/server-detail.png)

*Illustration: current console UI with synthetic demo data; no live cloud operation was performed.*

Deleting asks you to confirm, since it can't be undone:

You can drive these same actions from an AI assistant instead of the console — see [AI Agent Access](/docs/guides/ai-agents).

That's the full loop: project, building blocks, launch, connect, operate. The [task guides](/docs/guides/servers) go deeper on each resource type.
