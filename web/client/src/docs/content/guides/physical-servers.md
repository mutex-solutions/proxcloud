# Physical servers

A physical server is a whole machine that only your project uses. Order it under **Compute → Physical servers**. The entry shows when your operator offers physical servers at your location and has approved your project. If it is missing, ask your operator.

## Before you order

- **A network.** The server joins one network of your project and gets a fixed private address there. The form lists the networks that can take it. A network with DHCP cannot.
- **An SSH key.** It is the only way to log in. Choose one of your [key pairs](/docs/guides/servers) or paste a public key. Keep the private key safe: there is no console, no password and no rescue system.

## Order a server

1. Choose **Order server**. The page shows how many servers your project rents and how many it may rent.
2. Choose a **class**. Each one shows its size, its GPUs if it has any, and its price a month, before tax. A class that says **none free now** cannot be ordered until a machine is free.
3. Choose the **image** (a class with GPUs offers only the images that are approved for GPUs), the **network** and the **SSH key**, and enter a **host name**.
4. Choose **Order server**. If the answer does not arrive, choose it again without changing the form: the same order never takes a second machine.

Ordering, switching and returning a server needs the right to manage the cloud resources of the project. Without it you can only look.

The page of the server then shows the installation: checking the server, writing the image, connecting it to your network and starting it. You can close the page. The server is **Delivered** when it has started from its disk and its network works. The charge starts at that moment.

If the installation fails, the page says so and nothing is charged. Return the server, then order again.

## Log in

The address is private. Connect from another server on the same network, with the user name that the image sets up, for example `ssh ubuntu@10.0.0.40`.

## Power

- **Switch off** and **Reboot** ask the system to shut down. If it still runs after a minute, the power is cut.
- **Switch on** starts a server that is off.
- **Power** shows what the server last reported. **Not known** means that it could not be asked just now. It does not mean that the server is off.

**A server that is switched off is still charged.** To end the charge, return it.

While your project is suspended, its physical servers have no network and are shut down. They stay yours, and only **Switch off** and **Return server** work. When the project is active again, they are connected and started again, except those that you had switched off.

## Return a server

**Returning a server erases all its disks. This cannot be undone, and there is no copy to restore from.** Save what you need first.

1. Open the server and choose **Return server**.
2. Type its name and choose **Erase and return**.

The charge ends when you confirm. The page then shows the server being disconnected and its disks being erased. Until that is done it counts toward the number of servers that your project may rent. While a server is still being installed, returning it cancels the installation.

## What is not there

A physical server has no console, rescue mode, resize, snapshots or backups here. Set up backups in its system.

Your project's **default** security group filters its traffic, and no other group can be put on it. In a rule for another server, name the physical server by its address: a rule that names a group as its source does not include it.
