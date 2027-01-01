## 2026-12-31: Keep one creation time for live and archived resources

The server worker publishes the VM readback time on the pending row. Inventory checks the server and image build records by project, service, VM number and UUID before inserting a newly observed clone. This keeps the worker and sampler from opening separate billing lines. Native billing and history use the stored creation time unless the meter has its own start, such as a migration handover.
