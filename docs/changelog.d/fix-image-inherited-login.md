### Fixed

- A server created from an image of your own no longer gets back the password and SSH keys that the source server was first created with. The image kept them in its Proxmox settings, so a copy created with only a key pair also took the old password, even one that had been changed since. New images do not keep them, and servers created from images that exist already no longer get them. Nothing has to be done for these images. A server that was created from such an image before the upgrade keeps the old login: change its password and check its `authorized_keys`.
- The console and the servers guide now say what an image made from a server copies: accounts, passwords, SSH keys and the machine ID. The guide has the command that gives a new server its own machine ID.
