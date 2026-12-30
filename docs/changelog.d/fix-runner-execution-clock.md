### Fixed

- Keep GitHub runner assignment and VM readiness out of billing. The recorder now requires an independent terminal job clock matched to the exact authenticated delivery and one-job VM. Runner charging remains off because the production App does not supply that clock.
