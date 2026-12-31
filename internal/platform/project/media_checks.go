package project

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// MediaCheck is one row of the operator's connection test: ok, warn or fail.
type MediaCheck struct{ ID, Status, Message string }

// MediaChecks says why an open offer would still have no ISO source or no
// installation, and names files that no record accounts for. It only reads and
// is no part of the offer gate, which rests on S6 and the store alone.
func (h *Handler) MediaChecks(ctx context.Context, c *pve.Client, es *externalservice.ExternalService) []MediaCheck {
	store, err := es.PVEMediaStore()
	if err != nil || h.mediaRepo == nil {
		return nil // the media-store row says what is wrong with the settings
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out := append([]MediaCheck{mediaInstallCheck(ctx, c, es, store)}, h.mediaSourceChecks(ctx, es)...)
	return append(out, h.mediaFilesCheck(ctx, c, store))
}

func hardwareNames(pairs []pve.MediaHardware) string {
	var names []string
	for _, h := range pairs {
		devices := "VirtIO"
		if h.Compatible {
			devices = "SATA and e1000"
		}
		names = append(names, h.Profile+" with "+devices)
	}
	return strings.Join(names, ", ")
}

// mediaInstallCheck names every missing condition of every node: one node has to meet all of them.
func mediaInstallCheck(ctx context.Context, c *pve.Client, es *externalservice.ExternalService, store string) MediaCheck {
	nodes, err := c.MediaNodes(ctx, store)
	if err != nil {
		return MediaCheck{"media-install", "warn", "Could not list the Proxmox nodes."}
	}
	caps, err := c.DetectStorage(ctx)
	if err != nil {
		return MediaCheck{"media-install", "warn", "Could not read the storages, so nothing is known about boot disks."}
	}
	online := map[string]bool{}
	for _, n := range nodes {
		online[n.Node] = n.Build.Version != ""
	}
	boot := installBootNodes(es, caps, online)
	var ready, missing []string
	for _, n := range nodes {
		var why []string
		if n.Problem != "" {
			why = append(why, n.Problem)
		}
		pairs := es.PVEMediaSettings().Profiles.Qualified(n.Build)
		if online[n.Node] {
			if len(pairs) == 0 {
				reason := "no hardware profile has an S4 qualification on this build"
				if all := (pve.MediaProfiles{BIOS: true, UEFI: true, Windows: true}).Qualified(n.Build); len(all) > 0 {
					reason = "the settings allow none of the qualified hardware (" + hardwareNames(all) + ")"
				}
				why = append(why, reason)
			}
			if !boot[n.Node] {
				why = append(why, "no storage profile can hold a boot disk there")
			}
		}
		if len(why) == 0 {
			ready = append(ready, n.Node+" can install servers: "+hardwareNames(pairs))
		} else {
			missing = append(missing, n.Node+": "+strings.Join(why, "; "))
		}
	}
	r := MediaCheck{"media-install", "ok", strings.Join(append(ready, missing...), "\n")}
	switch {
	case len(ready) == 0:
		r.Status, r.Message = "fail", "No node can install a server from an ISO.\n"+r.Message
	case !es.Offered("compute"):
		r.Status, r.Message = "warn", "New servers are turned off for this provider, so customers cannot install one.\n"+r.Message
	}
	return r
}

func (h *Handler) mediaSourceChecks(ctx context.Context, es *externalservice.ExternalService) []MediaCheck {
	m := es.PVEMediaSettings()
	staging := MediaCheck{ID: "media-staging", Status: "fail"}
	switch {
	case !filepath.IsAbs(h.mediaDir):
		staging.Message = "The API has no ISO staging directory. Set api.isoStaging.existingClaim in the Helm chart, customer_iso.staging_claim with the installer, or add compose.iso-staging.yaml with Docker Compose."
	case media.CheckStagingDir(h.mediaDir) != nil:
		staging.Message = "The ISO staging directory is missing or not private: it must be a directory with mode 0700, owned by the API's user."
	case m.StagingGiB == 0:
		staging.Message = "Set a staging budget in the ISO settings (config.media.stagingGiB)."
	case m.StagingGiB > 1<<20 || m.MaxGiB > 1<<20:
		staging.Message = "The staging budget and the largest ISO must each be at most 1048576 GiB."
	default:
		staging = h.mediaStagingRoom(ctx, m)
	}
	source := func(id, name string, wanted bool, problem string) MediaCheck {
		switch {
		case !wanted:
			return MediaCheck{id, "ok", name + " are turned off in the ISO settings."}
		case staging.Status == "fail":
			return MediaCheck{id, "fail", name + " need the ISO staging directory and its budget."}
		case problem != "":
			return MediaCheck{id, "fail", problem}
		}
		return MediaCheck{id, "ok", name + " are available while the customer ISO offer is on."}
	}
	hours, resumable := "", ""
	if m.URLMaxHours > 24*7 {
		hours = "The time limit of a URL import must be at most 168 hours (config.media.urlMaxHours)."
	}
	if !h.mediaUploadEnabled {
		resumable = "Browser uploads are not enabled on this API. The Helm chart, the installer and the Compose file enable them together with the ISO staging directory; elsewhere set PROXCLOUD_UPLOAD_RESUMABLE=true once every API replica shares the staging directory."
	}
	return []MediaCheck{staging, source("media-url", "URL imports", m.URL, hours), source("media-upload", "Browser uploads", m.Upload, resumable)}
}

func (h *Handler) mediaStagingRoom(ctx context.Context, m externalservice.PVEMedia) MediaCheck {
	held, err := h.stagingHeld(ctx)
	free, freeErr := media.FreeBytes(h.mediaDir)
	if err != nil || freeErr != nil {
		return MediaCheck{"media-staging", "warn", "Could not read the free space of the ISO staging directory."}
	}
	// The same sum as in reserveMedia: holds count against the budget and the free space.
	room := max(0, min(int64(m.StagingGiB)<<30, int64(min(free, 1<<62)))-held)
	msg := fmt.Sprintf("%d GiB of ISO staging is free: the budget is %d GiB, the volume has %d GiB left and open imports hold %d GiB.", room>>30, m.StagingGiB, free>>30, gibUp(held))
	if room < int64(m.MaxGiB)<<30 {
		return MediaCheck{"media-staging", "warn", msg + fmt.Sprintf(" An ISO of the largest allowed size (%d GiB), a compressed one or one of unknown size does not fit now.", m.MaxGiB)}
	}
	return MediaCheck{"media-staging", "ok", msg}
}

// mediaFilesCheck reads the store before the journal: an import writes its
// record before it sends the file, so a running one is never reported.
func (h *Handler) mediaFilesCheck(ctx context.Context, c *pve.Client, store string) MediaCheck {
	files, err := c.MediaInventory(ctx, store)
	if err != nil {
		return MediaCheck{"media-files", "warn", "Could not list the customer ISO storage to compare it with the import records."}
	}
	// Every provider's records: two providers can name the same storage.
	rows, err := h.mediaRepo.List(ctx, pgdoc.M{})
	if err != nil {
		return MediaCheck{"media-files", "warn", "Could not read the import records to compare them with the customer ISO storage."}
	}
	names := untrackedMedia(files, rows)
	if len(names) == 0 {
		return MediaCheck{"media-files", "ok", "Every file on the customer ISO storage has an import record."}
	}
	msg := fmt.Sprintf("%d files on the customer ISO storage have no import record. ProxCloud neither uses nor deletes them. Check on Proxmox who owns each one before you remove it; pc-media-check-*.iso is left by a check that could not confirm its upload.\n", len(names))
	if len(names) > 20 {
		names = append(names[:20], fmt.Sprintf("and %d more", len(names)-20))
	}
	return MediaCheck{"media-files", "warn", msg + strings.Join(names, "\n")}
}

func untrackedMedia(files []pve.StorageContent, rows []media.Row) []string {
	known := map[string]bool{}
	for _, r := range rows {
		known[r.Volume] = true
		for _, a := range r.Attempts {
			known[a.Storage+":iso/"+a.Name] = true
		}
	}
	var out []string
	for _, f := range files {
		if !known[f.VolID] {
			out = append(out, fmt.Sprintf("%s (%d bytes)", f.VolID, f.Size))
		}
	}
	slices.Sort(out)
	return out
}
