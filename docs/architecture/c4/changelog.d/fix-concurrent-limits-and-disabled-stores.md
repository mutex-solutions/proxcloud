## 2026-12-31: serialize quota and role checks with their writes

File share allocation uses the project's export lock, and organization role changes check the caller under the member lock. On a disabled object store, bucket quota changes compare the live limits under the RustFS policy lock or a renewable per-bucket lease on Ceph. No new tables or services are needed.
