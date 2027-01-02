package project

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// appRow is public to project readers. Keep even sealed material off the cloud row and its history.
type appRow struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	App             string          `json:"app"`
	Version         string          `json:"version"`
	Title           string          `json:"title"`
	Status          string          `json:"status"`
	Step            string          `json:"step"`
	Message         string          `json:"message"`
	NetworkID       string          `json:"networkId"`
	PublicNetworkID string          `json:"publicNetworkId"`
	CloudName       string          `json:"cloudName"`
	Values          map[string]any  `json:"values"`
	Roles           []appRole       `json:"roles"`
	Todo            []dnsnames.Item `json:"todo"`
	Installed       bool            `json:"installed"`
	VPN             *vpnRow         `json:"vpn,omitempty"`
	UpdatedAt       time.Time       `json:"updatedAt"`
}

type appRole struct {
	Name           string       `json:"name"`
	FlavorID       string       `json:"flavorId"`
	DiskGiB        int          `json:"diskGiB"`
	ServerRowID    string       `json:"serverRowId"`
	ServerID       string       `json:"serverId"`
	UUID           string       `json:"uuid"`
	PrivateIP      string       `json:"privateIp"`
	PrivateGateway string       `json:"privateGateway"`
	PublicIP       string       `json:"publicIp"`
	Addresses      []appAddress `json:"addresses,omitempty"`
}

func (r appRole) matchesServer(row *cloud.CloudResource, projectID, serviceID string) bool {
	return resourceOwnedBy(row, projectID) && row.ServiceID == serviceID && row.Type == cloud.TypeServer &&
		row.ID == r.ServerRowID && row.ExternalID == r.ServerID && r.UUID != "" && row.Data["pveUUID"] == r.UUID
}

type appAddress struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
}

type appInstance struct {
	ID               string              `json:"id"`
	ProjectID        string              `json:"projectId"`
	ServiceID        string              `json:"serviceId"`
	RowID            string              `json:"rowId"`
	Bundle           string              `json:"bundle"`
	KeyID            string              `json:"keyId"`
	Form             []byte              `json:"form"`
	Generated        []byte              `json:"generated"`
	Log              []byte              `json:"log,omitempty"`
	OnceGone         []string            `json:"onceGone,omitempty"`
	Applied          *appApplied         `json:"applied,omitempty"` // last working inputs while a change is pending or failed
	Replace          map[string][]string `json:"replace,omitempty"`
	SSHKey           string              `json:"sshKey,omitempty"` // the public key selected at install, also for a replacement server
	By               string              `json:"by"`
	ByName           string              `json:"byName"`
	ByServiceAccount bool                `json:"byServiceAccount,omitempty"`
	Credential       string              `json:"credential,omitempty"`
	Renew            map[string]appRenew `json:"renew,omitempty"`  // one attempt per role
	Opened           bool                `json:"opened,omitempty"` // all roles have their public and project rules
	Run              appRun              `json:"run"`
	VPN              *vpnRuntime         `json:"vpn,omitempty"`
}

type appApplied struct {
	Links []apps.Link `json:"links"`
	// Only apps with certificates need the old bundle and sealed inputs for renewals.
	Bundle    string         `json:"bundle,omitempty"`
	Values    map[string]any `json:"values,omitempty"`
	KeyID     string         `json:"keyId,omitempty"`
	Form      []byte         `json:"form,omitempty"`
	Generated []byte         `json:"generated,omitempty"`
}

type appRenew struct {
	Version CertificateVersion `json:"version"`
	Attempt int                `json:"attempt"`
}

type appRun struct {
	ID      string    `json:"id"`
	JobID   string    `json:"jobId"`
	Reason  string    `json:"reason"`
	Action  string    `json:"action,omitempty"` // empty for the original create
	Fields  []string  `json:"fields,omitempty"` // names only, for the audit event
	Phase   string    `json:"phase"`
	Role    int       `json:"role"`
	Attempt int       `json:"attempt"`
	Since   time.Time `json:"since"`
	HeldAt  time.Time `json:"heldAt,omitzero"`
	BootID  string    `json:"bootId,omitempty"`
	Ready   []string  `json:"ready,omitempty"`

	BusyAt  time.Time     `json:"busyAt,omitzero"`
	BusyFor time.Duration `json:"busyFor,omitempty"` // total server lock time credited to this run

	Reordered    string `json:"reordered,omitempty"`    // current replacement's SERVER row id
	TLSFile      string `json:"tlsFile,omitempty"`      // the chain pushed for Attempt, not the current certificate
	ApplyExit    *int   `json:"applyExit,omitempty"`    // sealed result; only guest cleanup remains
	RetryTimeout bool   `json:"retryTimeout,omitempty"` // this attempt may have timed out during a hold

	VPN *vpnRun `json:"vpn,omitempty"`
}

