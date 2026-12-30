### Changed

- The PostgreSQL Extensions page distinguishes installed SQL objects from startup features. New `pg_prewarm` installs through the portal use version 1.2 on the known PostgreSQL 18.7 standard-trixie image with an amd64 writer. Installing it does not warm the cache or enable automatic warming.
