### Fixed

- **A server whose host goes down right after it was made no longer turns into two.** The create used to end with "Create it
  again" while the finished server came back with its host as a second, billed server. Now it stays in
  `BUILD` until the host is back and takes the server it made. When the host stays down for an hour, the row asks the customer to look for the server in the list
  before creating it again. Other creates that end without knowing whether their server was made say the same.
- **A restart of the portal during the copy of an image no longer copies it a second time at once.** The create waits for the
  copy that is still running, removes it and then builds the server, so the storage does not hold both copies.
- A copy that was cut off by a crash of its host is named in the API log (`alert=pve_clone_left`) with what to do about it
  (`docs/cloud-integration.md`, "A clone that was cut off"), and the server is made under another number.
