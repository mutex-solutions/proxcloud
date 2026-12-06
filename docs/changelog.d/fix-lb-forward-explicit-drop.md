### Security

- **Load balancer, UDP listeners: an appliance drops forwarded traffic by a rule of its forward chain, and a reload
  of its nftables table lets no new flow through** (#718, `internal/cloud/pve/lblvs.go`). An appliance of a pair with
  a UDP listener forwards, and the chain `lb-forward` of its table `ip proxcloud-lb` lets only the answers of
  balanced flows pass. Everything else was dropped by the chain's policy and by nothing else. Every reload of the UDP
  unit loads the table again and makes the chain anew, and the kernel puts a new chain's drop policy in force only
  when the load is through, after the chain of before is gone: in that instant of a reload a new flow from one NIC of
  the appliance to the other, a tenant address among them, could be forwarded. The chain now ends with the rule
  `counter drop`, and a rule is in force as soon as its chain is: no new flow passes during a reload. The policy drop
  stays. The table's other chains deny by rules already, and no other nftables file of the product denies by a
  policy.
  - **On upgrade:** the file `/etc/proxcloud-lb/lvs.nft` changes, so the first pass of the API over a balancer
    writes that file to both appliances of a pair with a UDP listener, the standby first, and reloads the UDP unit
    once. The load that brings the new file is closed already. Balanced flows go on: a reload keeps the kernel's
    connection entries and the IPVS table. A balancer without a UDP listener holds no such file and is given nothing.
    Nothing to configure.
  - **Not ended by it:** a flow forwarded before the upgrade keeps its connection entry for as long as it sends (the
    entry ends after 30 s of silence, 120 s for a flow answered before). `systemctl restart proxcloud-lvs` on an
    appliance empties its connection table at once; UDP clients of that appliance are then tracked afresh.

  *Test.* `TestLVSFiles` fails a chain of the generated file that has the policy drop and does not end with a drop
  rule. In real guests of both images (`test/integration/lb_udp_test.go`, job `go-guest`) new flows are sent from the
  public side to a member's address as fast as they go while the unit is reloaded for 15 s: none is answered and the
  member sees no datagram; the control loads the same file with the drop as the policy alone and must see a flow. The
  step's check after a push now sends from a source port of its own, where it could get the port of the step's control
  from the kernel and fail by that. Not verified on an appliance VM on a lab: the guests run on the runner's kernel.
