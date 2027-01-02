### Changed

- Installing an app takes the public addresses of all its servers at once. If the public network or the quota has too few,
  the install is refused before a server is ordered. The addresses are billed from the install on, and the quota page
  shows them under the app's name until its servers are built. Apps remain off by default.
