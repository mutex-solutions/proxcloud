package cloud

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A server's snapshots and its protection (add-ons) are billed on their own but live in the server's data.
//
// Invariant: once an add-on was written to its server's row, it is either on that row (live) or in the archive (ended),
// never on both and never on neither. Both bills an hour twice, neither loses the last one. MergeServerAddons decides,
// under the row's lock, what a write that started from an older read may change; settleAddons archives in the same
// transaction what the write ends.

// TypeServerAddon is the type of a history row that is one ended add-on, never of a live resource. Its data is the
// server's with that one add-on in it, and the server row's id under DataAddonOf. Not TypeServer: a build that does not
// know these rows would bill each as a server.
const (
	TypeServerAddon = "SERVER_ADDON"
	DataAddonOf     = "addonOf"
)

// The kinds of ServerAddon: each is the field of data.server it is in.
const (
	AddonProtection = "protection"
	AddonSnapshots  = "snapshots"
)

// ServerAddon is one snapshot or the protection of a server.
type ServerAddon struct {
	Kind    string
	Name    string // a snapshot's
	Started time.Time
	Value   map[string]any // the field of its kind, with this add-on only
}

// key is the same for as long as the add-on lives; a new one under an old name has another start.
func (a ServerAddon) key() string {
	return fmt.Sprintf("%s-%s-%d", a.Kind, a.Name, a.Started.Unix())
}

// ServerAddons lists the add-ons in a server row's data that have what billing needs: a start, and for a protection a
// replica (one on shared storage costs nothing).
func ServerAddons(data map[string]any) []ServerAddon {
	server, _ := data["server"].(map[string]any)
	var out []ServerAddon
	add := func(kind, name string, start any, value map[string]any) {
		s, _ := start.(string)
		if started, err := time.Parse(time.RFC3339, s); err == nil {
			out = append(out, ServerAddon{Kind: kind, Name: name, Started: started, Value: value})
		}
	}
	if pr, ok := server[AddonProtection].(map[string]any); ok && pr["mode"] != "shared" {
		add(AddonProtection, "", pr["since"], pr)
	}
	snaps, _ := server[AddonSnapshots].(map[string]any)
	items, _ := snaps["items"].([]any)
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			one := maps.Clone(snaps)
			one["items"] = []any{m}
			name, _ := m["name"].(string)
			add(AddonSnapshots, name, m["createdAt"], one)
		}
	}
	return out
}

func addonsByKey(data map[string]any) map[string]ServerAddon {
	out := map[string]ServerAddon{}
	for _, a := range ServerAddons(data) {
		out[a.key()] = a
	}
	return out
}

// CopyServerAddons gives a server's data the add-ons of from, or none if it has none.
func CopyServerAddons(from, to map[string]any) {
	src, _ := from["server"].(map[string]any)
	dst, _ := to["server"].(map[string]any)
	if dst == nil {
		return
	}
	for _, kind := range []string{AddonProtection, AddonSnapshots} {
		delete(dst, kind)
		if v, ok := src[kind]; ok {
			dst[kind] = v
		}
	}
}

// MergeServerAddons settles the add-ons of fresh, the data about to replace a server's row. before is the row as the
// writer knew it before it read the provider, cur the row now. The writer's read decides on what it knew: gone from the
// read, it ended. What the row gained since then began after that read, and what it lost had ended: the row decides.
// Whose clock says what does not matter. A writer that did not read the add-ons leaves those of before in fresh.
func MergeServerAddons(before, cur, fresh map[string]any) {
	curServer, _ := cur["server"].(map[string]any)
	server, _ := fresh["server"].(map[string]any)
	if curServer == nil || server == nil {
		return
	}
	known, stored, read := addonsByKey(before), addonsByKey(cur), addonsByKey(fresh)

	was, is, reads := protectionKey(known), protectionKey(stored), protectionKey(read)
	if is != reads && (is != was || reads == "" && unstampedProtection(server)) {
		delete(server, AddonProtection)
		if v, ok := curServer[AddonProtection]; ok {
			server[AddonProtection] = v
		}
	}

	keep := map[string]ServerAddon{}
	for k, a := range read {
		if _, ok := stored[k]; ok || !has(known, k) {
			keep[k] = a
		}
	}
	for k, a := range stored {
		if !has(read, k) && !has(known, k) {
			keep[k] = a
		}
	}
	setSnapshots(server, keep)
}

