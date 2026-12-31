package cloud

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ManagedLifecycle is the project-facing view of a database or cluster's registration and release.
// It contains no management target or Kubernetes object identifiers.
type ManagedLifecycle struct {
	ProjectID        string `json:"projectId"`
	ID               string `json:"id"`
	ServiceID        string `json:"serviceId"`
	Type             string `json:"type"`
	State            string `json:"state"`
	ComputeServiceID string `json:"computeServiceId,omitempty"`
}

// ReadManagedLifecycle only consults durable evidence. In particular, a live
// release check is not final, and a legacy archive is not evidence of release.
func (r *Repo) ReadManagedLifecycle(ctx context.Context, project, id, service, kind string) (*ManagedLifecycle, error) {
	if project == "" || id == "" || service == "" || (kind != TypeDatabaseCluster && kind != TypeKubernetesCluster) {
		return nil, nil
	}
	view := ManagedLifecycle{ProjectID: project, ID: id, ServiceID: service, Type: kind}
	// Read registration and delete intent from the same live snapshot. A scoped
	// read neither follows a replacement row nor contacts the current provider.
	var row databaseRow
	found, err := r.resources.Get(ctx, id, &row)
	if err != nil {
		return nil, err
	}
	if found {
		return view.live(row)
	}
	var archive managedLifecycleArchive
	found, err = r.history.FindOne(ctx, pgdoc.M{"cloudResourceId": id, "projectId": project, "serviceId": service, "type": kind}, &archive)
	if err != nil || !found {
		return nil, err
	}
	return view.released(archive), nil
}

func (v ManagedLifecycle) matches(row CloudResource) bool {
	return row.ID == v.ID && row.ProjectID == v.ProjectID && row.ServiceID == v.ServiceID && row.Type == v.Type
}

func (v ManagedLifecycle) live(row databaseRow) (*ManagedLifecycle, error) {
	if !v.matches(row.CloudResource) {
		return nil, nil
	}
	v.State = "LEGACY"
	switch v.Type {
	case TypeDatabaseCluster:
		a := row.Registration
		if a == nil {
			break
		}
		if !a.matches(&row.CloudResource) {
			return nil, ErrDatabaseRegistration
		}
		if a.ApplicationUID == "" || a.MarkerUID == "" {
			v.State = "CREATE_UNCONFIRMED"
			break
		}
		v.State = "REGISTERED"
		if row.DatabaseMeter != nil {
			if row.Binding == nil || !row.deleting(*row.Binding) {
				return nil, errDatabaseCheck
			}
			v.State = "DELETING"
		}
	case TypeKubernetesCluster:
		a := row.Cluster
		if a == nil {
			break
		}
		if !a.matches(&row.CloudResource) {
			return nil, ErrClusterLifecycle
		}
		if !a.Confirmed() {
			v.State = "CREATE_UNCONFIRMED"
			break
		}
		v.State, v.ComputeServiceID = "REGISTERED", a.ComputeID
		if a.DeleteID != "" {
			v.State = "DELETING"
		}
	}
	return &v, nil
}

type managedLifecycleArchive struct {
	databaseArchive
	Cluster *ClusterLifecycle `json:"clusterLifecycle"`
}

func (v ManagedLifecycle) released(h managedLifecycleArchive) *ManagedLifecycle {
	row := CloudResource{ID: h.CloudResourceID, ProjectID: h.ProjectID, ServiceID: h.ServiceID, Type: h.Type, ExternalID: h.ExternalID}
	if !v.matches(row) || h.DeletedAt == nil {
		return nil
	}
	switch v.Type {
	case TypeDatabaseCluster:
		p := h.Release
		if p == nil || p.MarkerGoneAt == nil || !p.MarkerGoneAt.Equal(*h.DeletedAt) || h.Registration == nil ||
			!p.DatabaseCleanup.matches(&row) || !h.Registration.allows(p.DatabaseCleanup, p.Target) {
			return nil
		}
	case TypeKubernetesCluster:
		a := h.Cluster
		if a == nil || a.MarkerGoneAt == nil || !a.MarkerGoneAt.Equal(*h.DeletedAt) || !a.matches(&row) || !a.Confirmed() {
			return nil
		}
	default:
		return nil
	}
	v.State = "RELEASED"
	return &v
}
