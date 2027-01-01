### Fixed

- A Proxmox provider's stored token is sent only to the addresses it was entered for, as the credentials of Prometheus,
  PowerDNS and TrueNAS already were. Adding or changing an API URL, and testing a connection at a new one, needs the token
  secret again; the admin console asks for it. The same holds for the registry accounts of a sandbox provider when its
  template registry moves to another host. The installer tests its own platform token at each new address and saves it with
  them. If you replaced that token in the console, change the addresses there.
- The token for block volumes of tenant clusters follows the same rule. When a Proxmox provider gets a new address, the admin
  console and the installer replace it. API clients send `secret.csiGatewaySecret`, or clear `config.csiGatewayTokenId`
  and turn block volumes on again.
- Calls to Proxmox no longer follow redirects. An API URL that answers with one has to be replaced by the address it leads to.
- Answers that hold a new or stored secret are no longer kept by caches: a new personal access token, a new Admin API key,
  S3 keys, the password of a share or a database, and a kubeconfig.
- The custom info of an account has limits: 50 entries, 100 bytes for a key and 1000 for a value. Entries stored before stay,
  and can be changed within the limits and removed.
- A project that prepares many sandbox images replaces its own oldest image, not the image of another project.
- A sandbox snapshot whose archive is larger than 20 GiB is refused while it is stored, as one that unpacks to more already was.
  The layer of a snapshot that failed no longer stays in the build bucket. If the bucket does not delete a layer, it is tried
  again every minute, and the layer counts as one of the project's build slots for the next snapshot until it is gone.
- A snapshot cannot be deleted while it is still being taken (`409`). Before, such a delete made the request that takes it fail.
- A console link made before the addresses of its Proxmox provider changed no longer opens if its address was removed. Open
  the console again.
- Console and download links stay closed to project tokens in every form of the action call.
- An upload of a build context waits up to 30 seconds for its turn also when the database's lock sessions are all in use. It
  failed after one second before.
- Changing the subnets of a network that was deleted in the meantime answers `404`, not `502`.
- An action on a server whose VM the Proxmox token cannot see answers `409` with the reason, and one while Proxmox does not
  answer says so. Both answered that the server does not exist.
- GitHub runners: if you drafted a site record for more than one node on a release candidate of v0.20.0, draft and approve it
  again on v0.20.0.
