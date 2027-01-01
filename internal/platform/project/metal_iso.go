package project

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A physical server from the customer's own unattended ISO, for projects that an operator allows. This file holds the ISO
// in custody: a media row with the checked file on the staging volume, kept while a lease in its StagedFor is installed.
// What happens to the machine is the job's (metal/job_iso.go).

func (h *Handler) metalISORoutes(r chi.Router, base string) {
	write := rbac.ProjectCloudResourceManage
	r.Get(base+"/{server}/iso", h.bareMetal(write, h.bareMetalISOInfo)) // manage: it tells the finish URL
	r.Post(base+"/{server}/iso", h.bareMetal(write, h.bareMetalISO))
	r.Post(base+"/{server}/installed", h.bareMetal(write, h.bareMetalInstalled))
	// Public in pkg/auth: the token is the auth.
	iso := h.withMetalISO((*metal.Maintainer).ServeISO)
	r.Get("/metal/iso/{token}", iso)
	r.Head("/metal/iso/{token}", iso)
	r.Post("/metal/installed/{token}", h.withMetalISO((*metal.Maintainer).ISOInstalled))
}

// SetMetalHosts lets the engine fetch a host's image even at a site without rentals.
func (h *Handler) SetMetalHosts(r *metal.Maintainer) { h.metalHosts = r }

func (h *Handler) withMetalISO(serve func(*metal.Maintainer, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case h.metalRentals != nil:
			serve(h.metalRentals.Runner, w, r)
		case h.metalHosts != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			serve(h.metalHosts, w, r)
		default:
			http.NotFound(w, r)
		}
	}
}

// metalISOOffered says that the project may install from an ISO and that this site can hold one.
func (h *Handler) metalISOOffered(ctx context.Context, proj *Project, es *externalservice.ExternalService) (bool, error) {
	if h.metalRentals == nil || h.metalRentals.Runner.ISO == nil || h.metalSite == nil || h.metalSite.ServiceID != es.ID || h.mediaRepo == nil {
		return false, nil
	}
	if l := h.mediaLimits(es, 0); !l.ImportEnabled && !l.UploadEnabled {
		return false, nil
	}
	return h.metalNetwork.ProjectISO(ctx, proj.ID)
}

// bareMetalImages is what the project may order.
func (h *Handler) bareMetalImages(ctx context.Context, proj *Project, es *externalservice.ExternalService) ([]MetalImage, error) {
	offered, err := h.metalISOOffered(ctx, proj, es)
	if err != nil || !offered {
		return h.metalRentals.Images, err
	}
	return append(slices.Clone(h.metalRentals.Images), MetalImage{ID: metal.ImageISO, Name: "Your own unattended ISO"}), nil
}

// keepsStagedISO leaves a finished browser upload on the staging volume until its session would have expired: Proxmox
// takes an ISO and never gives it back, so this copy is the only one that a physical server can be installed from.
func (h *Handler) keepsStagedISO(ctx context.Context, proj *Project, es *externalservice.ExternalService) bool {
	keep, err := h.metalISOOffered(ctx, proj, es)
	return err == nil && keep
}

// BareMetalISO is what the answer file of the installer needs.
type BareMetalISO struct {
	FinishURL string   `json:"finishUrl"`
	IP        string   `json:"ip"`
	Gateway   string   `json:"gateway"`
	CIDR      string   `json:"cidr"`
	DNS       []string `json:"dns"`
	MTU       int      `json:"mtu"`
	ServiceID string   `json:"serviceId"` // of the ISO library that mediaId names
	// Deadline is when the portal stops waiting for the ISO, or for the end of the running installer.
	Deadline *time.Time `json:"deadline,omitempty"`
}

func (h *Handler) isoRental(ctx context.Context, proj *Project, r *http.Request) (metal.RentalView, error) {
	x, err := h.metalNetwork.Rental(ctx, proj.ID, chi.URLParam(r, "server"))
	if err == nil && (x.Order.Image != metal.ImageISO || h.metalRentals.Runner.ISO == nil) {
		err = conflict("This server is not installed from your own ISO")
	}
	return x, err
}

func (h *Handler) bareMetalISOInfo(w http.ResponseWriter, r *http.Request, _ *user.User, proj *Project) error {
	x, err := h.isoRental(r.Context(), proj, r)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	run := h.metalRentals.Runner
	deadline, err := run.ISODeadline(r.Context(), x.ID)
	if err != nil {
		return err
	}
	httpx.OK(w, BareMetalISO{FinishURL: run.ISO.FinishURL(x.ID), IP: x.IP, Gateway: x.Gateway, CIDR: x.CIDR, DNS: run.DNS, MTU: run.Wiring.MTU,
		ServiceID: h.metalSite.ServiceID, Deadline: deadline})
	return nil
}

