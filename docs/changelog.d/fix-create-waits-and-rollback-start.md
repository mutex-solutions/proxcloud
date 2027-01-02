### Fixed

- A server create no longer waits for start-up data of another server whose writer has died, or for more than 3 minutes for a node that does not answer. Such creates could hold all workers for up to 15 minutes, and new servers, load balancers and app servers of every location waited behind them. The create now fails and can be ordered again.
- Starting, rebooting or rebuilding a server after an interrupted rollback could bring it up with the network of the snapshot, so that it could not be reached. The portal now sets the current network cards and addresses back first. If that is not possible yet, the answer is 409 and the server is not started. After a stop, the next sync sets the network back and leaves the server off.
