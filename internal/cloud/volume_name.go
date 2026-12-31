package cloud

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// SetVolumeName names only the selected volume row, never a replacement at the same
// external ID. Use the locked row's current data so naming cannot revert a refresh.
func (r *Repo) SetVolumeName(ctx context.Context, expected *CloudResource, labelKey, name string) (*CloudResource, error) {
	var cur CloudResource
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		found, err := r.resources.GetForUpdate(tc, expected.ID, &cur)
		if err != nil {
			return err
		}
		volume, _ := cur.Data["volume"].(map[string]any)
		if !found || cur.Type != TypeVolume || cur.ProjectID != expected.ProjectID ||
			cur.ServiceID != expected.ServiceID || cur.ExternalID != expected.ExternalID || volume == nil || cur.RestoringSince != nil ||
			cur.UID != "" && (cur.MovingSince != nil || expected.UID != "" && cur.UID != expected.UID) {
			return ErrRowGone
		}
		if volume[labelKey] == name && volume["name"] == name {
			return nil
		}
		now := time.Now().UTC()
		if cur.UpdatedAt != nil && cur.UpdatedAt.After(now) {
			now = *cur.UpdatedAt
		}
		changed, err := r.resources.SetByID(tc, cur.ID, pgdoc.M{
			"data.volume." + labelKey: name,
			"data.volume.name":        name,
			"updatedAt":               now,
		}, nil)
		if err != nil {
			return err
		}
		if !changed {
			return ErrRowGone
		}
		volume[labelKey], volume["name"], cur.UpdatedAt = name, name, &now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &cur, nil
}
