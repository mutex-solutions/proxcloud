### Fixed

- Function request validation now uses the Go field name for an exported request field without an explicit JSON name, rather than accepting an empty key. Existing function request fields keep their names (refs #721).
