### Fixed

- **The certificate tests no longer fail once in some thirty runs** (`internal/acme/acmetest`). Even at its lowest
  setting, the test authority went by an earlier proof of the same name in one order of a hundred. A renewal whose DNS
  write would be refused then got its certificate, and `TestARightToWriteThatWent` was red. The test authority now asks
  for a proof at every order. Only tests change: the portal wrote with no right it did not have, and a site that updates
  sees nothing.
