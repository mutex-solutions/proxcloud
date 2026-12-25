### Fixed

- **`make install` and `make upgrade` of the installer work again on a site that never had RabbitMQ.** After the first install,
  stage 40 stopped every later run and asked for a decision about a broker that the site does not have. Now a site that began
  without one is not asked. A site that answered `cutover` to get past the stop keeps that answer in its inventory
  ([install.md](docs/install.md#stages)).
