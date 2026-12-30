package registry

import (
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A host is also a single component of the local repository name. No port,
// address literal, wildcard, credentials, path or implicit Docker Hub alias.
var hostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func MirrorHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || len(host) > 128 || !strings.Contains(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// Only configured names are reserved. In particular, do not take over a
// customer's existing mirror/... repository just because the feature is on.
func MirrorName(project, repo string, names []string) string {
	rest, ok := strings.CutPrefix(repo, project+"/mirror/")
	host, _, _ := strings.Cut(rest, "/")
	if ok && slices.Contains(names, host) {
		return host
	}
	return ""
}

type MirrorRequest struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	CheckID    string `json:"checkId,omitempty"` // one temporary login, never a copy
}

func (r MirrorRequest) Parts() (project, host, source string, ok bool) {
	project, rest, _ := strings.Cut(r.Repository, "/")
	rest, mirror := strings.CutPrefix(rest, "mirror/")
	host, source, _ = strings.Cut(rest, "/")
	return project, host, source, mirror && source != "" && InProject(project, r.Repository) && MirrorHost(host) && ValidTag(r.Tag) && !strings.HasPrefix(r.Tag, PinPrefix)
}

// MirrorJob travels only from the portal to its authenticated worker.
type MirrorJob struct {
	Version    string    `json:"version"`
	Pass       string    `json:"pass"`
	QuotaBytes int64     `json:"quotaBytes"`
	Expires    time.Time `json:"expires"`
	Username   string    `json:"username,omitempty"`
	Password   string    `json:"password,omitempty"`
}

type MirrorOperation struct {
	MirrorRequest
	Report *MirrorReport `json:"report,omitempty"`
}

type MirrorReport struct {
	CachedDigest string    `json:"cachedDigest,omitempty"`
	Version      string    `json:"version"`
	Status       int       `json:"status"`
	Retry        time.Time `json:"retry"`
	Limit        string    `json:"limit,omitempty"`
	Remaining    string    `json:"remaining,omitempty"`
}
