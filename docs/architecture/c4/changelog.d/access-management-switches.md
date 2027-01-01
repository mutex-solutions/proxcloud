## 2026-12-31: Site-wide access switches and Basic membership

The platform configuration stores independent switches for access grants and workload identity. The project initializer reports both; role assignment checks the grants switch before adding `Basic`. `Basic` carries no permission patterns, cannot open the organization's billing profile, and is excluded from automatic project enrollment. A pre-downgrade SQL script removes these memberships and their associated access rows before starting 0.19.
