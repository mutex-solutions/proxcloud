### Fixed

- **Compose: a `dev-<sha>` build is called a development build, not a build of main** (#758,
  `deploy/compose/proxcloud-up.sh`, `deploy/compose/README.md`; text only). CI also publishes `dev-<sha>` images from
  release branches, and the script cannot tell the branch from the tag. The warning now reads "a development build,
  not a release"; what the script accepts or refuses is unchanged.
