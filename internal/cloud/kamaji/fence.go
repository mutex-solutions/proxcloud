package kamaji

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// ControlPlaneFenceName is the NetworkPolicy of a project's namespace that says where its hosted control planes may
// connect to (controlPlaneFence).
const ControlPlaneFenceName = "proxcloud-control-plane-egress"

// labelControlPlane is on every pod Kamaji runs for a hosted control plane, with the control plane's name.
const labelControlPlane = "kamaji.clastix.io/name"

// EgressSite is what a site adds to the fence of its hosted control planes.
type EgressSite struct {
	Blocked []string         // the operator's blocked ranges, on top of what is not public
	SignIn  []netip.AddrPort // the site's sign-in service, where its address is not public or is blocked
}

// errUnknownStore: the fence would cut a control plane off from its data, so it is not written.
var errUnknownStore = errors.New("the data store of the control planes is not an etcd the portal can name")

// controlPlaneFence is the egress allow-list of the hosted control planes in ns. Whoever administers a cluster decides
// where its API server connects to (the url of an admission webhook, the issuer of its sign-in), and that server is a pod
// of the platform. It reaches its data store, the platform's DNS, the API servers of its own project, the site's sign-in
// service and public IPv4 addresses, and nothing else. What goes to a Service, a pod or a node of the customer's cluster
// is no egress of the pod: the agents of the cluster open that tunnel (konnectivity) from their side. No IPv6: nothing
// allows it. A NetworkPolicy and not a Cilium one: the portal may write it on every site, and on Cilium an ipBlock never
// matches a pod or a node of the platform cluster.
func controlPlaneFence(ns, projectID string, stores []any, site EgressSite) map[string]any {
	type m = map[string]any
	ports := func(port int, protocols ...string) []any {
		var out []any
		for _, p := range protocols {
			out = append(out, m{"port": port, "protocol": p})
		}
		return out
	}
	planes := m{"matchExpressions": []any{m{"key": labelControlPlane, "operator": "Exists"}}}
	egress := []any{
		m{"to": []any{m{
			"namespaceSelector": m{"matchLabels": m{"kubernetes.io/metadata.name": "kube-system"}},
			"podSelector":       m{"matchLabels": m{"k8s-app": "kube-dns"}},
		}}, "ports": ports(53, "UDP", "TCP")},
		m{"to": []any{m{"podSelector": planes}}, "ports": ports(6443, "TCP")},
	}
	egress = append(egress, stores...)
	for _, a := range site.SignIn {
		egress = append(egress, m{"to": []any{ipBlock(a.Addr())}, "ports": ports(int(a.Port()), "TCP")})
	}
	egress = append(egress, m{"to": []any{m{"ipBlock": m{"cidr": "0.0.0.0/0", "except": kamajik8s.NotPublic(site.Blocked)}}}})
	return m{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata": m{
			"name": ControlPlaneFenceName, "namespace": ns,
			"labels": m{LabelProject: projectID, LabelManagedBy: ManagedByValue},
		},
		"spec": m{"podSelector": planes, "policyTypes": []any{"Egress"}, "egress": egress},
	}
}

func ipBlock(a netip.Addr) map[string]any {
	return map[string]any{"ipBlock": map[string]any{"cidr": netip.PrefixFrom(a, a.BitLen()).String()}}
}

// storeRules are the rules that let the control planes reach their data stores, from the arguments of the API servers that
// run. Where none runs yet, the platform's own etcd (chart kamaji-etcd). errUnknownStore: a store that is neither an etcd
// in the cluster nor one named by its address.
func (s *Service) storeRules(ctx context.Context) ([]any, error) {
	pods, err := s.api.ListPodsAllNamespaces(ctx, labelControlPlane)
	if err != nil {
		return nil, err
	}
	type store struct {
		ns   string
		addr netip.Addr
		port int
	}
	stores := map[store]bool{}
	for _, pod := range pods {
		// Another tool's control planes on the same management cluster are not ours to follow.
		if !strings.HasPrefix(digStr(pod, "metadata", "namespace"), NamespaceFor("")) {
			continue
		}
		for _, server := range etcdServers(pod) {
			u, err := url.Parse(server)
			if err != nil {
				return nil, fmt.Errorf("%w: an API server has an address that cannot be read", errUnknownStore)
			}
			st := store{port: 2379}
			if u.Port() != "" {
				st.port, _ = strconv.Atoi(u.Port())
			}
			host := strings.TrimSuffix(u.Hostname(), ".")
			if a, err := netip.ParseAddr(host); err == nil && !a.IsLoopback() {
				st.addr = a.Unmap()
			} else if name, _, ok := strings.Cut(host+".", ".svc."); ok && strings.Contains(name, ".") {
				st.ns = name[strings.LastIndex(name, ".")+1:]
			} else {
				return nil, fmt.Errorf("%w: %s", errUnknownStore, host)
			}
			stores[st] = true
		}
	}
	if len(stores) == 0 {
		if pods, err = s.api.ListPodsAllNamespaces(ctx, "app.kubernetes.io/name=kamaji-etcd"); err != nil {
			return nil, err
		}
		for _, pod := range pods {
			stores[store{ns: digStr(pod, "metadata", "namespace"), port: 2379}] = true
		}
	}
	if len(stores) == 0 {
		return nil, fmt.Errorf("%w: no control plane and no kamaji-etcd runs yet", errUnknownStore)
	}
	keys := slices.SortedFunc(maps.Keys(stores), func(a, b store) int {
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	})
	rules := make([]any, 0, len(keys))
	for _, st := range keys {
		to := map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": st.ns}}}
		if st.addr.IsValid() {
			to = ipBlock(st.addr)
		}
		rules = append(rules, map[string]any{"to": []any{to}, "ports": []any{map[string]any{"port": st.port, "protocol": "TCP"}}})
	}
	return rules, nil
}

