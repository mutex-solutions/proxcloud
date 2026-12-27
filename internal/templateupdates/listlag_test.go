package templateupdates

import "testing"

// freshLists lets a test read a VM list that is right at once, unlike a real cluster's.
func freshLists(t *testing.T) {
	was := pveListLag
	pveListLag = 0
	t.Cleanup(func() { pveListLag = was })
}
