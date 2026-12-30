### Fixed

- Reading one sandbox now refreshes its status from the same provider as the sandbox list, without waiting for the next sync. The read returns `404` if the refresh archives the sandbox, or the cached status if the provider is unavailable (refs #721).
