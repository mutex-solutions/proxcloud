package truenas

// share.go = the file share product: one dataset with a refquota plus one NFS or SMB share per tenant share.
// The dataset id is <parent>/<projectId>-<name>; the proxcloud:project property is what proves ownership.
//
// Access is per project: the export (NFS `networks`, SMB `hostsallow`) lists the project's addresses the caller
// passes in. An empty list would mean "everyone" to TrueNAS, so it becomes localhost.
//
// NFS squashes root: a client's root is nobody on the NAS, so one stale address on an export is not root on the
// dataset. The dataset is 777 so unprivileged clients can still write.
//
// Service account: SHARING_ADMIN covers datasets and shares (lab-checked on 25.10.8, including
// pool.dataset.create). Creating the per-share SMB user also needs ACCOUNT_WRITE.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const (
	ProtocolNFS = "NFS"
	ProtocolSMB = "SMB"

	projectProp = "proxcloud:project"
	protoProp   = "proxcloud:protocol"
	smbUserProp = "proxcloud:smbuser"

	// MaxShareGiB caps a share at 1 PiB, far below where sizeGiB<<30 wraps int64 (a refquota of 0 means no quota).
	MaxShareGiB = 1 << 20
)

// ErrShare is a request the NAS or the rules refuse; the message is safe to show.
var ErrShare = errors.New("share")

var (
	errNoList     = errors.New("truenas: the NAS answered a query without a list")
	errNoExportID = errors.New("truenas: the NAS listed the export of a share without its id")
	errNoPath     = errors.New("truenas: the NAS listed an export without its path, which may be that of a share without one")
)

func sharef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrShare, fmt.Sprintf(format, a...))
}

var shareNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,30}[a-z0-9]$`)

// Service is the share surface of one NAS.
type Service struct {
	C      *Client
	Parent string // parent dataset, e.g. tank/shares
	Host   string // the address clients mount from
	// SNATSources are the addresses a NAT on the way to the NAS rewrites tenants to, kept on every export. Every
	// tenant behind such an address passes the NAS's address check on every share. Empty on a site without one.
	SNATSources []string
}

// Share is one tenant share. Password is set only by create and password reset.
type Share struct {
	Name, Protocol, Dataset string
	SizeBytes, UsedBytes    int64
	Networks                []string
	ShareID                 int
	Username, Password      string
	// MapsRoot marks an NFS export that gives a client's root an identity on the NAS. Portal exports squash
	// root; older ones do not until SetAccess brings them in line.
	MapsRoot bool
}

func (s *Service) datasetFor(projectID, name string) string {
	return s.Parent + "/" + projectID + "-" + name
}

// MountPath is the export path of a dataset.
func MountPath(dataset string) string { return "/mnt/" + dataset }

// smbName is the share's SMB name: unique per NAS, and free of the characters SMB dislikes.
func smbName(projectID, name string) string {
	return "pc" + projectID[max(0, len(projectID)-8):] + "-" + name
}

// smbUser is the share's account name, unique per project + share within the NAS-wide 32 characters. It is stamped on
// the dataset, which is what later calls read it from.
func smbUser(projectID, name string) string {
	sum := sha256.Sum256([]byte(projectID + "/" + name))
	return "pcs" + hex.EncodeToString(sum[:12])
}

// legacySMBUser is the name of a share made before smbUser hashed: a truncated one that two shares could share.
func legacySMBUser(projectID, name string) string {
	u := "pcs" + projectID[max(0, len(projectID)-8):] + "-" + name
	return u[:min(len(u), 32)]
}

// smbUserFullName marks an account as this share's, so a delete cannot remove another share's user.
func smbUserFullName(name string) string { return "ProxCloud share " + name }

// SameExport reports whether an export already lists exactly these networks (as exportList would write them).
func (s *Service) SameExport(current, networks []string) bool {
	a, b := slices.Clone(current), s.exportList(networks)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// exportList is what an export carries: the given networks, then the site's NAT addresses. A caller taking an address
// off the list cannot take a NAT address off with it.
func (s *Service) exportList(networks []string) []string {
	out := slices.Clone(networks)
	for _, a := range s.SNATSources {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return []string{"127.0.0.1/32"}
	}
	return out
}

type dsValue struct {
	Parsed  any    `json:"parsed"`
	Raw     string `json:"rawvalue"`
	Source  string `json:"source"`
	Display string `json:"value"`
}

func (v dsValue) bytes() int64 {
	var n int64
	_, _ = fmt.Sscan(v.Raw, &n)
	return n
}

type dataset struct {
	ID        string             `json:"id"`
	RefQuota  dsValue            `json:"refquota"`
	Used      dsValue            `json:"used"`
	Available dsValue            `json:"available"`
	Props     map[string]dsValue `json:"user_properties"`
}

type nfsRow struct {
	ID           int      `json:"id"`
	Path         string   `json:"path"`
	Networks     []string `json:"networks"`
	MaprootUser  string   `json:"maproot_user"`
	MaprootGroup string   `json:"maproot_group"`
}

type smbRow struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Options struct {
		HostsAllow []string `json:"hostsallow"`
	} `json:"options"`
}

// Create makes the dataset, the share and, for SMB, a user with a generated password.
func (s *Service) Create(ctx context.Context, projectID, name, protocol string, sizeGiB int, networks []string) (*Share, error) {
	if !shareNameRe.MatchString(name) {
		return nil, sharef("name must be 3-32 lowercase letters, digits and hyphens, not starting or ending with a hyphen")
	}
	if protocol != ProtocolNFS && protocol != ProtocolSMB {
		return nil, sharef("protocol must be NFS or SMB")
	}
	if sizeGiB <= 0 {
		return nil, sharef("size must be at least 1 GB")
	}
	if sizeGiB > MaxShareGiB {
		return nil, sharef("size must be at most %d GB", MaxShareGiB)
	}
	size := int64(sizeGiB) << 30
	parent, err := s.parent(ctx)
	if err != nil {
		return nil, err
	}
	if size > parent.Available.bytes() {
		return nil, sharef("the NAS has only %s free", parent.Available.Display)
	}
	id := s.datasetFor(projectID, name)
	props := []map[string]string{{"key": projectProp, "value": projectID}, {"key": protoProp, "value": protocol}}
	if protocol == ProtocolSMB {
		props = append(props, map[string]string{"key": smbUserProp, "value": smbUser(projectID, name)})
	}
	err = s.C.Call(ctx, "pool.dataset.create", []any{map[string]any{
		"name": id, "refquota": size, "share_type": "GENERIC", "user_properties": props,
	}}, nil)
	if err != nil {
		var re *RPCError
		if errors.As(err, &re) && strings.Contains(re.Error(), "already exists") {
			return nil, sharef("a share named %s already exists", name)
		}
		return nil, err
	}
	sh := &Share{Name: name, Protocol: protocol, Dataset: id, SizeBytes: size, Networks: s.exportList(networks)}
	if err := s.export(ctx, projectID, sh); err != nil {
		// A dataset nobody can reach is no share: remove what was made, also when the caller is gone.
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if derr := s.Delete(undo, projectID, id); derr != nil {
			slog.Warn("truenas: dataset left after a failed create", "dataset", id, "err", derr)
		}
		return nil, err
	}
	return sh, nil
}

// find reads one dataset by its exact id, nil when the NAS does not show it.
func (s *Service) find(ctx context.Context, id string) (*dataset, error) {
	var rows []dataset
	if err := s.C.Call(ctx, "pool.dataset.query", []any{[][]any{{"id", "=", id}}, map[string]any{"select": []string{"id", "available"}}}, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errNoList
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// parent reads the parent dataset. While its pool is not imported the NAS answers, and lists neither it nor a share.
func (s *Service) parent(ctx context.Context) (*dataset, error) {
	d, err := s.find(ctx, s.Parent)
	if err == nil && d == nil {
		err = fmt.Errorf("truenas: parent dataset %s not found", s.Parent)
	}
	return d, err
}

// Gone is nil when the NAS has no dataset id, which is what a share that List leaves out has to show before its row or an
// address of its export goes. The parent is read last: a pool that went away hides both.
func (s *Service) Gone(ctx context.Context, id string) error {
	d, err := s.find(ctx, id)
	if err != nil {
		return err
	}
	if d != nil {
		return sharef("the NAS has the data of this share but does not list it as a share of this project; ask the operator to check the dataset")
	}
	_, err = s.parent(ctx)
	return err
}

func (s *Service) export(ctx context.Context, projectID string, sh *Share) error {
	path := MountPath(sh.Dataset)
	if sh.Protocol == ProtocolNFS {
		var job int
		if err := s.C.Call(ctx, "filesystem.setperm", []any{map[string]any{"path": path, "mode": "777"}}, &job); err != nil {
			return err
		}
		if err := s.waitJob(ctx, job); err != nil {
			return err
		}
		var row nfsRow
		if err := s.C.Call(ctx, "sharing.nfs.create", []any{map[string]any{"path": path, "networks": sh.Networks}}, &row); err != nil {
			return err
		}
		sh.ShareID = row.ID
		return nil
	}
	password, err := newPassword()
	if err != nil {
		return err
	}
	user := smbUser(projectID, sh.Name)
	var uid struct {
		ID  int `json:"id"`
		UID int `json:"uid"`
	}
	if err := s.C.Call(ctx, "user.create", []any{map[string]any{
		"username": user, "full_name": smbUserFullName(sh.Name), "group_create": true,
		"password": password, "smb": true, "home": "/var/empty", "shell": "/usr/sbin/nologin",
	}}, &uid); err != nil {
		return err
	}
	var job int
	if err := s.C.Call(ctx, "filesystem.setperm", []any{map[string]any{"path": path, "uid": uid.UID, "mode": "770"}}, &job); err != nil {
		return err
	}
	if err := s.waitJob(ctx, job); err != nil {
		return err
	}
	var row smbRow
	if err := s.C.Call(ctx, "sharing.smb.create", []any{map[string]any{
		"name": smbName(projectID, sh.Name), "path": path, "purpose": "DEFAULT_SHARE",
		"options": map[string]any{"hostsallow": sh.Networks},
	}}, &row); err != nil {
		return err
	}
	sh.ShareID, sh.Username, sh.Password = row.ID, user, password
	return nil
}

func newPassword() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Service) waitJob(ctx context.Context, id int) error {
	for range 60 {
		var jobs []struct {
			State string `json:"state"`
			Error string `json:"error"`
		}
		if err := s.C.Call(ctx, "core.get_jobs", []any{[][]any{{"id", "=", id}}}, &jobs); err != nil {
			return err
		}
		if len(jobs) == 1 {
			switch jobs[0].State {
			case "SUCCESS":
				return nil
			case "FAILED", "ABORTED":
				return fmt.Errorf("truenas: job %d: %s", id, jobs[0].Error)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("truenas: job %d still running", id)
}

// List returns the project's shares with their usage. An error is an error, never "no shares": a NAS that does not show
// the parent dataset, or answers without a list, says nothing about the shares. A share has ShareID 0 only when no
// export has its path and every export shows one.
func (s *Service) List(ctx context.Context, projectID string) ([]Share, error) {
	if _, err := s.parent(ctx); err != nil { // first: a pool imported between the two reads then shows its shares
		return nil, err
	}
	var rows []dataset
	prefix := s.Parent + "/" + projectID + "-"
	if err := s.C.Call(ctx, "pool.dataset.query", []any{[][]any{{"id", "^", prefix}}, map[string]any{
		"select": []string{"id", "refquota", "used", "user_properties"},
	}}, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errNoList
	}
	out := []Share{}
	if len(rows) == 0 {
		_, err := s.parent(ctx) // again: the pool may have gone away since
		return out, err
	}
	var nfs []nfsRow
	if err := s.C.Call(ctx, "sharing.nfs.query", []any{}, &nfs); err != nil {
		return nil, err
	}
	var smb []smbRow
	if err := s.C.Call(ctx, "sharing.smb.query", []any{}, &smb); err != nil {
		return nil, err
	}
	if nfs == nil || smb == nil {
		return nil, errNoList
	}
	noPath := slices.ContainsFunc(nfs, func(n nfsRow) bool { return n.Path == "" }) ||
		slices.ContainsFunc(smb, func(n smbRow) bool { return n.Path == "" })
	for _, d := range rows {
		if d.Props[projectProp].Raw != projectID {
			continue
		}
		sh := Share{
			Name: strings.TrimPrefix(d.ID, prefix), Dataset: d.ID, Protocol: d.Props[protoProp].Raw,
			SizeBytes: d.RefQuota.bytes(), UsedBytes: d.Used.bytes(),
		}
		for _, n := range nfs {
			if n.Path == MountPath(d.ID) {
				if n.ID <= 0 {
					return nil, errNoExportID
				}
				sh.ShareID, sh.Networks = n.ID, n.Networks
				sh.MapsRoot = n.MaprootUser != "" || n.MaprootGroup != ""
			}
		}
		for _, n := range smb {
			if n.Path == MountPath(d.ID) {
				if n.ID <= 0 {
					return nil, errNoExportID
				}
				sh.ShareID, sh.Networks = n.ID, n.Options.HostsAllow
				sh.Username = d.Props[smbUserProp].Raw
				if sh.Username == "" {
					sh.Username = legacySMBUser(projectID, sh.Name)
				}
			}
		}
		if sh.ShareID == 0 && noPath {
			return nil, errNoPath
		}
		out = append(out, sh)
	}
	return out, nil
}

// Get reads one share, refusing a dataset this project does not own.
func (s *Service) Get(ctx context.Context, projectID, id string) (*Share, error) {
	list, err := s.List(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Dataset == id {
			return &list[i], nil
		}
	}
	return nil, sharef("share not found")
}

// Resize sets the refquota. ZFS would accept a quota below usage and freeze the dataset, so that is refused here.
func (s *Service) Resize(ctx context.Context, projectID, id string, sizeGiB int) (*Share, error) {
	if sizeGiB > MaxShareGiB {
		return nil, sharef("size must be at most %d GB", MaxShareGiB)
	}
	sh, err := s.Get(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	size := int64(sizeGiB) << 30
	if sizeGiB <= 0 || size < sh.UsedBytes {
		return nil, sharef("the share uses %d bytes; choose a larger size", sh.UsedBytes)
	}
	if err := s.C.Call(ctx, "pool.dataset.update", []any{id, map[string]any{"refquota": size}}, nil); err != nil {
		return nil, err
	}
	sh.SizeBytes = size
	return sh, nil
}

// SetAccess replaces the addresses allowed on the share's export, and squashes root on an NFS export that
// still maps it. A client's root is about to lose its way into a root-owned dataset, so the top directory
// opens first, as for a new share. Not recursively: files root already wrote keep their owner and mode,
// and a tenant's own modes are not ours to rewrite.
func (s *Service) SetAccess(ctx context.Context, projectID, id string, networks []string) error {
	sh, err := s.Get(ctx, projectID, id)
	if err != nil {
		return err
	}
	if sh.ShareID == 0 {
		return sharef("the share has no export")
	}
	if sh.Protocol == ProtocolNFS {
		if sh.MapsRoot {
			var job int
			if err := s.C.Call(ctx, "filesystem.setperm", []any{map[string]any{"path": MountPath(sh.Dataset), "mode": "777"}}, &job); err != nil {
				return err
			}
			if err := s.waitJob(ctx, job); err != nil {
				return err
			}
		}
		return s.C.Call(ctx, "sharing.nfs.update", []any{sh.ShareID, map[string]any{"networks": s.exportList(networks), "maproot_user": nil, "maproot_group": nil}}, nil)
	}
	return s.C.Call(ctx, "sharing.smb.update", []any{sh.ShareID, map[string]any{"purpose": "DEFAULT_SHARE", "options": map[string]any{"hostsallow": s.exportList(networks)}}}, nil)
}

// ResetPassword issues a new password for an SMB share's user.
func (s *Service) ResetPassword(ctx context.Context, projectID, id string) (string, error) {
	sh, err := s.Get(ctx, projectID, id)
	if err != nil {
		return "", err
	}
	if sh.Protocol != ProtocolSMB {
		return "", sharef("only SMB shares have a password")
	}
	userID, err := s.userID(ctx, sh)
	if err != nil {
		return "", err
	}
	if userID == 0 {
		return "", sharef("the share has no user")
	}
	password, err := newPassword()
	if err != nil {
		return "", err
	}
	if err := s.C.Call(ctx, "user.update", []any{userID, map[string]any{"password": password}}, nil); err != nil {
		return "", err
	}
	return password, nil
}

// userID finds the share's own account (0 = none). A legacy truncated name can belong to another share, and that
// account is not this share's to change or delete.
func (s *Service) userID(ctx context.Context, sh *Share) (int, error) {
	var users []struct {
		ID       int    `json:"id"`
		FullName string `json:"full_name"`
	}
	if err := s.C.Call(ctx, "user.query", []any{[][]any{{"username", "=", sh.Username}}, map[string]any{"select": []string{"id", "full_name"}}}, &users); err != nil {
		return 0, err
	}
	if len(users) == 0 || users[0].FullName != smbUserFullName(sh.Name) {
		return 0, nil
	}
	return users[0].ID, nil
}

// DeleteByName is Delete for a caller that knows the share by name, a cluster's dataset.
func (s *Service) DeleteByName(ctx context.Context, projectID, name string) error {
	return s.Delete(ctx, projectID, s.datasetFor(projectID, name))
}

// Delete removes the share, its SMB user and the dataset with its data. A share already gone is a no-op, and one that the
// list left out is gone only when the NAS has no dataset of that id.
func (s *Service) Delete(ctx context.Context, projectID, id string) error {
	if !strings.HasPrefix(id, s.Parent+"/"+projectID+"-") {
		return sharef("share not found")
	}
	sh, err := s.Get(ctx, projectID, id)
	if errors.Is(err, ErrShare) {
		return s.Gone(ctx, id)
	}
	if err != nil {
		return err
	}
	if sh.ShareID != 0 {
		method := "sharing.nfs.delete"
		if sh.Protocol == ProtocolSMB {
			method = "sharing.smb.delete"
		}
		if err := s.C.Call(ctx, method, []any{sh.ShareID}, nil); err != nil {
			return err
		}
	}
	if sh.Protocol == ProtocolSMB {
		if sh.Username == "" { // the export never got made: the name the dataset was stamped with
			sh.Username = smbUser(projectID, sh.Name)
		}
		userID, err := s.userID(ctx, sh)
		if err != nil {
			return err
		}
		if userID != 0 {
			if err := s.C.Call(ctx, "user.delete", []any{userID, map[string]any{"delete_group": true}}, nil); err != nil {
				return err
			}
		}
	}
	return s.C.Call(ctx, "pool.dataset.delete", []any{id, map[string]any{"recursive": true, "force": true}}, nil)
}

// StatusError is the status of a share without an export, which a create that was cut off leaves. No client can mount
// it, so it is not billed and lists no address. It can be deleted.
const StatusError = "error"

// ShareData is the cache row payload.
func (s *Service) ShareData(projectID string, sh *Share) map[string]any {
	status := "available"
	if sh.ShareID == 0 {
		status = StatusError
	}
	mount := fmt.Sprintf("mount -t nfs %s:%s /mnt/%s", s.Host, MountPath(sh.Dataset), sh.Name)
	if sh.Protocol == ProtocolSMB {
		mount = fmt.Sprintf(`mount -t cifs //%s/%s /mnt/%s -o username=%s`, s.Host, smbName(projectID, sh.Name), sh.Name, sh.Username)
	}
	return map[string]any{"share": map[string]any{
		"name": sh.Name, "protocol": sh.Protocol, "dataset": sh.Dataset, "status": status,
		"sizeBytes": sh.SizeBytes, "usedBytes": sh.UsedBytes, "networks": sh.Networks,
		"username": sh.Username, "server": s.Host, "mount": mount, "sharedNat": s.SNATSources,
	}}
}