func (h *Handler) SetApps(ctx context.Context, catalog map[string]*apps.Bundle, db *pgdoc.DB, keys *textcrypt.BlobKeys) error {
	h.SetCertificateWriter("app", CertificateWriter{Deliver: h.appDeliverCertificate})
	h.appCatalog, h.appKeys, h.appHooks, h.appPasses = catalog, keys, map[string]appHook{}, nil
	h.appInstances, h.appBundles, h.appOffer = db.C("app_instance"), db.C("app_bundle"), db.C("app_offer")
	h.mailAddresses, h.mailGrants = db.C("app_mail_address"), db.C("app_mail_grant")
	h.registerMail()
	h.registerVPNTailscale()
	h.registerVPNHeadscale()
	h.appPasses = append(h.appPasses, h.vpnQueueDrift)
	for _, table := range []*pgdoc.Store{h.appInstances, h.appBundles, h.appOffer, h.mailAddresses, h.mailGrants} {
		if err := table.Ensure(ctx); err != nil {
			return err
		}
	}
	return nil
}

// SetAppRuns is wired at startup only when the runner is available.
func (h *Handler) SetAppRuns(on bool) { h.appRuns = on }

func (h *Handler) appOffers(ctx context.Context) (map[string]bool, error) {
	var rows []struct {
		ID string `json:"id"`
	}
	if err := h.appOffer.Find(ctx, pgdoc.M{"enabled": true}, &rows); err != nil {
		return nil, err
	}
	on := make(map[string]bool, len(rows))
	for _, row := range rows {
		on[row.ID] = true
	}
	return on, nil
}

func appOfRow(row *cloud.CloudResource) (*appRow, error) {
	if row == nil || row.Type != cloud.TypeApp {
		return nil, cloud.ErrRowGone
	}
	raw, err := json.Marshal(row.Data["app"])
	if err != nil {
		return nil, err
	}
	var a appRow
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if a.ID == "" || row.ExternalID != "app-"+a.ID {
		return nil, cloud.ErrRowGone
	}
	return &a, nil
}

func setAppRow(row *cloud.CloudResource, a *appRow) error {
	a.UpdatedAt = time.Now().UTC()
	if row.UpdatedAt != nil && row.UpdatedAt.After(a.UpdatedAt) {
		a.UpdatedAt = *row.UpdatedAt
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	row.Data, row.UpdatedAt = map[string]any{"app": data}, &a.UpdatedAt
	return nil
}

func (h *Handler) appLock(ctx context.Context, id string, wait time.Duration) (context.Context, func(), bool, error) {
	return h.sdnLock.HoldWork(ctx, "app-"+id, time.Minute, wait)
}

func (in *appInstance) aad(field string) []byte {
	return []byte("app/" + in.ProjectID + "/" + in.ID + "/" + field)
}

func (h *Handler) appSeal(in *appInstance, form, generated apps.Secrets) error {
	if h.appKeys == nil {
		return errLBCertNoKey
	}
	// All three blobs share keyId. Carry the log forward on a key change.
	if len(in.Log) != 0 && in.KeyID != h.appKeys.ActiveID() {
		log, err := h.appKeys.Open(in.KeyID, in.Log, in.aad("log"))
		if err != nil {
			return err
		}
		if _, in.Log, err = h.appKeys.Seal(log, in.aad("log")); err != nil {
			return err
		}
	}
	seal := func(field string, values apps.Secrets, dst *[]byte) error {
		raw, err := json.Marshal(values)
		if err != nil {
			return err
		}
		in.KeyID, *dst, err = h.appKeys.Seal(raw, in.aad(field))
		return err
	}
	if err := seal("form", form, &in.Form); err != nil {
		return err
	}
	return seal("generated", generated, &in.Generated)
}

func (h *Handler) appOpen(in *appInstance) (form, generated apps.Secrets, err error) {
	if h.appKeys == nil {
		return nil, nil, errLBCertNoKey
	}
	open := func(field string, blob []byte, dst *apps.Secrets) error {
		raw, err := h.appKeys.Open(in.KeyID, blob, in.aad(field))
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, dst)
	}
	if err := open("form", in.Form, &form); err != nil {
		return nil, nil, err
	}
	if err := open("generated", in.Generated, &generated); err != nil {
		return nil, nil, err
	}
	return form, generated, nil
}

