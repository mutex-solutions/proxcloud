package cloud

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"
)

// TypeServerAddon is the type of a history row that is one ended snapshot or protection of a server, never of a live
// resource. Its data is the server's with that one add-on in it, and the server row's id under DataAddonOf. Not
// TypeServer: a build that does not know these rows would bill each as a server.
const (
	TypeServerAddon = "SERVER_ADDON"
	DataAddonOf     = "addonOf"
)

// serverAddon is a snapshot or a protection of a server: billed on its own, but with no row of its own.
type serverAddon struct {
	key     string // the same for as long as it lives; a new one under an old name has another
	started time.Time
	server  map[string]any // data.server with this add-on only
}

// serverAddons lists what a server row's data holds of them, with what billing needs: a start, and for a protection a
// replica (one on shared storage costs nothing).
func serverAddons(data map[string]any) []serverAddon {
	server, _ := data["server"].(map[string]any)
	var out []serverAddon
	add := func(kind, name string, start any, field string, value map[string]any) {
		s, _ := start.(string)
		if started, err := time.Parse(time.RFC3339, s); err == nil {
			out = append(out, serverAddon{
				key: fmt.Sprintf("%s-%s-%d", kind, name, started.Unix()), started: started,
				server: map[string]any{"name": server["name"], field: value},
			})
		}
	}
	if pr, ok := server["protection"].(map[string]any); ok && pr["mode"] != "shared" {
		add("protection", "", pr["since"], "protection", pr)
	}
	snaps, _ := server["snapshots"].(map[string]any)
	items, _ := snaps["items"].([]any)
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			one := maps.Clone(snaps)
			one["items"] = []any{m}
			name, _ := m["name"].(string)
			add("snapshot", name, m["createdAt"], "snapshots", one)
		}
	}
	return out
}

// ServerAddonBegunSince reports whether a server row's data holds a snapshot or protection that began at t or later.
func ServerAddonBegunSince(data map[string]any, t time.Time) bool {
	return slices.ContainsFunc(serverAddons(data), func(a serverAddon) bool { return !a.started.Before(t) })
}

// archiveEndedAddons archives each snapshot and protection that cur, a stored SERVER row, has and next, the data about
// to replace its own, has not: as a deleted volume's row, it still owes the time up to now. It runs in the write's
// transaction. A writer that could not read them must carry them over (pve.CarryServerAddons): absent means ended.
func (r *Repo) archiveEndedAddons(ctx context.Context, cur *CloudResource, next map[string]any) error {
	if _, ok := next["server"].(map[string]any); cur.Type != TypeServer || !ok {
		return nil
	}
	live := map[string]bool{}
	for _, a := range serverAddons(next) {
		live[a.key] = true
	}
	now := time.Now().UTC()
	for _, a := range serverAddons(cur.Data) {
		if live[a.key] {
			continue
		}
		end := now
		if !end.After(a.started) { // the start is the provider's clock, which may run ahead of this one
			end = a.started.Add(time.Second)
		}
		// No external id: this must not read as a delete of the server (WasUserDeletedAfter).
		if err := r.archive(ctx, &CloudResource{
			ID: cur.ID + "-" + a.key, ProjectID: cur.ProjectID, ServiceID: cur.ServiceID, Region: cur.Region, Type: TypeServerAddon,
			Data: map[string]any{DataAddonOf: cur.ID, "server": a.server}, CreatedAt: &a.started,
		}, end); err != nil {
			return err
		}
	}
	return nil
}
