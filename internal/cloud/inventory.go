package cloud

import (
	"cmp"
	"fmt"
)

// InventoryUntrustedError means absence cannot be distinguished from lost visibility.
// Reconcile must leave the scope untouched; operators repair the configured credential
// and retry, rather than deleting rows (and the access/billing state they carry).
type InventoryUntrustedError struct {
	Type, ExternalID, Reason string
	Repair                   string // what ends it, "" = the provider shows everything again
	Err                      error
}

func (e *InventoryUntrustedError) Error() string {
	reason := e.Reason
	if e.Err != nil { // the cause names the path or VMID the proof failed on
		reason += ": " + e.Err.Error()
	}
	return fmt.Sprintf("untrusted %s inventory (%s): %s; keeping cached inventory, %s", e.Type, e.ExternalID, reason, cmp.Or(e.Repair, "restore provider visibility and retry"))
}

func (e *InventoryUntrustedError) Unwrap() error { return e.Err }
