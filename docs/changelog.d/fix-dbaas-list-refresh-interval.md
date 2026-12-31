### Fixed

- Repeated database lists for the same project now return cached rows while a list refresh is running and for two seconds after it ends on that API replica. Reading one database still checks its own provider (refs #721).
