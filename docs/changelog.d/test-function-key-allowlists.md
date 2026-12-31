### Changed

- Function request tests pin the real route allowlists (`functionKeys`, `updateKeys`, `rollbackKeys`, `bodyKeys`) and that every allowed key is a safe non-empty name, while the existing untagged and ignored `jsonKeys` contract stays unchanged (refs #721, #684).
