package metal

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// HostSite is the hosts section of the site file (config.MetalHosts, which its loader has checked).
type HostSite struct {
	ISO, ISOSHA256, BaseURL, CIDR, Gateway, DNS, Domain, Filesystem string
	SSHKeys                                                         []string
	Mailto, Country, Keyboard, Timezone, TestTarget                 string
}

// HostInstall is what the answer file says about one server.
type HostInstall struct {
	Node     string
	Address  string // in HostSite.CIDR
	MAC      string // of the management card
	Disk     string // serial of the one disk that is erased and installed
	RootHash string // NewRootHash
}

// hostAnswerSize is the size of the answer file in the install image. Every answer has it, so that it can be laid over
// that file while the image is read.
const hostAnswerSize = 16 << 10

var (
	hostMarker    = regexp.MustCompile(`# proxcloud-answer-v1 [0-9a-f]{32}\n`)
	hostMarkerLen = len("# proxcloud-answer-v1 \n") + 32
)

// ValidNodeName: a Proxmox node may have the name. Its installer refuses one of digits alone.
func ValidNodeName(s string) bool {
	return hostName.MatchString(s) && strings.Trim(s, "0123456789") != ""
}

// ValidDiskFilter: the installer finds the disk by this serial and no other. It reads the serial as a glob.
func ValidDiskFilter(serial string) bool {
	_, err := tomlString(serial)
	return err == nil && serial != "" && !strings.ContainsAny(serial, `*?[]{}\"'`)
}

// NewRootHash is the hash of a root password that nobody knows: people log in with the keys of the site file.
func NewRootHash() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// As text: a zero byte would end the password for the C library.
	hash, err := bcrypt.GenerateFromPassword([]byte(base64.RawStdEncoding.EncodeToString(b)), bcrypt.DefaultCost)
	return string(hash), err
}

// hostAnswer is the answer file for the installer of Proxmox VE 9, after the marker line of the image. The same input
// gives the same bytes. Never log it: it holds the hash of the root password.
func hostAnswer(site HostSite, in HostInstall, marker string) ([]byte, error) {
	cidr, err := netip.ParsePrefix(site.CIDR)
	if err != nil {
		return nil, fmt.Errorf("%w: hosts.cidr of the site file", ErrInvalid)
	}
	ip, err := netip.ParseAddr(in.Address)
	if err != nil || !cidr.Contains(ip) {
		return nil, fmt.Errorf("%w: the address of the server must be in %s", ErrInvalid, cidr)
	}
	mac, err := net.ParseMAC(in.MAC)
	if err != nil || len(mac) != 6 {
		return nil, fmt.Errorf("%w: the MAC address of the management card", ErrInvalid)
	}
	if !ValidNodeName(in.Node) {
		return nil, fmt.Errorf("%w: a node name has 1 to 63 lowercase letters, digits and hyphens, none of these at an end, and is not a number", ErrInvalid)
	}
	if !ValidDiskFilter(in.Disk) {
		return nil, fmt.Errorf("%w: the installer cannot name a disk with this serial safely", ErrInvalid)
	}
	if _, err := bcrypt.Cost([]byte(in.RootHash)); err != nil {
		return nil, fmt.Errorf("%w: the root password has no hash", ErrInvalid)
	}
	if len(marker) != hostMarkerLen || !hostMarker.MatchString(marker) {
		return nil, fmt.Errorf("%w: the marker of the install image", ErrInvalid)
	}

	var b strings.Builder
	b.WriteString(marker)
	quote := func(v string) string {
		q, e := tomlString(v)
		if err == nil {
			err = e
		}
		return q
	}
	set := func(key, value string) { b.WriteString(key + " = " + quote(value) + "\n") }
	b.WriteString("[global]\n")
	set("keyboard", site.Keyboard)
	set("country", site.Country)
	set("fqdn", in.Node+"."+site.Domain)
	set("mailto", site.Mailto)
	set("timezone", site.Timezone)
	set("root-password-hashed", in.RootHash)
	b.WriteString("root-ssh-keys = [\n")
	for _, k := range site.SSHKeys {
		b.WriteString("  " + quote(k) + ",\n")
	}
	b.WriteString("]\n")
	b.WriteString("reboot-on-error = false\n")
	set("reboot-mode", "power-off") // off is how the portal sees that the installer is done
	b.WriteString("\n[network]\n")
	set("source", "from-answer")
	set("cidr", netip.PrefixFrom(ip, cidr.Bits()).String())
	set("dns", site.DNS)
	set("gateway", site.Gateway)
	set("filter.ID_NET_NAME_MAC", "*"+strings.ReplaceAll(mac.String(), ":", ""))
	b.WriteString("\n[disk-setup]\n")
	set("filesystem", site.Filesystem)
	if site.Filesystem == "zfs" {
		set("zfs.raid", "raid0")
	}
	set("filter-match", "any")
	set("filter.ID_SERIAL_SHORT", in.Disk)
	set("filter.ID_SCSI_SERIAL", in.Disk)
	if err != nil {
		return nil, err
	}
	room := hostAnswerSize - b.Len()
	if room < 0 {
		return nil, fmt.Errorf("%w: the answer file is %d bytes too long: shorten hosts.sshKeys of the site file", ErrInvalid, -room)
	}
	if room > 0 { // one comment line
		b.WriteString(strings.Repeat("#", room-1) + "\n")
	}
	return []byte(b.String()), nil
}

var tomlEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// tomlString is a TOML basic string. What it would have to escape by number is refused: no value here needs it.
func tomlString(s string) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return "", fmt.Errorf("%w: a value of the answer file has a control character", ErrInvalid)
	}
	return `"` + tomlEscape.Replace(s) + `"`, nil
}
