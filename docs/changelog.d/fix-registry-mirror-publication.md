### Fixed

- Registry mirrors recheck the active login before publishing a downloaded tag. Removing a mirror or replacing its login while layers are downloading stops that copy from publishing with its old pass. A replacement login no longer inherits stale tag checks or rate-limit pauses from the previous login.
