package project

// nocloud_pve.go — the NoCloud seed of a Proxmox server: user-data, vendor-data and instance
// metadata (pve/seed.go says why PVE's own drive cannot carry them). A server without any of those
// stays on PVE's drive.
//
// GET /api/v1/nocloud/{token}/{file} serves a URL seed without a session: the guest has no other
// credential. The token is per VM, only its hash is stored, and deleting the server revokes it.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	seedModeURL = "url"
	seedModeISO = "iso"
	// maxUserData matches what clouds commonly accept.
	maxUserData = 64 << 10
	maxMetadata = 64
	// seedOrphanGrace is how long after a create the server's row may still be missing.
	seedOrphanGrace = 5 * time.Minute
)

// ServerSeed is one server's seed (collection pveServerSeed). _id = hash of the URL token, or for an
// ISO seed a random id nothing can be fetched with. UserData is encrypted: it often holds secrets.
type ServerSeed struct {
	ID            string            `json:"id"`
	ServiceID     string            `json:"serviceId"`
	ProjectID     string            `json:"projectId"`
	ServerID      string            `json:"serverId"`
	Node          string            `json:"node"`
	Mode          string            `json:"mode"`
	ISO           string            `json:"iso,omitempty"`
	InstanceID    string            `json:"instanceId"`
	Hostname      string            `json:"hostname"`
	UserData      string            `json:"userData,omitempty"`
	LoginUser     string            `json:"loginUser,omitempty"`
	PasswordHash  string            `json:"passwordHash,omitempty"`
	SSHKeys       string            `json:"sshKeys,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	NetworkConfig string            `json:"networkConfig,omitempty"`
	CreatedAt     *time.Time        `json:"createdAt,omitempty"`
	// Retired sources stay encrypted for cleanup/recovery, but can never seed a
	// future VM reusing this vmid. Explicit deletion may retire without global read.
	Retired bool `json:"retired,omitempty"`
	// The revision read by this request; not persisted. Rebuild changes iid, so
	// a NIC reseed holding an older source cannot overwrite the new generation.
	readInstanceID string
	// The SMBIOS uuid of the VM the seed is for ("" = not checked); not persisted. The number can be another
	// server's once the write has its turn.
	vmUUID string
	// The seed URL while the VM does not point at it yet; not persisted.
	unsetURL string
}

// SeedRepo persists the seeds.
type SeedRepo struct {
	col       *pgdoc.Store
	enc       *textcrypt.Encryptor
	artifacts *pve.SeedArtifactRepo
}

func NewSeedRepo(db *pgdoc.DB, enc *textcrypt.Encryptor) *SeedRepo {
	return &SeedRepo{col: db.C("pveServerSeed"), enc: enc, artifacts: pve.NewSeedArtifactRepo(db)}
}

// SetSeeds wires the server-seed store (nil = user-data is refused).
func (h *Handler) SetSeeds(r *SeedRepo) { h.seeds = r }

func (r *SeedRepo) put(ctx context.Context, s *ServerSeed) error {
	stored := *s
	if s.UserData != "" {
		stored.UserData = r.enc.Encrypt(s.UserData)
	}
	return r.col.Upsert(ctx, s.ID, &stored)
}

func (r *SeedRepo) decrypted(s *ServerSeed) *ServerSeed {
	if s.UserData != "" {
		s.UserData = r.enc.Decrypt(s.UserData)
	}
	return s
}

func (r *SeedRepo) byToken(ctx context.Context, token string) (*ServerSeed, error) {
	var s ServerSeed
	found, err := r.col.Get(ctx, hashSeedToken(token), &s)
	if err != nil || !found {
		return nil, err
	}
	return r.decrypted(&s), nil
}

// ForServer returns the project's seed for a server (nil = it runs on PVE's drive). PVE reuses vmids,
// so a seed left behind by another project's deleted VM can share the service and the vmid: its
// user-data must never reach this VM.
func (r *SeedRepo) ForServer(ctx context.Context, serviceID, projectID, serverID string) (*ServerSeed, error) {
	var s ServerSeed
	found, err := r.col.FindOne(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "serverId": serverID, "retired": pgdoc.M{"$ne": true}}, &s)
	if err != nil || !found {
		return nil, err
	}
	s.readInstanceID = s.InstanceID
	return r.decrypted(&s), nil
}

func hashSeedToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

var seedHostnameDrop = regexp.MustCompile(`[^a-z0-9-]+`)

// seedHostname makes a DNS label out of a server name.
func seedHostname(name string) string {
	h := strings.Trim(seedHostnameDrop.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(h) > 63 {
		h = strings.TrimRight(h[:63], "-")
	}
	if h == "" {
		return "server"
	}
	return h
}

// pveSeedInput is what a server create asks of its seed. The password is only kept as its crypt(3) hash: a create
// that runs as a job stores this.
type pveSeedInput struct {
	Name, UserData, PasswordHash, LoginUser, SSHKeys string
	Metadata                                         map[string]string
}

// seedLoginUserRe is a name useradd takes on every image. It goes into a JSON document, so this is about a create that
// would otherwise boot without its login, not about quoting.
var seedLoginUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// pveSeedMetadata validates a create's instance metadata against the admin's options: an option a
// tenant may not edit is not theirs to set, and a value outside an option's list is refused.
func (h *Handler) pveSeedMetadata(ctx context.Context, serviceID, region string, data map[string]any) (map[string]string, *httpx.HTTPError) {
	raw, _ := data["metadata"].(map[string]any)
	out := map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, httpx.BadRequest("Metadata value of " + k + " must be a string")
		}
		lk := strings.ToLower(k)
		if k == "" || len(k) > 255 || len(s) > 1024 || strings.HasPrefix(lk, "hw:") || strings.HasPrefix(lk, "os_") || strings.HasPrefix(lk, "proxcloud_") {
			return nil, httpx.BadRequest("Metadata key " + k + " is not allowed")
		}
		out[k] = s
	}
	if len(out) > maxMetadata {
		return nil, httpx.BadRequest(fmt.Sprintf("At most %d metadata keys are allowed", maxMetadata))
	}
	if len(out) == 0 || h.metadata == nil {
		return out, nil
	}
	opts, err := h.metadata.AvailableOptions(ctx, serviceID, region)
	if err != nil {
		return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Metadata options are unavailable")
	}
	for _, o := range opts {
		k := strAny(o["key"])
		v, set := out[k]
		if !set {
			continue
		}
		if ed, _ := o["userEditable"].(bool); !ed {
			return nil, httpx.BadRequest("Metadata key " + k + " cannot be set")
		}
		vals, _ := o["options"].([]map[string]any)
		if len(vals) == 0 {
			continue
		}
		allowed := false
		for _, a := range vals {
			allowed = allowed || strAny(a["value"]) == v
		}
		if !allowed {
			return nil, httpx.BadRequest("Metadata value of " + k + " is not one of its options")
		}
	}
	return out, nil
}

// pveNeedsSeed reports whether a server needs a platform seed instead of PVE's drive. PVE's drive sets a password but
// not ssh_pwauth, and a cloud image then refuses that password over ssh, the one place a tenant would type it.
func pveNeedsSeed(es *externalservice.ExternalService, in pveSeedInput) bool {
	return in.UserData != "" || in.PasswordHash != "" || len(in.Metadata) > 0 || es.PVEMetadataSettings().VendorData != ""
}

// pveSeedStep returns the CreateServer hook writing the server's seed before its first boot. static
// says the vnet has no DHCP, so only a CD can bring the guest's address (pve/seed.go). held is called once the seed has
// its time, before the wait for its turn: what is made under the vmid after it can be another create's.
func (h *Handler) pveSeedStep(ps *pve.Service, es *externalservice.ExternalService, proj *Project, in pveSeedInput, static bool, held func()) func(ctx context.Context, node string, vmid int, uuid string) error {
	return func(ctx context.Context, node string, vmid int, uuid string) error {
		iid, err := randomHex(8)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		s := &ServerSeed{
			ServiceID: es.ID, ProjectID: proj.ID, ServerID: strconv.Itoa(vmid), Node: node,
			InstanceID: "iid-" + iid, Hostname: seedHostname(in.Name), UserData: in.UserData, LoginUser: in.LoginUser,
			PasswordHash: in.PasswordHash, SSHKeys: in.SSHKeys, Metadata: in.Metadata, CreatedAt: &now, vmUUID: uuid,
		}
		held()
		settings := es.PVEMetadataSettings()
		base := settings.URL
		if base == "" {
			base = h.apiBaseURL
		}
		s.Mode = seedModeISO
		if !static && base != "" && !settings.ForceISO {
			s.Mode = seedModeURL
		}
		// Not cut half way by a job's stop: the write holds the provider's seed claim, which it removes as it ends. The wait
		// for that claim can be long, so a build that is over by the end of it starts no write. A busy VM gets the same seed,
		// and the same CD, at the next try; the claim is free for other servers meanwhile.
		build := ctx
		ctx = context.WithoutCancel(ctx)
		ps.SeedArtifacts = h.seeds.artifacts
		err = ps.WhenFree(build, node, vmid, uuid, func() error {
			return h.seeds.artifacts.Locked(ctx, es.ID, func(ctx context.Context) error {
				if build.Err() != nil {
					return context.Cause(build)
				}
				if s.ID != "" {
					if err := ps.EndSeedWrites(ctx, s.ID); err != nil {
						return err
					}
				}
				return h.pveWriteSeed(ctx, ps, es, s, strings.TrimRight(base, "/"))
			})
		})
		if errors.Is(err, pve.ErrOtherVM) && s.ID != "" {
			h.pveDropSeeds(ctx, ps, []ServerSeed{*s}, false) // stored before its VM went: it must not pass for the other server's
		}
		return err
	}
}

// pveWriteSeed renders the seed from the VM's current config and delivers it. base is the seed URL's
// base on a first URL seed ("" on a later write: the VM already holds its token).
func (h *Handler) pveWriteSeed(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, s *ServerSeed, base string) error {
	ps.SeedArtifacts = h.seeds.artifacts
	return h.seeds.artifacts.Locked(ctx, es.ID, func(ctx context.Context) error { return h.pveWriteSeedLocked(ctx, ps, es, s, base) })
}

func (h *Handler) pveWriteSeedLocked(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, s *ServerSeed, base string) error {
	var current ServerSeed
	if s.readInstanceID != "" {
		found, err := h.seeds.col.Get(ctx, s.ID, &current)
		if err != nil {
			return err
		}
		if !found || current.Retired || current.InstanceID != s.readInstanceID || current.ISO != s.ISO {
			return fmt.Errorf("seed generation changed during operation; retry")
		}
	}
	vmid, err := strconv.Atoi(s.ServerID)
	if err != nil {
		return fmt.Errorf("seed: bad vmid %q", s.ServerID)
	}
	cfg, err := ps.VMConfigOf(ctx, s.Node, vmid, s.vmUUID)
	if err != nil {
		return err
	}
	unknown, err := h.seeds.artifacts.ServerMutationUnknown(ctx, es.ID, s.ServerID, cfg.UUID())
	if err != nil {
		return err
	}
	if unknown {
		return fmt.Errorf("an earlier write to this server's start-up CD has no known end; check its pending entry in the seed journal (pveSeedArtifact)")
	}
	// A NIC change keeps the instance ID. Retrying it must not replace a
	// matching CD, but a rebuild needs a new seed even on the same network.
	reseed, returned := s.readInstanceID != "" && s.InstanceID == s.readInstanceID, false
	if s.readInstanceID != "" && s.Mode == seedModeISO {
		// VMIDs are reusable, including within one project. The existing source
		// must still be positively bound to this VM, not merely found by vmid.
		bound := false
		for key, raw := range cfg {
			if key != "description" {
				if value, ok := raw.(string); ok && strings.HasPrefix(value, s.ISO+",") {
					bound = true
				}
			}
		}
		if s.ISO == "" || !bound {
			// A restore brings back the CD of its time. The guest's disk is of that instance too, and keeps its ID.
			instance, ours, err := h.seeds.artifacts.Returned(ctx, es.ID, s.ID, s.ISO, cfg)
			if err != nil {
				return err
			}
			if !ours {
				return fmt.Errorf("server seed attachment identity changed; operator reconciliation required")
			}
			if returned = true; reseed && instance != "" {
				s.InstanceID = instance
			}
		}
	}
	dns, err := ps.C.SeedDNS(ctx, s.Node, cfg)
	if err != nil {
		slog.Warn("seed: DNS servers", "node", s.Node, "err", err) // the guest can still reach things by IP
	}
	if s.NetworkConfig, err = pve.RenderNetworkConfig(cfg, dns); err != nil {
		return err
	}
	if reseed && !returned && s.NetworkConfig == current.NetworkConfig {
		return nil
	}
	switch s.Mode {
	case seedModeURL:
		if s.ID == "" {
			token, err := randomHex(32)
			if err != nil {
				return err
			}
			s.ID, s.unsetURL = hashSeedToken(token), base+"/api/v1/nocloud/"+token+"/"
		}
		if err := h.seeds.put(ctx, s); err != nil || s.unsetURL == "" {
			return err
		}
		return ps.SetSeedURL(ctx, s.Node, vmid, s.vmUUID, s.unsetURL)
	default:
		if s.ID == "" {
			if s.ID, err = randomHex(32); err != nil {
				return err
			}
		}
		seed, err := pve.RenderSeed(seedSpec(es, s))
		if err != nil {
			return err
		}
		caps, err := ps.C.DetectStorage(ctx)
		if err != nil {
			return err
		}
		storage := pve.PickSeedStorage(caps, s.Node, es.PVEMetadataSettings().ISOStorage, es.PVEMediaSettings().Storage)
		if storage == "" {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "No ISO storage is available on node "+s.Node+" for the server's user-data")
		}
		// Persist a new generation's encrypted source before upload. For a NIC
		// change the source already exists: keep the old network until the new
		// CD is attached, or a failed upload would look complete on retry.
		if !reseed {
			if err := h.seeds.put(ctx, s); err != nil {
				return err
			}
		}
		volume, err := ps.AttachSeedISO(ctx, s.Node, vmid, storage, seed, pve.SeedArtifact{SeedID: s.ID, ProjectID: s.ProjectID, InstanceID: s.InstanceID, VMUUID: s.vmUUID})
		if err != nil {
			return err
		}
		s.ISO = volume
		return h.seeds.put(ctx, s)
	}
}

func seedSpec(es *externalservice.ExternalService, s *ServerSeed) pve.SeedSpec {
	return pve.SeedSpec{
		InstanceID: s.InstanceID, Hostname: s.Hostname, UserData: s.UserData,
		OperatorVendorData: es.PVEMetadataSettings().VendorData,
		PasswordHash:       s.PasswordHash, LoginUser: s.LoginUser, SSHKeys: s.SSHKeys, Metadata: s.Metadata,
		Network: s.NetworkConfig,
	}
}

// pveReseed re-delivers a server's seed after its NICs changed. Best-effort: it only matters at the
// next boot, and the address itself stays pinned by ipfilter.
func (h *Handler) pveReseed(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID, serverID, node string) {
	if _, err := h.pveSyncNetworkSeed(ctx, ps, es, projectID, serverID, node, ""); err != nil {
		slog.Error("reseed", "server", serverID, "err", err)
	}
}

// pveSyncNetworkSeed reports whether the guest needs to pick up a changed seed.
func (h *Handler) pveSyncNetworkSeed(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, projectID, serverID, node, uuid string) (bool, error) {
	if h.seeds == nil {
		return false, nil
	}
	s, err := h.seeds.ForServer(ctx, es.ID, projectID, serverID)
	if err != nil || s == nil {
		return false, err
	}
	s.Node, s.vmUUID = node, uuid
	before := s.NetworkConfig
	if err := h.pveWriteSeed(ctx, ps, es, s, ""); err != nil {
		return false, err
	}
	return before != s.NetworkConfig, nil
}

// pveReleaseSeed revokes the server's token and removes its CD: of a seed made before the time before, since the vmid may
// be another create's by now.
func (h *Handler) pveReleaseSeed(ctx context.Context, ps *pve.Service, serviceID, serverID string, before time.Time) {
	if h.seeds == nil {
		return
	}
	var rows []ServerSeed
	err := h.seeds.col.Find(ctx, pgdoc.M{"serviceId": serviceID, "serverId": serverID, "createdAt": pgdoc.M{"$lt": before}}, &rows)
	if err == nil {
		h.pveDropSeeds(ctx, ps, rows, false)
	} else {
		slog.Error("release seed", "server", serverID, "err", err)
	}
}

// staleSeed: past the create grace, the seed's VM has no row, or the row is another project's because
// the vmid was reused.
func staleSeed(s *ServerSeed, row *cloud.CloudResource, now time.Time) bool {
	if s.CreatedAt != nil && now.Sub(*s.CreatedAt) <= seedOrphanGrace {
		return false
	}
	return row == nil || row.ProjectID != s.ProjectID
}

// DropStaleSeeds is the sync's cleanup: a VM destroyed outside the portal never runs pveReleaseSeed, and
// its seed would hold its user-data, token and CD forever.
func (h *Handler) DropStaleSeeds(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error {
	if h.seeds == nil {
		return nil
	}
	ps.SeedArtifacts = h.seeds.artifacts
	// Discovery does not hold up writers. Use only the fresh plan under the
	// same advisory lock as writers; a busy provider can wait a sync cycle.
	candidates, stale, _, err := h.staleSeedPlan(ctx, ps, es.ID)
	if err != nil || len(candidates)+len(stale) == 0 {
		return err
	}
	return ps.SeedArtifacts.TryCleanup(ctx, es.ID, func(ctx context.Context) error {
		candidates, stale, checkUUID, err := h.staleSeedPlan(ctx, ps, es.ID)
		if err != nil {
			return err
		}
		return ps.SweepSeedVolumes(ctx, candidates, func(a *pve.SeedArtifact) error {
			// A later read or removal can fail. Stop offering this source for
			// rebuild as soon as its own scan succeeds, without touching ciphertext.
			for _, s := range checkUUID {
				if s.ISO != a.Volume {
					continue
				}
				if _, err := h.seeds.col.SetByID(ctx, s.ID, pgdoc.M{"retired": true}, nil); err != nil {
					return err
				}
				stale = append(stale, s)
				break
			}
			return nil
		}, func(ctx context.Context) {
			h.pveDropSeeds(ctx, ps, stale, true)
		})
	})
}

func (h *Handler) staleSeedPlan(ctx context.Context, ps *pve.Service, serviceID string) (candidates []pve.SeedArtifact, stale, checkUUID []ServerSeed, err error) {
	var rows []ServerSeed
	if err := h.seeds.col.Find(ctx, pgdoc.M{"serviceId": serviceID}, &rows); err != nil {
		return nil, nil, nil, err
	}
	var active []string
	for _, s := range rows {
		if !s.Retired && s.Mode == seedModeISO && s.ISO != "" {
			active = append(active, s.ISO)
		}
	}
	artifacts, err := ps.SeedArtifacts.Pending(ctx, serviceID, active...)
	if err != nil {
		return nil, nil, nil, err
	}
	byVolume := make(map[string]*pve.SeedArtifact, len(artifacts))
	for i := range artifacts {
		byVolume[artifacts[i].Volume] = &artifacts[i]
	}
	now := time.Now().UTC()
	for _, s := range rows {
		if s.Retired {
			stale = append(stale, s)
			continue
		}
		if !staleSeed(&s, nil, now) { // still in the create grace
			continue
		}
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, serviceID, s.ServerID)
		if err != nil {
			return nil, nil, nil, err
		}
		a := byVolume[s.ISO]
		if s.Mode == seedModeISO && a != nil && a.SeedID == s.ID && a.ServerID == s.ServerID && a.ProjectID == s.ProjectID && a.InstanceID == s.InstanceID && a.GoneCandidate(row) {
			checkUUID = append(checkUUID, s)
			continue
		}
		// URL and legacy sources still require the separate reader and an unused number.
		if ps.SeedReader == nil || !staleSeed(&s, row, now) {
			continue
		}
		exists, err := ps.SeedReader.SeedVMExists(ctx, s.ServerID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !exists {
			stale = append(stale, s)
		}
	}
	return seedCleanupCandidates(artifacts, rows, append(stale, checkUUID...)), stale, checkUUID, nil
}

// seedCleanupCandidates leaves out the artifact a server the portal still has is seeded from: the current CD of a seed
// row that is neither retired nor stale. It is attached and in use, not a cleanup backlog, and asking for its deletion
// at every sync only marks it pending and logs a warning for a healthy server (F51).
func seedCleanupCandidates(artifacts []pve.SeedArtifact, rows, stale []ServerSeed) []pve.SeedArtifact {
	gone := map[string]bool{}
	for i := range stale {
		gone[stale[i].ID] = true
	}
	live := map[string]bool{}
	for i := range rows {
		if !rows[i].Retired && !gone[rows[i].ID] && rows[i].ISO != "" {
			live[rows[i].ISO] = true
		}
	}
	var out []pve.SeedArtifact
	for _, a := range artifacts {
		if !live[a.Volume] {
			out = append(out, a)
		}
	}
	return out
}

// pveReleaseProjectSeeds is the project-teardown variant.
func (h *Handler) pveReleaseProjectSeeds(ctx context.Context, ps *pve.Service, serviceID, projectID string) error {
	if h.seeds == nil {
		return nil
	}
	var rows []ServerSeed
	if err := h.seeds.col.Find(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID}, &rows); err != nil {
		return err
	}
	h.pveDropSeeds(ctx, ps, rows, false)
	return nil
}

func (h *Handler) pveDropSeeds(ctx context.Context, ps *pve.Service, rows []ServerSeed, syncing bool) {
	ps.SeedArtifacts = h.seeds.artifacts
	for _, seed := range rows {
		drop := func(ctx context.Context) error {
			// Re-read under the same lock as writers: never retire a seed that a
			// concurrent rebuild/reseed replaced since this candidate was listed.
			var s ServerSeed
			found, err := h.seeds.col.Get(ctx, seed.ID, &s)
			if err != nil || !found {
				return err
			}
			if s.InstanceID != seed.InstanceID || s.ISO != seed.ISO {
				return nil
			}
			// Preserve ciphertext verbatim. Calling put here would encrypt an
			// already encrypted source, making an eventual recovery unreadable.
			if !s.Retired {
				if _, err := h.seeds.col.SetByID(ctx, s.ID, pgdoc.M{"retired": true}, nil); err != nil {
					return err
				}
			}
			artifacts, err := h.seeds.artifacts.ForSeed(ctx, ps.ServiceID, s.ID)
			if err != nil {
				return err
			}
			seen := map[string]bool{}
			var pending error
			for _, a := range artifacts {
				seen[a.Volume] = true
				// DropStaleSeeds owns the sync's removal budget. Keep the
				// source until every generation has passed the ownership gate.
				if syncing {
					if a.State != "deleted" && a.State != "emptied" {
						return nil
					}
					continue
				}
				if err := ps.DeleteSeedVolume(ctx, a.Node, a.Volume); err != nil {
					pending = err
				}
			}
			if s.ISO != "" && !seen[s.ISO] {
				return fmt.Errorf("%w: no matching journal entry for this seed", pve.ErrSeedCleanupPending)
			}
			if pending != nil {
				return pending
			}
			_, err = h.seeds.col.DeleteByID(ctx, s.ID)
			return err
		}
		var err error
		if syncing {
			err = drop(ctx) // the scheduled pass holds the lock, or the claim after a removal
		} else {
			err = h.seeds.artifacts.Locked(ctx, ps.ServiceID, drop)
		}
		if err != nil {
			slog.Warn("seed cleanup pending; encrypted source retained", "server", seed.ServerID, "reason", err)
		}
	}
}

// nocloudFile serves one file of a URL seed. cloud-init needs a 200 for meta-data and user-data; a
// 404 on the optional two means "none".
func (h *Handler) nocloudFile(w http.ResponseWriter, r *http.Request) {
	if h.seeds == nil {
		h.fail(w, httpx.NotFound("Not found"))
		return
	}
	s, err := h.seeds.byToken(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if s == nil || s.Retired || s.Mode != seedModeURL {
		h.fail(w, httpx.NotFound("Not found"))
		return
	}
	// A server deleted outside the portal: the sync archived its row, so its token is dead. The grace
	// covers a first boot racing the create's own insert.
	if s.CreatedAt != nil && time.Since(*s.CreatedAt) > seedOrphanGrace {
		if row, err := h.cloud.FindByServiceIDAndExternalID(r.Context(), s.ServiceID, s.ServerID); err == nil && staleSeed(s, row, time.Now().UTC()) {
			// Refuse delivery on cache mismatch, but do not destroy the encrypted
			// source: only the complete live-view cleanup can prove it stale.
			h.fail(w, httpx.NotFound("Not found"))
			return
		}
	}
	es, err := h.esSvc.Get(r.Context(), s.ServiceID)
	if err != nil || es == nil {
		h.fail(w, httpx.NotFound("Not found"))
		return
	}
	seed, err := pve.RenderSeed(seedSpec(es, s))
	if err != nil {
		h.fail(w, err)
		return
	}
	body, ok := seed.Files()[chi.URLParam(r, "file")]
	if !ok {
		h.fail(w, httpx.NotFound("Not found"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(body))
}
