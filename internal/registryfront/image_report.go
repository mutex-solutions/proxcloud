package registryfront

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// imageReport only reads from the operator-selected, read-only export directory. Nothing here asks Zot to do work or
// reads its image storage. As with the distribution API, a portal pass needs pull access to this exact repository.
func (f *Front) imageReport(w http.ResponseWriter, r *http.Request, p *pass) {
	w.Header().Set("Cache-Control", "no-store")
	if p.Portal.Kind != kindPortal {
		f.challenge(w, route{})
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	repo, digest := q.Get("repository"), q.Get("digest")
	project, _, _ := strings.Cut(repo, "/")
	if len(q["repository"]) != 1 || len(q["digest"]) != 1 || !registry.InProject(project, repo) ||
		!registry.ValidImageReportDigest(digest) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !p.allows(repo, "pull") {
		f.challenge(w, route{})
		return
	}
	if f.ReportDirectory == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	root, err := os.OpenRoot(f.ReportDirectory)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer root.Close()
	// Root confines lookup to the export mount. Nonblocking open lets us reject a non-regular export without waiting
	// for a writer. The leading dot makes the filename distinct from any nested repository name.
	file, err := root.OpenFile(repo+"/.image-report-"+strings.Replace(digest, ":", "-", 1)+".json", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	report, err := registry.ReadImageReport(file, repo, digest, time.Now())
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	answer(w, http.StatusOK, report)
}
