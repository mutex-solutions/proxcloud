### Changed

- The registry token service reserves `t/<project>/<template>` for sandbox images. Customer logins keep their existing repositories. No template logins are issued, and the service refuses all pushes to `t/`.
