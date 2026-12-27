### Changed

- **A download that breaks off no longer fails a run of our tests** (`.github/scripts/retry.sh`, `.github/workflows/`;
  no product code, a site that updates sees nothing of it). Go modules, the images that the integration tests start, the
  charts that the Go tests render, the Helm chart repositories, the Packer plugins and Trivy's database had one try, and a
  single lost answer made the whole run red. They now have three. Pins and checksums are checked as before, and a failed
  test is still never run again. A console test that went from one page to another and back before the first had shown now
  waits for it ([docs/ci-release.md](docs/ci-release.md#the-go-test-jobs)).

### Fixed

- **Managed services: a change made right after you come back to the page is no longer lost**
  (`web/admin/src/pages/platform/PlatformPage.tsx`). The operator console first showed the settings of your last visit
  and read them again behind that. When they had changed meanwhile, in another tab or by somebody else, the form started
  anew and what you had just ticked or typed was gone. The page now reads them on every visit and shows them, and the
  state beside its title, only when that read has ended. A read that was still running when you left the page is ended
  and does not count.
