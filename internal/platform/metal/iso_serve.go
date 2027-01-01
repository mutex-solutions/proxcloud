package metal

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// ISO serves the media of an installation to the engine and the BMC, and takes the installer's word that it is done.
// Both URLs carry a token of 256 bits that is derived from the lease, so none is stored and a restart changes nothing.
type ISO struct {
	origin, api string // where the engine and the BMCs, and where customers reach this API
	key         []byte
	open        func(ctx context.Context, projectID, mediaID string) (*os.File, error)
}

const (
	isoPath       = "/api/v1/metal/iso/"
	installedPath = "/api/v1/metal/installed/"
)

func NewISO(origin, api, platformKey string, open func(ctx context.Context, projectID, mediaID string) (*os.File, error)) (*ISO, error) {
	if origin == "" || api == "" || platformKey == "" {
		return nil, errors.New("installations from an ISO need rental.isoBaseURL, the public URL of the API and an encryption key")
	}
	return &ISO{origin: strings.TrimSuffix(origin, "/"), api: strings.TrimSuffix(api, "/"), key: urlKey(platformKey, "proxcloud/metal-iso/v1"), open: open}, nil
}

func urlKey(platformKey, label string) []byte {
	m := hmac.New(sha256.New, []byte(platformKey))
	m.Write([]byte(label))
	return m.Sum(nil)
}

func urlToken(key []byte, a, b string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(a + "\x00" + b))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (i *ISO) token(use, leaseID string) string { return urlToken(i.key, use, leaseID) }

// mediaURL ends like a file name: some BMCs take nothing else for a CD.
func (i *ISO) mediaURL(leaseID string) string {
	return i.origin + isoPath + i.token("media", leaseID) + ".iso"
}

// FinishURL is what the installer of the lease posts to, once, when it is done.
func (i *ISO) FinishURL(leaseID string) string {
	return i.api + installedPath + i.token("installed", leaseID)
}

type isoJob struct {
	lease, project, media string
	generation            int64
}

// isoJob finds the installation that a token is for, while its job is in one of the steps. There are at most as many as
// the site has agent addresses.
func (r *Maintainer) isoJob(ctx context.Context, use, token string, steps []string) (isoJob, error) {
	if r.ISO == nil || len(token) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return isoJob{}, ErrNotFound
	}
	rows, err := r.Store.db.Pool.Query(ctx, `SELECT l.id,l.project_id,h.work->>'iso',h.generation FROM metal_maintenance h JOIN metal_leases l ON l.id=h.lease_id
WHERE h.site=$1 AND h.ended_at IS NULL AND h.work->>'iso' IS NOT NULL AND h.progress->>'step'=ANY($2) AND l.assignment_state=$3`, r.Wiring.Site, steps, HandoverVerified)
	if err != nil {
		return isoJob{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var j isoJob
		if err := rows.Scan(&j.lease, &j.project, &j.media, &j.generation); err != nil {
			return isoJob{}, err
		}
		if hmac.Equal([]byte(token), []byte(r.ISO.token(use, j.lease))) {
			return j, nil
		}
	}
	if err := rows.Err(); err != nil {
		return isoJob{}, err
	}
	return isoJob{}, ErrNotFound
}

// There is at most one active host per provider. Read the answer inputs and the
// generation together so that an old token can never serve a new installation.
func (r *Maintainer) hostISO(ctx context.Context, token string) (io.ReadSeekCloser, error) {
	if r.Hosts == nil || r.HostMedia == nil {
		return nil, ErrNotFound
	}
	var id string
	var generation int64
	var in HostInstall
	err := r.Store.db.Pool.QueryRow(ctx, `SELECT h.machine_id,j.generation,h.node,h.address,m.identity->>'data_mac',h.approval->>'root_disk',h.root_hash
FROM metal_hosts h JOIN metal_machines m ON m.id=h.machine_id JOIN metal_maintenance j ON j.machine_id=h.machine_id
WHERE h.service_id=$1 AND h.state='installing' AND j.site=$2 AND j.ended_at IS NULL AND j.progress->>'step'=ANY($3)`,
		r.Wiring.ServiceID, r.Wiring.Site, []string{stepHostInstallInsert, stepHostInstallBoot, stepHostInstallRun}).Scan(
		&id, &generation, &in.Node, &in.Address, &in.MAC, &in.Disk, &in.RootHash)
	if err != nil {
		return nil, rowError(err)
	}
	if !r.HostMedia.Match(token, id, generation) {
		return nil, ErrNotFound
	}
	answer, err := r.HostMedia.Answer(ctx, in)
	if err != nil {
		return nil, err
	}
	return r.HostMedia.Open(answer)
}

// ServeISO answers GET and HEAD, also for a range, from the moment the engine is asked to insert the ISO until the
// machine is off again. Any other token is not found.
func (r *Maintainer) ServeISO(w http.ResponseWriter, q *http.Request) {
	token, ok := strings.CutSuffix(chi.URLParam(q, "token"), ".iso")
	if !ok || len(token) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		http.NotFound(w, q)
		return
	}
	f, err := r.hostISO(q.Context(), token)
	var j isoJob
	if errors.Is(err, ErrNotFound) {
		j, err = r.isoJob(q.Context(), "media", token, servingISO)
		if errors.Is(err, ErrNotFound) {
			http.NotFound(w, q)
			return
		}
		if err == nil {
			f, err = r.ISO.open(q.Context(), j.project, j.media)
		}
	}
	if err != nil {
		r.Log.Warn("the ISO of a metal installation cannot be served", "lease", j.lease, "err", err)
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, q, "", time.Time{}, f)
}

// ISOInstalled takes the call of the installer. A repeat before the job went on changes nothing, later it is not found.
func (r *Maintainer) ISOInstalled(w http.ResponseWriter, q *http.Request) {
	j, err := r.isoJob(q.Context(), "installed", chi.URLParam(q, "token"), runningISO)
	if err == nil {
		err = r.FinishISO(q.Context(), j.lease)
	}
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrConflict):
		http.NotFound(w, q)
	case err != nil:
		r.Log.Warn("the end of a metal installation was not recorded", "err", err)
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// FinishISO records that the installer of the lease is done, by its own call or by its customer's word.
func (r *Maintainer) FinishISO(ctx context.Context, leaseID string) error {
	tag, err := r.Store.db.Pool.Exec(ctx, `UPDATE metal_maintenance SET iso_finished_at=coalesce(iso_finished_at,clock_timestamp())
WHERE lease_id=$1 AND ended_at IS NULL AND progress->>'step'=ANY($2)`, leaseID, runningISO)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}
