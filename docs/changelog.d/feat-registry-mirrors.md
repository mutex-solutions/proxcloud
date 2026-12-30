### Upgrade notes

- Mirrors are off by default. Enable them only with a mirror-capable registry front and registry chart 0.3.0 or newer. The separate worker needs outbound HTTPS on port 443. Review Docker Hub's terms before allowing it.

### Added

- Projects can configure pull-through registry mirrors when an operator enables them. Pull a tag under `<project>/mirror/<upstream>/...` to cache the linux/amd64 image in the project's own quota. Cached images remain readable when the upstream refuses the login or limits requests. Docker Hub and anonymous access each require an explicit opt-in.
- Use **Mirrors** to test a read-only login against a tag, replace a login, see rate limits or remove a mirror. Under **Life cycle**, change the default of seven days without a pull or remove all rules to keep cached tags. Cleanup pauses when the mirror reports a fetch failure.
