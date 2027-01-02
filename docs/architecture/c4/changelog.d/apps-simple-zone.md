## 2026-12-31: App placement on Proxmox simple zones

The app planner places the largest role by memory first and restricts the other server plans to the same node.
If the group does not fit, it releases the reservations before trying another node. A replacement follows the
current node of its peers in Proxmox. The server jobs and installation keep the manifest order.
