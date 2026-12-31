package pvetest

import "regexp"

var vnetAlias = regexp.MustCompile(`^[\pL\pM\pN\p{Pc} ()*+,\-./:;<=>?@\[\]^]{0,256}$`)

// VnetAlias is what Proxmox answers for a vnet's alias after a write of it. ok is false when it refuses the write (400):
// a character outside the pattern of pve-network's SDN/VnetPlugin.pm, or more than 256. On the write \w is a letter of
// any language. The file is read back as bytes, where \w is ASCII, and an alias that does not match there is left out.
func VnetAlias(alias string) (stored string, ok bool) {
	if !vnetAlias.MatchString(alias) {
		return "", false
	}
	for i := range len(alias) {
		if alias[i] > 127 {
			return "", true
		}
	}
	return alias, true
}