func has(m map[string]ServerAddon, k string) bool { _, ok := m[k]; return ok }

func protectionKey(addons map[string]ServerAddon) string {
	for k, a := range addons {
		if a.Kind == AddonProtection {
			return k
		}
	}
	return ""
}

// unstampedProtection reports a replicated protection that is up but has lost its start: a rollback takes the VM's tags
// back for a moment (pve keepProtectionTags). It has not ended.
func unstampedProtection(server map[string]any) bool {
	pr, _ := server[AddonProtection].(map[string]any)
	return pr["mode"] != "shared" && (pr["state"] == "active" || pr["state"] == "degraded")
}

// setSnapshots makes the snapshots among addons those of the server. Their size is one for all, the server's disks: that
// of the server's own field if it has one.
func setSnapshots(server map[string]any, addons map[string]ServerAddon) {
	field, _ := server[AddonSnapshots].(map[string]any)
	field = maps.Clone(field)
	list := make([]ServerAddon, 0, len(addons))
	for _, a := range addons {
		if a.Kind == AddonSnapshots {
			list = append(list, a)
		}
	}
	delete(server, AddonSnapshots)
	if len(list) == 0 {
		return
	}
	slices.SortFunc(list, func(a, b ServerAddon) int { return cmp.Or(cmp.Compare(a.Name, b.Name), a.Started.Compare(b.Started)) })
	items := make([]any, 0, len(list))
	for _, a := range list {
		if field == nil {
			field = maps.Clone(a.Value)
		}
		items = append(items, a.Value["items"].([]any)...)
	}
	field["items"] = items
	server[AddonSnapshots] = field
}

// settleAddons keeps the invariant over a write that replaces the data of cur, a stored SERVER row, by next: what next
// no longer has is archived, as a deleted volume's row is, and still owes the time up to now; what is new in next but
// has ended before (a slow writer read it, others wrote and ended it meanwhile) is taken out of it. It runs in the
// write's transaction, under the row's lock.
func (r *Repo) settleAddons(ctx context.Context, cur *CloudResource, next map[string]any) error {
	server, ok := next["server"].(map[string]any)
	if cur.Type != TypeServer || !ok {
		return nil
	}
	stored, live := addonsByKey(cur.Data), addonsByKey(next)
	for k, a := range live {
		if has(stored, k) {
			continue
		}
		ended, err := r.history.Exists(ctx, pgdoc.M{"cloudResourceId": cur.ID + "-" + k})
		if err != nil {
			return err
		}
		if !ended {
			continue
		}
		delete(live, k)
		if a.Kind == AddonProtection {
			delete(server, AddonProtection)
		} else {
			setSnapshots(server, live)
		}
	}
	old, _ := cur.Data["server"].(map[string]any)
	now := time.Now().UTC()
	for k, a := range stored {
		if has(live, k) {
			continue
		}
		end := now
		if !end.After(a.Started) { // the start is the provider's clock, which may run ahead of this one
			end = a.Started.Add(time.Second)
		}
		// No external id: this must not read as a delete of the server (WasUserDeletedAfter).
		if err := r.archive(ctx, &CloudResource{
			ID: cur.ID + "-" + k, ProjectID: cur.ProjectID, ServiceID: cur.ServiceID, Region: cur.Region, Type: TypeServerAddon,
			Data:      map[string]any{DataAddonOf: cur.ID, "server": map[string]any{"name": old["name"], a.Kind: a.Value}},
			CreatedAt: &a.Started,
		}, end); err != nil {
			return err
		}
	}
	return nil
}

// withStoredAddons is res, a server about to be archived from an earlier read of its row, with the add-ons the row has now.
func (r *Repo) withStoredAddons(ctx context.Context, res *CloudResource) (*CloudResource, error) {
	server, ok := res.Data["server"].(map[string]any)
	if res.Type != TypeServer || !ok {
		return res, nil
	}
	var cur CloudResource
	if found, err := r.resources.GetForUpdate(ctx, res.ID, &cur); err != nil || !found {
		return res, err
	}
	out := *res
	out.Data = maps.Clone(res.Data)
	out.Data["server"] = maps.Clone(server)
	CopyServerAddons(cur.Data, out.Data)
	return &out, nil
}
