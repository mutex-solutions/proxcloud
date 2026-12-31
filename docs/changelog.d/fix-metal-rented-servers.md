### Fixed

- **The BMC login or address of a rented server can be changed.** `PUT /metal/machines/{id}/engine` and **Engine login** in the operator console now take them while a customer has the server and while its return is quarantined, and give them to the install engine at once. Before, a changed BMC password stopped the power requests of the customer and the return, and only writing the server off led out ([guide](docs/metal-delivery.md#when-the-bmc-login-or-address-of-a-rented-machine-changes)).
- **A suspended project no longer keeps an ISO installer running.** The server is switched off and disconnected, and the installation fails without a charge.
- A cancelled ISO installation waits until the install engine has stopped copying the file, instead of ending in quarantine after 5 minutes.
- The download of an ISO by URL for a physical server goes on when a gateway or browser ends the request, and an order is not returned after 24 hours while its ISO is downloaded.
- The operator console shows the step, and what it waits for, also for servers that are installed or returned, and which projects may install their own ISO. `GET /metal/projects` has the new field `iso`.
- The order form and the page of a physical server show its GPUs.
- The ISO guide no longer says that a server which switches itself off during the installation is switched on again.
