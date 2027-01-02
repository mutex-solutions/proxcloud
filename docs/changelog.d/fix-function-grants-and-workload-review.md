### Fixed

- Functions: the controls for public access and the custom domain now follow the access a person has to the project, including access given to them or their group. Before, the console looked only at roles, so somebody with Editor or Full access did not see the controls, and a Viewer could see buttons that were always refused.
- Service accounts: the check before you remove a member now also names the service accounts where that member added a workload. Before, it named only accounts with tokens or keys the member had issued, so a workload could keep its access unnoticed. An account that is switched off is named and marked as off, because its workloads work again when it is switched on. The list of workloads shows who added each one.
