package project

import "time"

// lbHTTPHostCovered checks only this listener's IDs in the project certificates from lbResolveCerts.
// An order with no content yet cannot cover a host, even if it requests that name.
func lbHTTPHostCovered(host string, ids []string, certs map[string]*lbCertificate, now time.Time) bool {
	for _, id := range ids {
		c := certs[id]
		if c.serves() && c.SecretHash == "" && c.Sealed != "" && c.Unfit(now) == "" && len(c.Lacks([]string{host})) == 0 {
			return true
		}
	}
	return false
}
