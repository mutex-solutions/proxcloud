package templateupdates

// catalogSerialFloorPlaceholder is the value of catalogSerialFloor until the
// release prep replaces it. A fetching mode (follow, pinned) refuses to start
// while it is set (catalogPolicy.checkFloorReady: catalog_invalid_floor), so
// the placeholder can never silently pass a catalog; `off` mode keeps working
// because it reads no catalog at all.
const catalogSerialFloorPlaceholder = "99999999999999"

// The compiled serial floor (design 6.3): the serial of the current verified
// v1 catalog at the time this release is prepared. Every catalog with a
// serial below it is refused in every mode, including pinned and a fresh
// install, so a fresh or reset site cannot be fed a signed catalog older
// than its own release.
//
// #TODO-PR(v0.15.2 release prep): replace this placeholder with the real
// serial before the release. The release lead prints it after the first
// `vm-catalog.yml` run has published v1:
//
//	python3 images/vm_catalog.py floor
//
// (it runs `gh attestation verify` against the vm-catalog.yml identity and
// prints the catalog's serial). TestCatalogSerialFloorPlaceholder refuses a
// release until the placeholder is gone; the value must then be a valid
// serial (a 20060102150405 stamp) and, on a release branch, must not be
// lower than the floor of the previous tag on that branch.
const catalogSerialFloor = catalogSerialFloorPlaceholder
