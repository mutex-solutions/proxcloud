### Fixed

- A refused image no longer stops other pulls or cleanup on the same registry mirror. The worker checks the login separately before pausing the mirror. Cached images remain available. After the upgrade, save a mirror again if it still says that its login was refused.
