package platformlife

// lostmachine.go: what the portal does when a system machine of the platform cluster is off. Kubernetes keeps the pods and
// the volumes of a machine it lost, because it cannot tell one that is off from one that is cut off and still writes: it
// deletes the pods after 300 seconds, and takes no volume before the pod has ended there, which only the machine can say, or
// a hand that deletes the pod by force, and then waits 6 minutes. Proxmox can tell. Once it
// says that the VM is stopped, the portal sets the taint Kubernetes has for this (node.kubernetes.io/out-of-service), and
// the pods and their volumes go to another machine at once. It takes the taint off when the VM runs again.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	outOfServiceTaint = "node.kubernetes.io/out-of-service"
	outOfServiceMark  = "proxcloud" // the taint's value: one with another value is the operator's, and stays
)

// lookLimit is how long one installation may take of a pass. Far more than the few reads it makes, and less than what the
// job's lock allows, so that a platform that does not answer holds nobody else up: the next pass comes after it.
const lookLimit = 20 * time.Second

// LostMachines checks for lost system machines and, about once a minute, missed hosted control plane upgrades.
type LostMachines struct {
	Store interface {
		List(ctx context.Context) ([]Installation, error)
		Secrets(ctx context.Context, id string) (*Secrets, error)
	}
	Provider func(ctx context.Context, id string) (*externalservice.ExternalService, error)
	// OnChange records the audit entry of a taint set (off) or taken away. Installations are looked at side by side.
	OnChange func(in *Installation, node string, off bool)
	Log      *slog.Logger

	limit            time.Duration // lookLimit when zero
	mu               sync.Mutex
	said             map[string]string // by installation: what the last pass logged, so that the same state is one line
	lastVersionCheck time.Time
}

// Pass looks at every installed platform once, all at the same time (one Proxmox provider has one, so they are few).
func (l *LostMachines) Pass(ctx context.Context) {
	list, err := l.Store.List(ctx)
	if err != nil {
		l.Log.Warn("platform: lost machines not looked for", "err", err)
		return
	}
	// Limit reads here, not writes: another replica can take the next pass.
	l.mu.Lock()
	checkVersions := time.Since(l.lastVersionCheck) >= time.Minute
	if checkVersions {
		l.lastVersionCheck = time.Now()
	}
	l.mu.Unlock()
	var all sync.WaitGroup
	for i := range list {
		in := &list[i]
		if !in.Installed() || in.Status.Seed == nil {
			continue
		}
		all.Go(func() {
			defer func() { // the scheduler guards its own goroutine only
				if r := recover(); r != nil {
					l.Log.Error("platform: lost machines not looked for", "installation", in.ID, "panic", r, "stack", string(debug.Stack()))
				}
			}()
			ctx, cancel := context.WithTimeout(ctx, cmp.Or(l.limit, lookLimit))
			defer cancel()
			left, err := l.look(ctx, in, checkVersions)
			l.say(in.ID, left, err)
		})
	}
	all.Wait()
}

