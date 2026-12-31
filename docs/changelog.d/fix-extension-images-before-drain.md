### Fixed

- When a run replaces a machine of the databases, the images of the PostgreSQL extensions that a database mounts are now also on the new machine before the old one is drained. Before, a database with one instance stayed away while they were downloaded. An extension counts as ready only when the new machine could mount it. After ten minutes the drain begins as before, and the stage names what was missing.
