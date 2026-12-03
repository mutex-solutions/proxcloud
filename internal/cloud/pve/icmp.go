package pve

// Proxmox takes the ICMP type of a rule by name only: `icmp-type=echo-request` is stored, `8` and `8/0` are refused
// (lab, PVE 9.2, 2026-11-30). A name stands for a type with every code, or for one type and code. So a type and
// code the API is given as numbers are written only when this table has a name for exactly that pair: writing the
// nearest name would admit more than was asked.
//
// The table holds the names the lab wrote, read back as nftables rules and found right, and no other. Proxmox's API
// takes about thirty more (the list of `iptables -p icmp -h`: redirect, port-unreachable, ...); how a node's
// firewall renders each of those is not verified, and a rule in the shared firewall file that a node renders
// wrongly, or not at all, is not a risk a tenant's request may take. A name joins the table when a lab run shows
// its rendered rule.

// icmpAnyCode is the code of a name that stands for a type with every code.
const icmpAnyCode = -1

type icmpKind struct{ typ, code int }

var icmpNames = map[icmpKind]string{
	{0, icmpAnyCode}:  "echo-reply",
	{3, icmpAnyCode}:  "destination-unreachable",
	{3, 4}:            "fragmentation-needed",
	{8, icmpAnyCode}:  "echo-request",
	{11, icmpAnyCode}: "time-exceeded",
	{13, icmpAnyCode}: "timestamp-request",
}

var icmpKinds = func() map[string]icmpKind {
	out := make(map[string]icmpKind, len(icmpNames))
	for k, name := range icmpNames {
		out[name] = k
	}
	return out
}()

// ICMPTypeName is Proxmox's name for an ICMP type and code; code < 0 means every code of the type. ok is false when
// the table has no name for exactly that.
func ICMPTypeName(typ, code int) (name string, ok bool) {
	if code < 0 {
		code = icmpAnyCode
	}
	name, ok = icmpNames[icmpKind{typ, code}]
	return name, ok
}

// ICMPTypeOf reads a name of the table back: the type, and the code or -1 for every code. ok is false for any
// other name ("any", a name the API does not write).
func ICMPTypeOf(name string) (typ, code int, ok bool) {
	k, ok := icmpKinds[name]
	return k.typ, k.code, ok
}