// say logs why a lost machine was left alone and what could not be read, once for as long as it stays the same.
func (l *LostMachines) say(id string, left []string, err error) {
	now := strings.Join(left, "; ")
	if err != nil {
		now += "\n" + err.Error()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.said[id] == now {
		return
	}
	if l.said == nil {
		l.said = map[string]string{}
	}
	l.said[id] = now
	if len(left) > 0 {
		l.Log.Info("platform: a machine is lost and left as it is", "installation", id, "why", strings.Join(left, "; "))
	}
	if err != nil {
		l.Log.Warn("platform: lost machines not looked for", "installation", id, "err", err)
	}
}

func (l *LostMachines) look(ctx context.Context, in *Installation, checkVersions bool) (left []string, err error) {
	sec, err := l.Store.Secrets(ctx, in.ID)
	if err != nil || sec == nil {
		return nil, err
	}
	_, wl := RollClients(ctx, in, sec)
	if wl == nil {
		return nil, errors.New("the platform cluster cannot be opened through its seed")
	}
	changed, left, err := lostMachines(ctx, wl, movesLost(in), func(ctx context.Context, name string) ([]platformVM, error) {
		es, err := l.Provider(ctx, in.ServiceID)
		if err != nil || es == nil {
			return nil, errors.Join(err, errors.New("the installation's Proxmox provider cannot be read"))
		}
		capi, err := TokenClient(es, sec.CAPI)
		if err != nil || capi == nil {
			return nil, errors.Join(err, errors.New("the token "+pve.CAPITokenID+" is not stored"))
		}
		return platformVMsNamed(ctx, capi, in, name)
	})
	for _, c := range changed {
		if c.off {
			l.Log.Warn("platform: a machine is off, its pods and volumes go to another one", "installation", in.ID, "node", c.node)
		} else {
			l.Log.Info("platform: a machine is back in service", "installation", in.ID, "node", c.node)
		}
		if l.OnChange != nil {
			l.OnChange(in, c.node, c.off)
		}
	}
	if checkVersions && ctx.Err() == nil {
		checkKamajiVersions(ctx, wl, l.Log.With("installation", in.ID))
	}
	return left, err
}

// movesLost reports whether the portal may move the volumes of a lost machine of this platform: the last run that
// succeeded installed a BOM this build knows whose volume controller has evictAfterSeconds, and no upgrade is under way.
// The BOMs before 0.18.0 have none. Up to 0.16.1 they also bring a volume driver that can format a disk which does not
// answer yet right after it was attached (docs/managed-services.md, "A proxmox-csi move"), so an upgrade of the
// portal alone must not start to attach volumes elsewhere.
func movesLost(in *Installation) bool {
	b, ok := Lookup(in.Status.BOM.SHA256)
	return ok && in.Status.TargetBOM == nil && slices.ContainsFunc(b.BOM.Components, func(c Component) bool {
		return c.Cluster == ClusterWorkload && c.Name == "proxmox-csi" && c.EvictAfterSeconds > 0
	})
}

// machineChange is a Node whose out-of-service taint was set (off) or taken away.
type machineChange struct {
	node string
	off  bool
}

// lostMachines sets and takes away the out-of-service taint on the machines of group system. vms reads the VMs of one
// name in Proxmox, at the moment it is called, and is asked only for a machine that needs it. A taint is set only with
// move, and only when all of this holds:
//   - its kubelet is silent (Ready Unknown), so Kubernetes has called it lost;
//   - what runs on it can go elsewhere (stays);
//   - Proxmox says of the one VM of that name, with the uuid the Node was registered with, that it is stopped and no
//     operation holds it. A machine that is slow or cut off runs, and a Proxmox node that does not answer says nothing:
//     neither counts. This is the last read before the taint, so that nothing slow lies between the two;
//   - the Node is still what was read first: a kubelet that comes back writes to it, and the API server then refuses
//     the taint.
//
// Nothing can keep the VM off from here on, and nothing has to: two machines never write to one volume because of how it
// is handed over. Kubernetes attaches a volume that takes one machine only after the CSI driver has reported it detached
// from the VM before. The driver takes the disk out of that VM in Proxmox and reports it only when neither the
// VM's running configuration nor its pending one has the disk; Proxmox does one change or start of a VM at a time. So a VM that
// starts meanwhile either starts without the disk or keeps it, and in that case it goes to no other machine.
//
// left says of each lost machine that was not marked why.
func lostMachines(ctx context.Context, wl *kamajik8s.Client, move bool, vms func(ctx context.Context, name string) ([]platformVM, error)) (changed []machineChange, left []string, err error) {
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	vmOf := func(n map[string]any) (platformVM, error) {
		all, err := vms(ctx, str(n, "metadata", "name"))
		if err != nil {
			return platformVM{}, err
		}
		id := strings.ToLower(strings.Trim(strings.TrimPrefix(str(n, "spec", "providerID"), "proxmox://"), "'")) // the cluster chart quotes it
		var found []platformVM
		for _, vm := range all {
			if vm.err == nil && vm.name == str(n, "metadata", "name") {
				found = append(found, vm)
			}
		}
		if len(found) != 1 || id == "" || found[0].uuid != id {
			return platformVM{}, nil // not known: neither off nor running
		}
		return found[0], nil
	}
	var errs []error
	for _, n := range nodes {
		if str(n, "metadata", "labels", GroupLabel) != GroupSystem {
			continue
		}
		name, ready := str(n, "metadata", "name"), condition(n, "Ready")
		taints, _ := dig(n, "spec", "taints").([]any)
		ours := func(t any) bool { return dig(t, "key") == outOfServiceTaint && dig(t, "value") == outOfServiceMark }
		off := false
		switch {
		case slices.ContainsFunc(taints, ours): // taken away whatever move says: it is the portal's
			if ready != "True" {
				if vm, err := vmOf(n); err != nil {
					errs = append(errs, err)
					continue
				} else if !vm.running {
					continue
				}
			}
			taints = slices.DeleteFunc(slices.Clone(taints), ours)
		case ready == "Unknown" && !slices.ContainsFunc(taints, func(t any) bool { return dig(t, "key") == outOfServiceTaint }):
			if !move {
				left = append(left, name+": the platform's release does not move the volumes of a lost machine, or its upgrade has not finished")
				continue
			}
			if why, err := stays(ctx, wl, name, nodes); err != nil {
				errs = append(errs, err)
				continue
			} else if why != "" {
				left = append(left, name+": "+why)
				continue
			}
			vm, err := vmOf(n)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !vm.off {
				left = append(left, name+": Proxmox does not say that its VM is stopped and free")
				continue
			}
			off = true
			taints = append(slices.Clone(taints), map[string]any{"key": outOfServiceTaint, "value": outOfServiceMark, "effect": "NoExecute"})
		default:
			continue
		}
		if err := wl.SetNodeTaints(ctx, name, str(n, "metadata", "resourceVersion"), taints); err != nil {
			errs = append(errs, err) // a 409 is a Node that changed meanwhile: the next look reads it again
			continue
		}
		changed = append(changed, machineChange{name, off})
	}
	return changed, left, errors.Join(errs...)
}

// stays says why something on machine node has no other one to go to ("" when everything has): a machine of group system
// that takes pods and that the storage of all the pod's volumes reaches. A volume on a storage that one Proxmox node has
// reaches only the machines there; without one, its pod comes back soonest where it is, with its machine.
func stays(ctx context.Context, wl *kamajik8s.Client, node string, nodes []map[string]any) (string, error) {
	var others []map[string]any
	for _, n := range nodes {
		taints, _ := dig(n, "spec", "taints").([]any)
		if str(n, "metadata", "name") != node && str(n, "metadata", "labels", GroupLabel) == GroupSystem && condition(n, "Ready") == "True" &&
			dig(n, "spec", "unschedulable") != true && !slices.ContainsFunc(taints, func(t any) bool { return dig(t, "effect") != "PreferNoSchedule" }) {
			others = append(others, n)
		}
	}
	if len(others) == 0 {
		return "no other system machine takes pods", nil
	}
	pods, err := wl.ListPodsOnNode(ctx, node)
	if err != nil {
		return "", err
	}
	for _, p := range pods {
		if str(p, "spec", "nodeName") != node || str(p, "status", "phase") == "Succeeded" || str(p, "status", "phase") == "Failed" {
			continue
		}
		ns, reach := str(p, "metadata", "namespace"), others
		volumes, _ := dig(p, "spec", "volumes").([]any)
		for _, v := range volumes {
			if dig(v, "persistentVolumeClaim") == nil && dig(v, "ephemeral") == nil {
				continue
			}
			// An ephemeral volume has no claimName, so it counts as not known; no component of the platform has one.
			claim, _ := dig(v, "persistentVolumeClaim", "claimName").(string)
			pv, err := boundVolume(ctx, wl, ns, claim)
			if err != nil {
				return "", err
			}
			if pv == nil {
				return fmt.Sprintf("the volume of pod %s/%s is not known", ns, str(p, "metadata", "name")), nil
			}
			reach = slices.DeleteFunc(slices.Clone(reach), func(n map[string]any) bool { return !volumeReaches(pv, n) })
		}
		if len(reach) == 0 {
			return fmt.Sprintf("no other system machine reaches the volume of pod %s/%s", ns, str(p, "metadata", "name")), nil
		}
	}
	return "", nil
}

// boundVolume is the volume claim ns/name has now (nil when that is not certain): the two name each other, by the
// claim's uid. A volume left over from an earlier claim of the same name still names that one.
func boundVolume(ctx context.Context, wl *kamajik8s.Client, ns, name string) (map[string]any, error) {
	if name == "" {
		return nil, nil
	}
	pvc, err := wl.GetCore(ctx, "persistentvolumeclaims", ns, name)
	if err != nil || pvc == nil || str(pvc, "status", "phase") != "Bound" || str(pvc, "metadata", "uid") == "" || str(pvc, "spec", "volumeName") == "" {
		return nil, err
	}
	pv, err := wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", str(pvc, "spec", "volumeName"))
	if err != nil || pv == nil || str(pv, "status", "phase") != "Bound" || str(pv, "spec", "claimRef", "uid") != str(pvc, "metadata", "uid") {
		return nil, err
	}
	return pv, nil
}

// volumeReaches reports whether node is one the volume names: one of its terms holds, or it names none. Only the operator
// In is read, the one the CSI driver writes; any other one is no yes.
func volumeReaches(pv, node map[string]any) bool {
	required := dig(pv, "spec", "nodeAffinity", "required")
	if required == nil {
		return true
	}
	terms, _ := dig(required, "nodeSelectorTerms").([]any)
	labels, _ := dig(node, "metadata", "labels").(map[string]any)
	return slices.ContainsFunc(terms, func(t any) bool {
		exprs, _ := dig(t, "matchExpressions").([]any)
		return len(exprs) > 0 && dig(t, "matchFields") == nil && !slices.ContainsFunc(exprs, func(e any) bool {
			key, _ := dig(e, "key").(string)
			values, _ := dig(e, "values").([]any)
			have, ok := labels[key]
			return !ok || dig(e, "operator") != "In" || !slices.Contains(values, have)
		})
	})
}
