### Fixed

- A power loss or a time limit in the middle of a package installation or update could leave an app failed, and **Try again** failed in the same way until the server repaired its package manager overnight. The installation scripts of all apps now repair it themselves and go on.
- After a failed app update, **Try again** or a change of the settings could skip the package upgrade of the mail gateway and then show the app as updated. The portal now repeats the update until it succeeds.
