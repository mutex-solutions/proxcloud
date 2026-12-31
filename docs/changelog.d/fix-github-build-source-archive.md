### Fixed

- A function build from GitHub no longer fails at its first step. The step that unpacks the source refused every archive GitHub sends, so each build ended with "build attempt failed". Repositories with symbolic links that stay inside the repository, or with unusual characters in file names, now build as well. The repair is in the `proxcloud-function-fetch` image.
