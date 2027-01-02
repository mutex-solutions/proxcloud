## 2026-12-31: Public addresses of an app in its create

`appTakeAddresses` (`internal/platform/project/cloud_app_addresses.go`) takes one address per public role in the
transaction of the create, under the lock that the attach of a single server uses, and writes the `FLOATING_IP` rows there.
It goes by the networks and the default quota in the provider's row, which it locks, and not by those of the request's
start. An allocation without a `FLOATING_IP` row of its own, because the last holder's row still has that id, undoes the create.
The owner is `app:<app id>/<role>`, which the orphan sweep skips. In phase `address` `appClaimAddress` changes the owner to the
VM's number in one conditional update, and the attach plugs the address it finds. A server that is ordered again gets the
same address. An allocation that meets a taken address no longer ends the transaction around it
(`PublicIPRepo.insertFree`), so the next free address is tried there too.
