### Fixed

- A size, count, time or limit with a fraction is now refused with `400` and the field's name, instead of being cut
  without a word: an order of a 1.5 GiB volume made 1 GiB, and an extension to 12.5 GiB made 12. The same holds for
  the root disk of a server, file shares, DNS record TTLs, sandbox timeouts and log lines, database log lines, backup
  retention and index policies, and a provider's default quota. A number sent as a string is refused too.
