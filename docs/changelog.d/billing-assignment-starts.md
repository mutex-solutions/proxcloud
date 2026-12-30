### Fixed

- Native billing and month-end forecasts no longer count elapsed minutes or hours before a newly
  assigned plan started. Overlapping plans still add up for the units they share. No issued bills
  are recalculated, and rules added to continuously selected plans retain their catch-up behavior (#1235).
