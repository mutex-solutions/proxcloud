package cloud

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

var plainText = regexp.MustCompile(`^[A-Za-z0-9._/]([A-Za-z0-9._~:/?&=%+,@#-]*[A-Za-z0-9._~/?&=%+,@#-])?$`)

// PlainText is the rule for customer text that ends without quotes in a YAML file or in the arguments of a program: one
// line, no space, quote or character that YAML or a shell reads as its own, and no colon at the end, which makes a key of it.
func PlainText(v string, most int) error {
	if len(v) > most || !plainText.MatchString(v) {
		return fmt.Errorf("must be 1 to %d letters, digits and characters of ._~:/?&=%%+,@#- without spaces, start with a letter, a digit or one of ._/ and not end with a colon", most)
	}
	return nil
}

// PlainURL is PlainText for a full URL. The brackets around an IPv6 address are allowed there and nowhere else.
func PlainURL(v string, most int) (*url.URL, error) {
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("must be a full URL")
	}
	text := v
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && ip.Is6() {
		text = strings.Replace(v, "["+u.Hostname()+"]", strings.Repeat("0", len(u.Hostname())+2), 1)
	}
	return u, PlainText(text, most)
}
