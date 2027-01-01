## 2026-12-31: Keep the installer inventory in step with node removal

Node removal and the new-node timer share the installer site's lock. After confirming removal, the installer atomically drops only the former member's generated inventory entry. The timer checks live membership before publishing an open node, including when it resumes after an interruption. The operator API refuses fixed installer inventory names before starting a new-node inspection.