// --- sync ---

// ShareSyncProvider lists a project's shares for the periodic sync (providers.Provider + ProjectScoped).
type ShareSyncProvider struct {
	svc               *Service
	region, projectID string
}

func (s *Service) ShareSyncProvider(region, projectID string) *ShareSyncProvider {
	return &ShareSyncProvider{svc: s, region: region, projectID: projectID}
}

func (p *ShareSyncProvider) Type() string          { return cloud.TypeShare }
func (p *ShareSyncProvider) ProjectID() string     { return p.projectID }
func (p *ShareSyncProvider) CompareKeys() []string { return []string{} }

func (p *ShareSyncProvider) List(ctx context.Context) ([]cloud.CloudResource, error) {
	list, err := p.svc.List(ctx, p.projectID)
	if err != nil {
		return nil, err
	}
	out := make([]cloud.CloudResource, 0, len(list))
	for i := range list {
		out = append(out, cloud.CloudResource{
			ExternalID: list[i].Dataset, ProjectID: p.projectID, Region: p.region, Type: cloud.TypeShare,
			Data: p.svc.ShareData(p.projectID, &list[i]),
		})
	}
	return out, nil
}

// VerifyInventory keeps the project's rows while the NAS still has the dataset of a share that the list leaves out.
func (p *ShareSyncProvider) VerifyInventory(ctx context.Context, cached, listed []cloud.CloudResource) error {
	for i := range cached {
		id := cached[i].ExternalID
		if slices.ContainsFunc(listed, func(r cloud.CloudResource) bool { return r.ExternalID == id }) {
			continue
		}
		if err := p.svc.Gone(ctx, id); err != nil {
			return fmt.Errorf("share %s: %w", id, err)
		}
	}
	return nil
}
