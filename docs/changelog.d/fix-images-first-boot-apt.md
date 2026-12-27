### Fixed

- **Daily apt updates wait for cloud-init on new Ubuntu and Debian OS images.** A missed update could run at first boot,
  take the apt lock and leave packages requested in user data uninstalled. Daily updates stay enabled. Existing templates
  and servers do not change.
