## 2026-12-31: Metal rental stock and assignment modes

The Metal ledger separates dedicated assignments from rentals. The migration preserves existing holds, replaces lifetime uniqueness with active rental fences, and blocks older lease writers. Project limits and available stock are checked under PostgreSQL locks; a verified rental return commits availability and exact IP release together.