// Bundles are immutable. Concurrent first installs share a single archive.
func (h *Handler) appSaveBundle(tc context.Context, b *apps.Bundle) error {
	tx, err := h.appBundles.DB().Tx(tc)
	if err != nil {
		return err
	}
	doc, err := json.Marshal(pgdoc.M{"name": b.Manifest.Name, "version": b.Manifest.Version, "archive": b.Archive})
	if err != nil {
		return err
	}
	_, err = tx.Exec(tc, `INSERT INTO app_bundle (id, doc) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, b.Digest, doc)
	return err
}

func (h *Handler) appBundle(ctx context.Context, in *appInstance) (*apps.Bundle, error) {
	var stored struct {
		Archive []byte `json:"archive"`
	}
	found, err := h.appBundles.Get(ctx, in.Bundle, &stored)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, cloud.ErrRowGone
	}
	b, err := apps.Open(stored.Archive)
	if err != nil || b.Digest != in.Bundle {
		return nil, errors.New("invalid stored app bundle")
	}
	return b, nil
}

func (a *appRow) facts(generated apps.Secrets) apps.Facts {
	f := apps.Facts{ID: a.ID, Values: a.Values, Generated: generated, Roles: map[string]apps.RoleFacts{}}
	for _, r := range a.Roles {
		f.Roles[r.Name] = apps.RoleFacts{PrivateIP: r.PrivateIP, PrivateGateway: r.PrivateGateway, PublicIP: r.PublicIP}
	}
	return f
}

// The caller holds appLock (except on first insert) and saves the row and
// instance in this same transaction. No form data goes into the queue.
func (h *Handler) appQueueRun(tc context.Context, row *cloud.CloudResource, a *appRow, in *appInstance, reason string) error {
	if a.Status == "DELETING" {
		return httpx.NewError(409, 409, "This app is being deleted")
	}
	// The first install checked the offer before ordering its servers. A new
	// run needs it again only to replace a failed create, even after sync
	// has archived the failed row. A repair uses the servers already there.
	for _, role := range a.Roles {
		if row.ID == "" || role.UUID != "" {
			continue
		}
		server, err := h.cloud.FindByID(tc, role.ServerRowID)
		if err != nil {
			return err
		}
		if resourceOwnedBy(server, row.ProjectID) && server.ServiceID == row.ServiceID && server.Type == cloud.TypeServer && !serverCreateFailedRow(server) {
			continue
		}
		es, err := h.esSvc.Get(tc, row.ServiceID)
		if err != nil {
			return err
		}
		if err := requireOffer(es, createOffer[cloud.TypeApp]); err != nil {
			return err
		}
		break
	}
	// The scripts upgrade packages only for "update". The new version is on record since the update was asked for, so
	// every run after one that failed stays an update until it succeeds.
	if in.Run.Reason == "update" && a.Status != "RUNNING" {
		reason = "update"
	}
	run := appRun{ID: pgdoc.NewID(), Reason: reason, Phase: "server", Since: time.Now().UTC()}
	job, err := h.serverJobs.EnqueueTx(tc, durablejobs.AppRun, a.ID+"/"+run.ID, []byte(`{}`), serverJobAttempts)
	if err != nil {
		return err
	}
	run.JobID = job
	in.Run = run
	a.Status, a.Step, a.Message = "INSTALLING", run.Phase, "Waiting for the servers."
	if a.Installed {
		a.Status = "UPDATING"
	}
	return setAppRow(row, a)
}
