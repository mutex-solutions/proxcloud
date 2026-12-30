### Added

- Add guarded invoice handling for completed GitHub runner jobs. Verified minutes would appear once, on the job record's original UTC invoice month. Running jobs, site-lost jobs, and missing timestamps do not contribute to an invoice. No live job timestamp source, default runner rate, or standby charge is enabled; pool quota is unchanged.