// etcdServers is --etcd-servers of the pod's API server.
func etcdServers(pod map[string]any) []string {
	containers, _ := dig(pod, "spec", "containers").([]any)
	for _, c := range containers {
		c, _ := c.(map[string]any)
		if c["name"] != "kube-apiserver" {
			continue
		}
		command, _ := c["command"].([]any)
		args, _ := c["args"].([]any)
		for _, a := range slices.Concat(command, args) {
			a, _ := a.(string)
			if v, ok := strings.CutPrefix(a, "--etcd-servers="); ok {
				return strings.Split(v, ",")
			}
		}
	}
	return nil
}

// fence writes the fence into the namespaces of projects. One namespace that refuses it does not keep the others open.
func (s *Service) fence(ctx context.Context, projects []string) error {
	if s.EgressSite == nil || len(projects) == 0 {
		return nil
	}
	site, err := s.EgressSite(ctx)
	if err != nil {
		return err
	}
	stores, err := s.storeRules(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range projects {
		if err := s.api.ApplyNetworkPolicy(ctx, controlPlaneFence(NamespaceFor(id), id, stores, site)); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", id, err))
			if errors.Is(err, kamajik8s.ErrUnreachable) {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// fenceNew is fence for a namespace that was just ensured. A management cluster somebody built by hand may not let the
// portal do it, or keep its data where the portal cannot name it: it makes clusters as before, and FenceNote says so.
func (s *Service) fenceNew(ctx context.Context, projectID string) error {
	err := s.fence(ctx, []string{projectID})
	if kamajik8s.Forbidden(err) || errors.Is(err, errUnknownStore) {
		slog.WarnContext(ctx, "kamaji: the control planes of a project are not kept off the site's private network", "project", projectID, "err", err)
		return nil
	}
	return err
}

// SyncControlPlaneFence brings the fence of every project with a cluster of this provider up to date, a disabled project's
// too: its clusters go on running. It restarts nothing.
func (s *Service) SyncControlPlaneFence(ctx context.Context) error {
	if s.EgressSite == nil {
		return nil
	}
	projects, err := s.clusterProjects(ctx)
	if err != nil {
		return err
	}
	return s.fence(ctx, projects)
}

// clusterProjects are the projects with a cluster of this provider, sorted.
func (s *Service) clusterProjects(ctx context.Context) ([]string, error) {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, app := range apps {
		if id := digStr(app, "metadata", "labels", LabelProject); id != "" {
			seen[id] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// FenceNote is what the provider's page says when a control plane may reach the site's private network: "" when each
// project has the fence, or when the management cluster does not answer in time.
// ponytail: one read per project, because the portal may get these policies and not list them.
func (s *Service) FenceNote(ctx context.Context) string {
	if s.EgressSite == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	const open = "The API servers of customers' clusters can reach the site's private network from the management cluster: "
	const rights = "the ProxCloud service account may not read pods or write NetworkPolicies there. Apply deploy/mgmt-cluster/egress-rbac.yaml, then run a provider sync"
	projects, err := s.clusterProjects(ctx)
	if err != nil || len(projects) == 0 {
		return ""
	}
	switch _, err := s.storeRules(ctx); {
	case kamajik8s.Forbidden(err):
		return open + rights
	case errors.Is(err, errUnknownStore):
		return open + err.Error() + ". Write a NetworkPolicy for them yourself (docs/managed-k8s.md)"
	case err != nil:
		return ""
	}
	for _, id := range projects {
		np, err := s.api.GetCR(ctx, "networking.k8s.io", "v1", "networkpolicies", NamespaceFor(id), ControlPlaneFenceName)
		switch {
		case kamajik8s.Forbidden(err):
			return open + rights
		case err != nil:
			return ""
		case np == nil:
			return open + "namespace " + NamespaceFor(id) + " has no NetworkPolicy " + ControlPlaneFenceName + ". The next provider sync writes it; if it does not, its log says why"
		}
	}
	return ""
}
