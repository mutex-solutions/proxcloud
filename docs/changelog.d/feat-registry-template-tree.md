### Added

- The registry front serves sandbox template images. A tag cannot be overwritten with a different image, and retrying the same digest needs no extra quota. Template bytes count toward the project's existing registry quota and are reported per template. This does not enable custom templates on existing sites.