// bareMetalISO starts the installation of an order that waits for its ISO. A URL is fetched in the request, as an import
// to the library is, so the customer hears at once what is wrong with it and it is never stored. The machine is not
// touched before the whole file has the digest that was named.
func (h *Handler) bareMetalISO(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error {
	ctx := r.Context()
	var in struct {
		MediaID string `json:"mediaId"`
		URL     string `json:"url"`
		SHA256  string `json:"sha256"`
	}
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 16<<10), &in, json.RejectUnknownMembers(true)) != nil {
		return httpx.BadRequest("invalid request body")
	}
	if (in.MediaID == "") == (in.URL == "") || (in.URL == "") != (in.SHA256 == "") {
		return httpx.BadRequest("Send either mediaId, or url with the sha256 of the ISO")
	}
	if err := refuseNewUsage(proj); err != nil {
		return err
	}
	x, err := h.isoRental(ctx, proj, r)
	if err != nil {
		return err
	}
	if x.State != metal.Reserved || x.Step != "" {
		return errHasISO
	}
	_, es, err := h.bareMetalAdmit(ctx, proj)
	if err != nil {
		return err
	}
	if offered, err := h.metalISOOffered(ctx, proj, es); err != nil {
		return err
	} else if !offered {
		return httpx.Forbidden("This project may not install its own ISO now. Ask your platform operator")
	}
	if in.MediaID != "" {
		err = h.installLibraryISO(ctx, u, proj, es, x.ID, in.MediaID)
	} else {
		err = h.installFetchedISO(ctx, u, proj, es, x, in.URL, in.SHA256)
	}
	return h.answerBareMetal(w, r, u, proj, x.ID, "CLOUD_RESOURCE_ACTION", "INSTALL_ISO", err == nil, err)
}

var errHasISO = conflict("This server has its ISO already, or its installation has ended. To start again, return it and order another")

// installLibraryISO takes the staged copy of a browser upload. The caller's transaction ties file and installation.
func (h *Handler) installLibraryISO(ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, leaseID, mediaID string) error {
	gone := conflict("The portal no longer holds a copy of this ISO that a physical server can be installed from. It keeps one for 24 hours after a browser upload. Upload it again, or send a url with its sha256")
	err := h.awaitMediaLock(ctx, mediaID, func(ctx context.Context) error {
		row, err := h.mediaRepo.Get(ctx, es.ID, proj.ID, mediaID)
		if err != nil {
			return err
		}
		if row.Source != media.UploadSource || row.State != media.Ready || row.StagingBytes == 0 {
			return gone
		}
		f, err := h.openStagedISO(row)
		if err != nil {
			return gone
		}
		f.Close()
		return h.startISO(ctx, u, row, leaseID)
	})
	if errors.Is(err, media.ErrNotFound) {
		return httpx.NotFound("ISO media not found")
	}
	if errors.Is(err, media.ErrState) {
		return conflict("The ISO is busy. Try again in a moment").WithRetryAfter(30)
	}
	return err
}

func (h *Handler) installFetchedISO(ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, x metal.RentalView, url, sum string) error {
	if !h.mediaLimits(es, 0).ImportEnabled {
		return conflict("ISO imports by URL are not offered here. Upload the ISO to the library instead")
	}
	row := media.Row{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: proj.ID, Region: es.PVERegion(), State: media.Fetching, Source: media.MetalSource,
		Name: x.Order.Name, AcceptedBy: cmp.Or(u.ID, u.Sub), AcceptedAt: time.Now().UTC(), StagedFor: []string{x.ID}}
	stage := h.mediaURLStage(proj, es, &row)
	stage.URL, stage.SHA256, stage.Open = url, sum, h.metalRentals.OpenURL
	ctx, cancel := h.detachedMedia(ctx)
	defer cancel()
	staged, cleanup, err := stage.Stage(ctx)
	if err == nil {
		row.Size, row.SHA256 = staged.Size, staged.SHA256
		// The file stays locked until the job holds it: the recovery pass can not take it for one that nobody needs.
		err = h.awaitMediaLock(ctx, row.ID, func(ctx context.Context) error { return h.startISO(ctx, u, row, x.ID) })
		if err == nil {
			return staged.File.Close()
		}
	}
	// A file or row that cannot be removed now is left to the recovery pass.
	clean, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if cleanup != nil {
		if cerr := cleanup(clean); cerr != nil {
			slog.Warn("ISO staging cleanup did not finish", "mediaId", row.ID)
			return mediaSourceError(err)
		}
	}
	if derr := h.dropMetalISO(clean, row); derr != nil && !errors.Is(derr, media.ErrNotFound) {
		slog.Warn("ISO staging cleanup did not finish", "mediaId", row.ID, "err", derr)
	}
	if staged.File != nil { // the ISO was good, its installation was refused
		return err
	}
	return mediaSourceError(err)
}

