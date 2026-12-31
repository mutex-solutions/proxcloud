### Fixed

- Installer, split mode: `mgmt.ha: "on"` no longer fails at its last step when the installer host is not
  among the sources that the private gateway admits. The installer now opens connections to the public
  address only. The management HA guide also states the limits of running three portal copies.
