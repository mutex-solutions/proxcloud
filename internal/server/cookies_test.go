package server

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// cookieUse is Go code that reads or sets a cookie.
var cookieUse = regexp.MustCompile(`http\.(SetCookie|Cookie|CookieJar|ParseCookie|ParseSetCookie)\b|\bcookiejar\b|\.(Cookies?|CookiesNamed|AddCookie)\(|"(?i:(set-)?cookie)"`)

// The API takes its credential from the request's headers and never from a cookie, and no part of the portal sets one.
// Customers' pages can lie below the portal's own domain, and such a page can plant a cookie for the whole domain and is
// sent every cookie that was set for it: with a session in a cookie it could act as the visitor. Whoever needs a cookie
// changes this rule first. The two consoles have the same rule (web/*/e2e-smoke/signin-account.spec.ts).
func TestNoGoCodeReadsOrSetsACookie(t *testing.T) {
	// Exact lines that strip cookies before forwarding, reject the header by name or name a load balancer option.
	allowed := map[string]string{
		"internal/registryfront/front.go":           `pr.Out.Header.Del("Cookie")`,
		"internal/platform/project/cloud_writes.go": `for _, h := range []string{"Authorization", "Cookie", "X-Api-Key"} {`,
		"internal/server/vault_native.go":           `case "cookie", "authorization", "upgrade", "content-encoding":`,
		"internal/cloud/pve/lb.go":                  `const LBCookiePersistence = "cookie"`,
	}
	const root = "../.."
	files := 0
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			files++
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			name, _ := filepath.Rel(root, path)
			name = filepath.ToSlash(name)
			n := 0
			for line := range strings.Lines(string(raw)) {
				n++
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "//") || !cookieUse.MatchString(line) {
					continue
				}
				if allowed[name] == line {
					delete(allowed, name)
					continue
				}
				t.Errorf("%s:%d reads or sets a cookie: %s", name, n, line)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 500 || len(allowed) != 0 {
		t.Errorf("%d files read, and these lines are gone from the code: %v", files, allowed)
	}
	for line, use := range map[string]bool{
		`http.SetCookie(w, &http.Cookie{Name: "session"})`: true,
		`c, err := r.Cookie("session")`:                    true,
		`w.Header().Add("Set-Cookie", v)`:                  true,
		`v := r.Header.Get("cookie")`:                      true,
		`len(r.Header.Values("Cookie")) > 0`:               true,
		`jar, _ := cookiejar.New(nil)`:                     true,
		`s.PagesWithoutCookies = true`:                     false,
		`CookieDomain string`:                              false,
	} {
		if cookieUse.MatchString(line) != use {
			t.Errorf("%q: not %v", line, use)
		}
	}
}