// startISO ties the staged file to the lease and queues its installation, both or neither.
func (h *Handler) startISO(ctx context.Context, u *user.User, row media.Row, leaseID string) error {
	return h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
		if _, err := h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error {
			r.Size, r.SHA256 = row.Size, row.SHA256
			if !slices.Contains(r.StagedFor, leaseID) {
				r.StagedFor = append(r.StagedFor, leaseID)
			}
			return nil
		}); err != nil {
			return err
		}
		created, err := h.metalRentals.Runner.InstallISO(ctx, leaseID, row.ID, u.Sub)
		if err == nil && !created {
			err = errHasISO
		}
		return err
	})
}

func (h *Handler) openStagedISO(row media.Row) (*os.File, error) {
	root, err := h.openStagingVolume(row)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return media.OpenStaged(root, row)
}

// OpenInstallISO opens the media that the job of a rental names.
func (h *Handler) OpenInstallISO(ctx context.Context, projectID, mediaID string) (*os.File, error) {
	if h.mediaRepo == nil || h.metalSite == nil {
		return nil, mediaUnavailable()
	}
	row, err := h.mediaRepo.Get(ctx, h.metalSite.ServiceID, projectID, mediaID)
	if err != nil {
		return nil, err
	}
	return h.openStagedISO(row)
}

// settleStagedFor drops the leases whose installation is over, and with the last one an ISO that was fetched for it. The
// caller holds the media lock, as whoever adds a lease does. A download under way keeps its file locked, so it stays.
func (h *Handler) settleStagedFor(ctx context.Context, row media.Row) (media.Row, error) {
	var used []string
	for _, id := range row.StagedFor {
		if h.metalNetwork == nil {
			return row, media.ErrState // Metal is switched off here: nobody knows
		}
		in, err := h.metalNetwork.ISOInUse(ctx, id, row.ID)
		if err != nil {
			return row, err
		}
		if in {
			used = append(used, id)
		}
	}
	if row.Source == media.MetalSource && len(used) == 0 {
		if row.StagingBytes != 0 {
			root, err := h.openStagingVolume(row)
			if err != nil {
				return row, err
			}
			defer root.Close()
			if err := media.RemoveURLStage(root, row.ID, row.StageInode); err != nil {
				return row, err
			}
		}
		row.StagedFor = nil
		return row, h.dropMetalISO(ctx, row)
	}
	if len(used) == len(row.StagedFor) {
		return row, nil
	}
	return h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error { r.StagedFor = used; return nil })
}

// dropMetalISO ends the reservation of a fetched ISO whose file is gone.
func (h *Handler) dropMetalISO(ctx context.Context, row media.Row) error {
	return h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
		if _, err := h.mediaRepo.Edit(ctx, row.ServiceID, row.ProjectID, row.ID, func(r *media.Row) error {
			if r.Source != media.MetalSource || r.StageInode != row.StageInode {
				return media.ErrState
			}
			r.State, r.StagingBytes, r.StagedFor = media.Deleting, 0, nil
			return nil
		}); err != nil {
			return err
		}
		return h.mediaRepo.Delete(ctx, row.ServiceID, row.ProjectID, row.ID)
	})
}

// bareMetalInstalled is the customer's word that the installer is done, where the installer cannot call for itself.
func (h *Handler) bareMetalInstalled(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project) error {
	x, err := h.isoRental(r.Context(), proj, r)
	if err != nil {
		return err
	}
	if err = h.metalRentals.Runner.FinishISO(r.Context(), x.ID); errors.Is(err, metal.ErrConflict) {
		err = conflict("The installer of this server is not running")
	}
	return h.answerBareMetal(w, r, u, proj, x.ID, "CLOUD_RESOURCE_ACTION", "FINISH_ISO", err == nil, err)
}
