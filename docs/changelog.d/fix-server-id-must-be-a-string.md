### Upgrade notes

- **A `serverId` that is not a JSON string is refused with `400`, where a volume attach and a volume create answered
  `200`** (#781, refs #778, `internal/platform/project/cloud_writes_pve.go`). This is for the volume action `ATTACH`, a
  create of type `VOLUME` and a create of type `IMAGE` from a server, on a Proxmox provider. The message is `serverId
  must be a string`. A client that sends a server's VM number as a JSON number (`113`) has to send it as a string
  (`"113"`), or send the id of the server's row. A client that sends `"serverId": null` to name no server has to leave
  the field out: `null` is refused too. A request without the field, and one with an empty string, are answered as
  before. The customer console sends a string or leaves the field out, and the operator console sends none of the three
  requests. The MCP tools `attach_volume` and `create_volume` pass `data` on as their caller wrote it: their
  descriptions say that `serverId` is a string, and a caller that writes a number or `null` there gets the `400`. No
  stored data changes, and nothing is to be done at the upgrade.

### Fixed

- **Volumes: a `serverId` sent as a JSON number is refused, not read as no server** (#781, refs #778,
  `internal/platform/project/cloud_writes_pve.go`). A server's `externalId` is a number written as a string, and
  `LIST_ATTACH_TARGETS` answers it that way. Three requests read the `serverId` of their body with a helper that answers
  the empty string for any value that is not a string, so such a value meant "no server named", and the request went on
  with another target than the one written. A volume `ATTACH` answered `200` and put the volume back on the server it
  had been detached from, not on the server named. A volume create answered `200` and made a standalone volume. An image
  create from a server answered `400` `name and serverId are required` for a field that was sent. Each now answers the
  `400` of the upgrade note before the server is looked up and before anything is written, an attach also for a volume
  that is moving: nothing is attached, created or moved ([cloud-integration.md](docs/cloud-integration.md)). The same
  code is in v0.13.0, v0.14.0 and v0.14.1. The helper is unchanged for the other fields it reads; whether one of them
  has the same weakness was not looked at. Checked through the router with a fake Proxmox API against PostgreSQL
  (`TestServerIDMustBeAString`, `test/integration/server_id_type_test.go`) with a number, a boolean, an array, an object
  and `null` in each of the three requests. After each refused attach and volume create the volume's row, the count of
  volume rows and the writes to Proxmox are compared; after each refused image create, the count of images and the
  writes. A moving volume's refused attach also leaves its move mark. These cases fail on the previous `main`. The same
  test holds the requests that keep their answer: an attach with no `data`, with no `serverId` and with an empty one, an
  image create with no `serverId` and with an empty one, and each of the three with the server named by its row's id and
  by its VM number as a string. `TestClientComputeTools` holds that the two MCP tools pass a number and `null` on. A
  standalone volume's create has no test through the router. Not verified on a lab.
