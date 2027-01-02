## 2026-12-31: VPN network references and placement

VPN validation matches project network rows with live SDN ownership, zone and IPv4 subnets inside the enforced tenant pool. Simple-zone placement uses the shared server planner pin; app settings never move an installed VM.

Create rechecks scope under the SDN lock before committing its reserved server plan. Settings and retry hold the app lock before the SDN lock through validation and queueing. Network deletion and subnet removal take only the SDN lock and reject both desired and last applied VPN references. Guest work does not hold the SDN lock.
