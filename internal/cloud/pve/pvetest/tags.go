package pvetest

import (
	"io"
	"net/http"
	"slices"
	"strings"
)

// StoredTags is what Proxmox keeps of a tag list that is written to a VM (PVE::GuestHelpers get_unique_tags with the
// default tag-style): lower case, sorted, each tag once.
func StoredTags(tags string) string {
	l := strings.FieldsFunc(strings.ToLower(tags), func(r rune) bool { return strings.ContainsRune(";, \t\n", r) })
	slices.Sort(l)
	return strings.Join(slices.Compact(l), ";")
}

// StoreTags hands every config write of a VM to next with its tags as Proxmox keeps them, so a fake that stores the form
// answers what a site answers and not what the portal sent.
func StoreTags(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && strings.Contains(r.URL.Path, "/qemu/") && strings.HasSuffix(r.URL.Path, "/config") {
			_ = r.ParseForm()
			if r.PostForm.Has("tags") {
				tags := StoredTags(r.PostForm.Get("tags"))
				r.PostForm.Set("tags", tags)
				r.Form.Set("tags", tags)
			}
			r.Body = io.NopCloser(strings.NewReader(r.PostForm.Encode()))
		}
		next.ServeHTTP(w, r)
	})
}
