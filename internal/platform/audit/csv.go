package audit

import "strings"

// CSVField writes one cell of an audit export. A spreadsheet evaluates a cell that begins with one of these characters,
// quoted or not, and names in the log are the customers' own: a single quote in front makes it text.
func CSVField(s string) string {
	if s != "" && strings.IndexByte("=+-@\t\r\n", s[0]) >= 0 {
		s = "'" + s
	}
	if strings.ContainsAny(s, ",\"\n\r") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}
