### Fixed

- When the console gets no answer to the creation of a volume, network, bucket, file share, snapshot, image, security group, DNS zone, load balancer or sandbox, the same creation sent again no longer makes a second one. The same holds after a refusal that left something behind, such as a volume that the running server did not take.
- An order of a physical server that got no answer can be sent again when it took the last free machine or the last one of the project's limit. Two identical orders at the same moment both get the one server.
- The order of a physical server offers only the approved images for a class with GPUs, and the API says why it refuses another one. `GET /baremetal/offers` marks these images with `gpu`.
- Members who may only read no longer see buttons to order, switch or return a physical server.
- A Vault key that was rotated less than an hour ago now says so when you rotate it again, instead of reporting a conflict.
- While a location is switched off, the page of a Vault that waits for its review says so to its administrators.
- While a database provider is `DISABLED`, the autoscale maximum of a database can be lowered.
- **System > GitHub runners** lists the slots whose VM could not be proven, with a button to release them.
- When the cluster refuses the disk claim of the object store, the failed run names the HTTP status.
