### Fixed

- **The certificate tests no longer fail about once in 37 runs** (`internal/acme/acmetest`). Even at its lowest
  setting, the test authority went by an earlier proof of the same name in one order of a hundred. A renewal whose DNS
  write would be refused then got its certificate, and `TestARightToWriteThatWent` was red. The test authority now asks
  for a proof at every order. Only tests change. The portal never wrote without the right to, and nothing changes for a site that updates.
