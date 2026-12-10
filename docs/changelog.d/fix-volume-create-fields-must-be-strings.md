### Upgrade notes

- **A volume create whose `type`, `name` or `availabilityZone` is not a JSON string is refused with `400`, where it
  answered `200`** (#818, refs #800, `internal/platform/project/cloud_writes_pve.go`). This is for a create of type
  `VOLUME` on a Proxmox provider. The message names the field: `type must be a string`, `name must be a string` or
  `availabilityZone must be a string`. A client that sends a number, a boolean, an array or an object there has to send
  a string, and one that sends `null` to leave a field out has to leave it out: `null` is refused too. An
  `availabilityZone` that is not a string is refused also when the request names a `serverId`, where the field is not
  used. A request without the field, and one with an empty string, are answered as before. The customer console sends
  strings or leaves the fields out, and the operator console does not send this request. The MCP tool `create_volume`
  passes `data` on as its caller wrote it: its description says the three are strings. No stored data changes, and
  nothing is to be done at the upgrade.

### Fixed

- **Volumes: a `type`, `name` or `availabilityZone` that is not a string is refused, not read as not sent** (#818, refs
  #800, `internal/platform/project/cloud_writes_pve.go`). A volume create read the three with a helper that answers the
  empty string for any value that is not a string. So `"type": 7` made a volume of the default volume type, which can
  have another price, `"name": 12345` one under a derived name, and `"availabilityZone": 7` one on a node the scheduler
  picked, each with `200`, while a string that names nothing was refused. Each now answers the `400` of the upgrade
  note. The size is still read first, and a `serverId` that is not a string still gets its own `400` (#781) ahead of the
  three. The three are judged before the server, the quota and the volume type are looked up and before Proxmox is
  asked: nothing is created ([cloud-integration.md](docs/cloud-integration.md)). The same reads are in v0.13.0 and in
  every v0.14 release up to v0.14.2. The three and `serverId` are read by one helper now. Nothing else is changed: the
  size of this request is read as it was, and the fields that other requests read with the old helper still take a value
  that is not a string as not sent. Checked through the router with a fake Proxmox API against PostgreSQL
  (`TestVolumeCreateFieldsMustBeStrings`, `test/integration/volume_create_types_test.go`) with a number, a boolean, an
  array, an object and `null` in each of the three fields: after each refused create the count of volume rows and the
  writes to Proxmox are compared. These cases fail on the previous `main`. The same test holds the requests that keep
  their answer: a standalone volume's create with none of the three, with each as an empty string, with each as a string
  that names something and with a volume type that is not the default, one on a server with the three, `400` `Unknown
  volume type` for a type the provider does not have, `409` for an `availabilityZone` that is no node, the size's `400`
  for a body with no size and a `type` that is a number, and the `serverId` message for a body where all four are
  numbers. `TestPVEVolumeName` holds the name's refusal without a database. `TestServerIDMustBeAString` passes
  unchanged. Not verified on a lab.
