### Fixed

- A server create that was accepted no longer fails because its VM, the image, a storage, a firewall file or a node is busy
  for a moment. The build waits and goes on with the same VM for the time a create has (15 minutes). When that time ends,
  the unfinished VM, its address and its start-up data are removed, and the server's error says to create it again. A
  server whose start stays refused for 3 minutes is kept, stopped, and its page says that it could not be started until
  the next power action.
- A rebuild and the creation of an image or a load balancer wait in the same way.
- A start that Proxmox answers with "got no worker upid - start worker failed" is sent again after a create, rebuild,
  restore, rollback or resize, once a look at the server shows that it is still off.
- A volume create asks again when the server or the storage is locked. If the lock stays, the answer is 409 "try again" and
  not 502, nothing was made, and the same `Idempotency-Key` can be used again. If the disk was made all the same, the
  answer says that it is now a detached volume of the server, and no second one is made.
