## 2026-12-31: Buildpacks admission in the Functions API

The Functions API checks the selected sandbox's Buildpacks offer before saving a repository source or requesting a fresh poll of an existing Buildpacks source. Project service discovery uses the same offer after checking cloud resource read permission. Worker dispatch still checks live isolation and capacity separately.
