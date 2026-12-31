### Fixed

- A read-only personal API token can no longer read the finish URL of a physical server that is being
  installed from the customer's own ISO. The URL ends the installation without a login. The token now gets `401`.
- Removing a person from a project ends the GitHub connections they made for it, for function builds and for
  runners, also when they stay in the organization. Before, their repository could go on deploying into the
  project. Another project manager has to connect GitHub again.
- Requests sent at the same moment can no longer take a project over its Proxmox quota. Creating or extending
  a volume, resizing, restoring or rolling back a server, creating a network and importing an image now hold
  what they add until it is counted, as creating a server already did.
