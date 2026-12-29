### Added

- **Manage PostgreSQL extensions in the console or API.** Choose a logical database under **Extensions** to see what its image provides, then enable an extension such as `vector` or `pg_trgm` without a restart. You choose whether to install missing prerequisites. Disable names dependent objects instead of removing them. Check application queries first: PostgreSQL cannot tell which ones use an extension.
