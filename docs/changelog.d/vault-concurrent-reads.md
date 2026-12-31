### Fixed

- Managed Vault serves reads of one project side by side, and overlapping reads no longer fail with `429` or `503` because another one is running. Sign-ins of applications, secret reads, lists, encryption and decryption share the site and project locks and one check of the site, which is repeated in the background and counts for at most 30 seconds. Its time no longer grows with every login ever made. A write, a login change, a snapshot or a recovery still excludes what it must, and a recovery case stops reads at once.
