package project

import (
	"context"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// cutClone is the record of a clone that was cut off. It takes the place of the journal of the job that made the clone,
// in the transaction that deletes the journal, until the VM is gone (pve.CutClone).
type cutClone struct {
	ID        string `json:"_id"`
	ServiceID string `json:"serviceId"`
	ProjectID string `json:"projectId"`
	VMID      int    `json:"vmid"`
	Node      string `json:"node"`
	Name      string `json:"name"`
}

func (h *Handler) keepCutClone(tc context.Context, serviceID, projectID string, vmid int, node, name string) error {
	id := serviceID + "/" + strconv.Itoa(vmid)
	return h.cutClones.Upsert(tc, id, cutClone{ID: id, ServiceID: serviceID, ProjectID: projectID, VMID: vmid, Node: node, Name: name})
}

// CutClones are the cut off clones of a provider, for its pve.Service.
func (h *Handler) CutClones(serviceID string) pve.CutCloneStore {
	return cutClones{h: h, serviceID: serviceID}
}

type cutClones struct {
	h         *Handler
	serviceID string
}

// Of reads the journals before the records: one that ends in between has its record by then.
func (c cutClones) Of(ctx context.Context, projectID string) ([]pve.CutClone, error) {
	if c.h.cutClones == nil { // no jobs: nothing is recorded
		return nil, nil
	}
	var out []pve.CutClone
	where := pgdoc.M{"serviceId": c.serviceID}
	if projectID != "" {
		where["projectId"] = projectID
		var images []imageBuild
		if err := c.h.imageBuilds.Find(ctx, pgdoc.M{"ServiceID": c.serviceID, "ProjectID": projectID}, &images); err != nil {
			return nil, err
		}
		for _, b := range images {
			if b.State.VMID != 0 {
				out = append(out, pve.CutClone{VMID: b.State.VMID, Node: b.State.Node, Name: b.State.BuildName, Pending: true})
			}
		}
		var rebuilds []serverRebuild
		if err := c.h.serverRebuilds.Find(ctx, where, &rebuilds); err != nil {
			return nil, err
		}
		for _, b := range rebuilds {
			if b.State.DonorID != 0 {
				out = append(out, pve.CutClone{VMID: b.State.DonorID, Node: b.TemplateNode, Name: b.State.DonorName, Pending: true})
			}
		}
	}
	var kept []cutClone
	if err := c.h.cutClones.Find(ctx, where, &kept); err != nil {
		return nil, err
	}
	for _, k := range kept {
		out = append(out, pve.CutClone{VMID: k.VMID, Node: k.Node, Name: k.Name})
	}
	return out, nil
}

// Drop names the clone as well: the number can have a newer record.
func (c cutClones) Drop(ctx context.Context, clone pve.CutClone) error {
	_, err := c.h.cutClones.DeleteOne(ctx, pgdoc.M{"_id": c.serviceID + "/" + strconv.Itoa(clone.VMID), "name": clone.Name})
	return err
}
