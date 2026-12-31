### Fixed

- Project disk quota for customer ISOs now retains a failed row's leftover staging bytes, provider volume, or unsettled copy attempt instead of dropping the whole reservation as soon as the row is marked failed. Ambiguous copies and unfinished cleanup keep their existing holds until they are actually released.
