### Security

- Sandbox template and controlled base prototype builds now pin npm's bundled `tar` to 8.1.5 to pick up upstream security fixes. The new release also supplies the stream-close fix, so the build no longer edits `tar` after verifying its checksum. Published image pins are unchanged.
