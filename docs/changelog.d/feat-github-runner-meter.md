### Added

- Add guarded invoice handling for completed GitHub runner jobs. Verified minutes appear once, on the job record's original UTC invoice month. Running jobs, site-lost jobs, and missing timestamps do not contribute to an invoice. Pool quota is unchanged.
