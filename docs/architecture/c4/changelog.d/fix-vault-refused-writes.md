## 2026-12-31: A refused Vault request names its check

**What changed:** `platformlife/vault_gate.go` has one type for the check that closes a Vault and what it read. The site checks log it, give it to the callback when only new data is refused, and keep the last result on room in memory for the Vault status. A refusal of new data has an error of its own, `vault.ErrNoNewData`. The removal asks the site for the time of the last snapshot with the same method as the overview, and the compiler checks that the real site has every method the removal needs.

**Why:** Every refusal was the same unavailable error, so neither the operator nor the log could tell a full disk from a clock that differs. The removal asked for a method that the site no longer had, which only showed at run time.
