### Fixed

- Repeated database lists for the same project no longer each start a full provider refresh. On each API replica, lists return cached rows while a list refresh is running and for two seconds after it ends. Reading one database still checks its own provider (refs #721).