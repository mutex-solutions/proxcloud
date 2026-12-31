### Fixed

- Detaching a volume from a server that was still booting could block every volume action and server delete of the
  project until that server was stopped. The change is now taken back, and the answer says to wait until the server has
  booted, or to stop it first. The same holds for attaching or creating a volume on a running server. A project that is
  blocked already gets free with the next sync.
- Detaching a public network from a server that did not let go of the network card left the server without that network
  and the project's inventory on hold. The server now keeps the card, its address and its filter, and the request can be
  repeated.
