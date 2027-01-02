package pve

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// CutClone is the unfinished VM of a clone that was cut off (interruptedClone), or that may be: with Pending its job has
// not ended yet. The token sees neither its config nor its firewall, and no API call unlocks it, so what is known of it is
// what the portal wrote down before the clone.
type CutClone struct {
	VMID       int
	Node, Name string
	Pending    bool
}

// CutCloneStore keeps the cut off clones of one provider.
type CutCloneStore interface {
	// Of answers those of a project with the clones of its jobs that have not ended; "" = all recorded ones, without jobs.
	Of(ctx context.Context, projectID string) ([]CutClone, error)
	Drop(ctx context.Context, c CutClone) error
}

// hiddenClones answers the clones of a project ("" = of the provider) that still have their number where the token does
// not see them, and forgets a record whose number is free or has another VM. Whether a number is free takes no grant.
func (s *Service) hiddenClones(ctx context.Context, projectID string) ([]CutClone, error) {
	if s.CutClones == nil {
		return nil, nil
	}
	clones, err := s.CutClones.Of(ctx, projectID)
	if err != nil || len(clones) == 0 {
		return nil, err
	}
	vms, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	var hidden []CutClone
	for _, c := range clones {
		// A VM in a pool is whole or another one: Proxmox puts a clone there at its end.
		gone := slices.ContainsFunc(vms, func(r ClusterResource) bool { return r.VMID == c.VMID && (r.Type != "qemu" || r.Pool != "") })
		if !gone {
			if gone, err = s.C.VMIDFree(ctx, c.VMID); err != nil {
				return nil, err
			}
		}
		if !gone {
			hidden = append(hidden, c)
		} else if !c.Pending {
			if err := s.CutClones.Drop(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	return hidden, nil
}

// refuseCutClones refuses the delete of security groups of a project while a clone of it may have them where the token
// cannot look: Proxmox copies the firewall file of the source first and puts the VM into its pool last. The caller holds
// the firewall lock, and asks before it reads who names the groups (vmsNaming): a clone that starts after this has a
// group only when its source still has it then.
func (s *Service) refuseCutClones(ctx context.Context, projectID string) error {
	hidden, err := s.hiddenClones(ctx, projectID)
	if err != nil {
		return fmt.Errorf("pve: look for clones that were cut off: %w", err)
	}
	for _, c := range hidden {
		if !c.Pending {
			return conflictf("A copy of a server of this project was interrupted, and its unfinished VM %d can still use this project's security groups. "+
				"They can be deleted once the operator has removed that VM. Contact the operator", c.VMID)
		}
	}
	if len(hidden) > 0 {
		return errCloneRuns()
	}
	return nil
}

func errCloneRuns() error {
	return conflictf("A server or an image of this project is being copied, and the copy has its security groups. Try again when it is done")
}

// UnfinishedClones says for the operator which cut off clones are still there and how to remove them ("" = none).
func (s *Service) UnfinishedClones(ctx context.Context) (string, error) {
	hidden, err := s.hiddenClones(ctx, "")
	var out []string
	for _, c := range hidden {
		out = append(out, fmt.Sprintf("VM %d (%s) on node %s: qm unlock %d, then qm destroy %d", c.VMID, c.Name, c.Node, c.VMID, c.VMID))
	}
	return strings.Join(out, "; "), err
}

// reportLeftClone names the VM of an interruptedClone to the operator, who alone can remove it.
func reportLeftClone(node string, vmid int, name string) {
	slog.Error("pve: a clone was cut off and its unfinished VM may still be there. Look at it on the node (qm config). When it has the lock \"clone\" "+
		`and this name or none, and no qmclone task runs on the node, remove it: qm unlock, then qm destroy (docs/cloud-integration.md, "A clone that was cut off")`,
		"alert", "pve_clone_left", "vmid", vmid, "name", name, "node", node)
}

// looksPause is the wait between two looks of vmsNaming. A variable for the tests alone.
var looksPause = time.Second
