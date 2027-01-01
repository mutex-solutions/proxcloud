### Added

- A Function's saved source and its builds can record Buildpacks as the build method and hand it to the build worker. Such a function keeps the launcher of its image, so a command or args of its own stop the deployment. Nothing can select the method yet, and Dockerfile builds are unchanged.
