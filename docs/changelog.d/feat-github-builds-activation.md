### Added

- The function source form lists the branches of the chosen GitHub repository, starting on its default branch. When GitHub does not answer, the form says so, offers a retry and still takes a typed name. `GET /api/v1/project/{id}/github/branches` serves the list to project managers where builds are enabled.
- The Compose install passes the GitHub Builds settings to the API from four optional `.env` keys: `GITHUB_BUILDS_LINK_PROJECTS`, `GITHUB_BUILD_PROJECTS`, `GITHUB_BUILD_EXECUTOR` and `FUNCTION_BUILD_CANARIES`. Without them everything stays off. The guide now has one procedure to activate builds, for Compose and Helm.
