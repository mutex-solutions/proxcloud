package project

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	metalJoinGroup = "system:bootstrappers:proxcloud-metal"
	metalJoinRBAC  = "proxcloud-metal-bootstrap"
	metalJoinTTL   = 30 * time.Minute
	metalJoinEvery = 10 * time.Second
	metalJoinReady = 10 * time.Minute // after the token's end, for a node whose request was approved before it
	// A cluster keeps an approved certificate request for one hour. Until this long after the end of a token, a list
	// without one proves that nobody approved a request of it.
	metalJoinProof = 25 * time.Minute

	rbacGroup = "rbac.authorization.k8s.io"
	csrSigner = "kubernetes.io/kube-apiserver-client-kubelet"
)

//go:embed metal_worker_join.sh
var metalJoinScript string

// JoinMetalWorker gives out the script that joins a bound machine, once per token. It repeats the checks of the bind,
// makes a bootstrap identity for this intent alone and records it before the cluster gets it. That identity can read
// what kubeadm needs and ask for a certificate; nothing in the cluster approves the request but ReconcileMetalJoin.
func (h *Handler) JoinMetalWorker(ctx context.Context, site, leaseID, requestID, actor string) (metal.WorkerJoin, error) {
	var none metal.WorkerJoin
	if h.metalNetwork == nil || h.esSvc == nil || h.kamajiFor == nil {
		return none, metal.ErrConflict
	}
	hold, err := h.metalNetwork.WorkerIntent(ctx, leaseID, requestID)
	if err != nil {
		return none, err
	}
	if err := hold.JoinOpen(); err != nil {
		return none, err
	}
	if hold, _, err = h.BindMetalWorker(ctx, site, leaseID, requestID, actor); err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m, err := h.metalNetwork.Machine(ctx, hold.MachineID)
	if err != nil {
		return none, err
	}
	es, err := h.esSvc.Get(ctx, hold.ServiceID)
	if err != nil {
		return none, err
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return none, err
	}
	version, err := ks.WorkerVersion(ctx, hold.ProjectID, hold.ClusterID)
	if err != nil {
		return none, err
	}
	tenant, err := metalTenant(ctx, ks, hold)
	if err != nil {
		return none, err
	}
	pins, err := tenant.CAKeyHashes()
	if err != nil {
		return none, upstreamErr("Kubernetes backend", err)
	}
	id, secret := strings.ToLower(rand.Text())[:6], strings.ToLower(rand.Text())[:16]
	until := time.Now().Add(metalJoinTTL).UTC().Truncate(time.Second)
	script, err := renderMetalJoin(hold, m.Identity.DataMAC, version, id, secret, pins, until)
	if err != nil {
		return none, err
	}
	// Until the cluster has the token: a detach that takes it back must not come in between.
	ctx, release, ok, err := h.lockMetalWorker(ctx, leaseID, 5*time.Second)
	if err != nil {
		return none, err
	}
	if !ok {
		return none, fmt.Errorf("%w: the portal is at work on this machine's join or detach. Try again in a moment", metal.ErrConflict)
	}
	defer release()
	if err := grantMetalJoin(ctx, tenant, hold.NodeName, id); err != nil {
		return none, err
	}
	if hold, err = h.metalNetwork.IssueWorkerJoin(ctx, hold, id, until, actor); err != nil {
		return none, err
	}
	if err := tenant.CreateCore(ctx, "secrets", metalJoinToken(id, secret, until)); err != nil {
		// Nobody has the script. Take back what may be there; if that fails, the loop does it when the token ends.
		undo, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		e := revokeMetalJoin(undo, tenant, h.metalNetwork, hold)
		if e == nil {
			e = h.metalNetwork.WithdrawWorkerJoin(undo, hold, "The cluster did not take the token. Ask for another script")
		}
		if e != nil {
			slog.Error("A Metal join token could not be taken back; it ends by itself", "lease", leaseID, "until", until, "err", e)
		}
		return none, upstreamErr("Kubernetes backend", err)
	}
	return metal.WorkerJoin{Intent: hold, Script: script}, nil
}

// lockMetalWorker keeps the passes over the join and over the detach of a machine apart.
func (h *Handler) lockMetalWorker(ctx context.Context, leaseID string, wait time.Duration) (context.Context, func(), bool, error) {
	return h.sdnLock.HoldWork(ctx, "metal-worker:"+leaseID, time.Minute, wait)
}

func metalTenant(ctx context.Context, ks *kamaji.Service, hold metal.WorkerIntent) (*kamajik8s.Client, error) {
	kc, err := ks.TenantKubeconfig(ctx, hold.ProjectID, hold.ClusterID)
	if err != nil {
		return nil, upstreamErr("Kubernetes backend", err)
	}
	tenant, err := kamajik8s.New(string(kc))
	if err != nil {
		return nil, upstreamErr("Kubernetes backend", err)
	}
	return tenant, nil
}

func metalJoinUser(tokenID string) string { return "system:bootstrap:" + tokenID }

// grantMetalJoin lets the group of the token do what "kubeadm join" does: ask for a certificate, look whether the node's
// name is taken, and read the two settings. The group is not among those whose requests the cluster approves by itself,
// and a cluster that would do so gets no token.
func grantMetalJoin(ctx context.Context, tenant *kamajik8s.Client, node, tokenID string) error {
	subjects := []any{map[string]any{"apiGroup": rbacGroup, "kind": "Group", "name": metalJoinGroup}}
	object := func(kind, name, ns string, more map[string]any) map[string]any {
		meta := map[string]any{"name": name}
		if ns != "" {
			meta["namespace"] = ns
		}
		more["apiVersion"], more["kind"], more["metadata"] = rbacGroup+"/v1", kind, meta
		return more
	}
	ref := func(kind, name string) map[string]any {
		return map[string]any{"apiGroup": rbacGroup, "kind": kind, "name": name}
	}
	read := func(resource string, names ...string) map[string]any {
		return map[string]any{"rules": []any{map[string]any{"apiGroups": []string{""}, "resources": []string{resource}, "resourceNames": names, "verbs": []string{"get"}}}}
	}
	for _, o := range []struct {
		plural string
		obj    map[string]any
	}{
		{"clusterrolebindings", object("ClusterRoleBinding", metalJoinRBAC, "", map[string]any{"roleRef": ref("ClusterRole", "system:node-bootstrapper"), "subjects": subjects})},
		{"clusterroles", object("ClusterRole", metalJoinRBAC+"-node", "", read("nodes", node))},
		{"clusterrolebindings", object("ClusterRoleBinding", metalJoinRBAC+"-node", "", map[string]any{"roleRef": ref("ClusterRole", metalJoinRBAC+"-node"), "subjects": subjects})},
	} {
		if err := tenant.ApplyClusterScoped(ctx, rbacGroup, "v1", o.plural, o.obj); err != nil {
			return upstreamErr("Kubernetes backend", err)
		}
	}
	for _, o := range []struct {
		plural string
		obj    map[string]any
	}{
		{"roles", object("Role", metalJoinRBAC, "kube-system", read("configmaps", "kubeadm-config", "kubelet-config"))},
		{"rolebindings", object("RoleBinding", metalJoinRBAC, "kube-system", map[string]any{"roleRef": ref("Role", metalJoinRBAC), "subjects": subjects})},
	} {
		if err := tenant.ApplyCR(ctx, rbacGroup, "v1", o.plural, o.obj); err != nil {
			return upstreamErr("Kubernetes backend", err)
		}
	}
	auto, err := tenant.CanAs(ctx, metalJoinUser(tokenID), []string{"system:bootstrappers", metalJoinGroup, "system:authenticated"},
		kamajik8s.AccessCheck{Verb: "create", Group: "certificates.k8s.io", Resource: "certificatesigningrequests", Subresource: "nodeclient"})
	if err != nil {
		return upstreamErr("Kubernetes backend", err)
	}
	if auto {
		return fmt.Errorf("%w: the cluster approves the certificate requests of every bootstrap token by itself. Remove the role binding that allows this for all bootstrap or signed-in users", metal.ErrConflict)
	}
	return nil
}

func metalJoinToken(id, secret string, until time.Time) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "bootstrap.kubernetes.io/token",
		"metadata": map[string]any{"name": "bootstrap-token-" + id, "namespace": "kube-system"},
		"stringData": map[string]any{
			"description": "ProxCloud: one Metal worker joins", "token-id": id, "token-secret": secret,
			"expiration": until.Format(time.RFC3339), "auth-extra-groups": metalJoinGroup,
			"usage-bootstrap-authentication": "true", "usage-bootstrap-signing": "true",
		},
	}
}

var metalMAC = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)

// renderMetalJoin fills the script. Every value is checked or made here, so the script holds no free text.
func renderMetalJoin(hold metal.WorkerIntent, mac, version, id, secret string, pins []string, until time.Time) (string, error) {
	ip, err := netip.ParseAddr(hold.Binding.IP)
	api, apiErr := netip.ParseAddr(hold.Endpoint)
	mac = strings.ToLower(mac)
	if err != nil || apiErr != nil || !ip.Is4() || !api.Is4() || !metalMAC.MatchString(mac) || hold.NodeName != metal.WorkerNodeName(hold.LeaseID) {
		return "", metal.ErrConflict
	}
	endpoint := net.JoinHostPort(api.String(), "6443")
	// kubeadm reads JSON as the YAML it is.
	config, err := json.MarshalIndent(map[string]any{
		"apiVersion": "kubeadm.k8s.io/v1beta4", "kind": "JoinConfiguration",
		"discovery": map[string]any{"bootstrapToken": map[string]any{"token": id + "." + secret, "apiServerEndpoint": endpoint, "caCertHashes": pins}},
		"timeouts":  map[string]any{"tlsBootstrap": "10m0s"},
		"nodeRegistration": map[string]any{
			"name": hold.NodeName, "criSocket": "unix:///run/containerd/containerd.sock",
			"kubeletExtraArgs": []any{
				map[string]any{"name": "node-ip", "value": ip.String()},
				map[string]any{"name": "node-labels", "value": "proxcloud.io/metal=true," + metalLBExclude + "=true"},
			},
			"taints": []any{map[string]any{"key": "proxcloud.io/metal", "value": "true", "effect": "NoSchedule"}},
		},
	}, "", "  ")
	if err != nil {
		return "", err
	}
	return strings.NewReplacer("@NODE_IP@", ip.String(), "@DATA_MAC@", mac, "@API@", endpoint, "@VERSION@", version, "@TOKEN_ID@", id,
		"@EXPIRES@", until.Format(time.RFC3339), "@EXPIRES_UNIX@", strconv.FormatInt(until.Unix(), 10), "@CONFIG@", string(config)).Replace(metalJoinScript), nil
}

// metalJoinLedger is what a pass writes (metal.Store).
type metalJoinLedger interface {
	metalTokenLedger
	ClaimWorkerRequest(ctx context.Context, hold metal.WorkerIntent, requestUID string) error
	SetWorkerAccess(ctx context.Context, hold metal.WorkerIntent, until time.Time) error
	ActivateWorker(ctx context.Context, hold metal.WorkerIntent, nodeUID string) error
	ExpireWorkerJoin(ctx context.Context, hold metal.WorkerIntent, access bool, reason string) error
}

type metalTokenLedger interface {
	WorkerTokenRevoked(ctx context.Context, hold metal.WorkerIntent) error
}

// RunMetalJoins follows every join that was started, also with the operator routes off: a token must be deleted and a
// node that registers must be seen whatever the settings say now.
func (h *Handler) RunMetalJoins(ctx context.Context) {
	var passes sync.WaitGroup
	defer passes.Wait()
	tick := time.NewTicker(metalJoinEvery)
	defer tick.Stop()
	for {
		holds, err := h.metalNetwork.WorkerJoins(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("Metal joins could not be read; none is followed", "err", err)
		}
		for _, hold := range holds {
			passes.Go(func() {
				if err := h.ReconcileMetalJoin(ctx, hold.LeaseID, hold.RequestID); err != nil && ctx.Err() == nil {
					slog.Error("Metal join pass failed", "lease", hold.LeaseID, "err", err)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// ReconcileMetalJoin is one pass over one join. A pass that finds another one at work leaves.
func (h *Handler) ReconcileMetalJoin(ctx context.Context, leaseID, requestID string) error {
	if h.sdnLock == nil {
		return httpx.NewError(503, 503, "Metal joins are unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ctx, release, ok, err := h.lockMetalWorker(ctx, leaseID, 0)
	if err != nil || !ok {
		return err
	}
	defer release()
	hold, err := h.metalNetwork.WorkerIntent(ctx, leaseID, requestID)
	if err != nil {
		return err
	}
	if hold.TokenID == "" || hold.TokenUntil == nil {
		return nil
	}
	reason, err := h.followMetalJoin(ctx, hold)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reason = metalJoinReason(err)
		if reason != hold.JoinReason {
			slog.Warn("Metal join", "lease", leaseID, "err", err)
		}
		if hold.State == metal.WorkerJoining && time.Now().After(hold.TokenUntil.Add(metalJoinProof)) {
			return h.metalNetwork.ExpireWorkerJoin(ctx, hold, true, "The join ended while the cluster could not be read, so the machine may have access. Detach it")
		}
	}
	if reason == "" || reason == hold.JoinReason {
		return nil
	}
	return h.metalNetwork.NoteWorkerJoin(ctx, hold, reason)
}

func metalJoinReason(err error) string {
	var he *httpx.HTTPError
	switch {
	case errors.As(err, &he):
		return he.Msg
	case errors.Is(err, metal.ErrConflict):
		return err.Error()
	}
	return "The cluster did not answer"
}

func (h *Handler) followMetalJoin(ctx context.Context, hold metal.WorkerIntent) (string, error) {
	es, err := h.esSvc.Get(ctx, hold.ServiceID)
	if err != nil {
		return "", err
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return "", err
	}
	tenant, err := metalTenant(ctx, ks, hold)
	if err != nil {
		return "", err
	}
	// Before the one approval: the same cluster with the same policy, and the machine alone on its open port. The ledger
	// checks the lease, its generation and the project in the transaction that chooses the request.
	bound := func(ctx context.Context) error {
		port, err := h.metalNetwork.Port(ctx, hold.LeaseID)
		if err != nil {
			return err
		}
		if !port.Open() || port.Seen != metal.PortCustomer || !port.Verified {
			return fmt.Errorf("%w: the port of the machine is not verified open", metal.ErrConflict)
		}
		endpoint, err := ks.WorkerEndpoint(ctx, hold.ProjectID, hold.ClusterID)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(hold.Binding.IP)
		if err != nil || endpoint.String() != hold.Endpoint {
			return fmt.Errorf("%w: the cluster API has another address than at the bind", metal.ErrConflict)
		}
		changed, err := ks.SetMetalWorkerPolicy(ctx, hold.ProjectID, hold.ClusterID, hold.ApplicationUID, hold.RequestID, hold.NodeName, ip)
		if err == nil && changed {
			err = fmt.Errorf("%w: the placement of the machine is syncing again", metal.ErrConflict)
		}
		return err
	}
	return stepMetalJoin(ctx, tenant, h.metalNetwork, hold, bound, time.Now())
}

// stepMetalJoin does what one look at the cluster allows, and says what the join waits for.
func stepMetalJoin(ctx context.Context, tenant *kamajik8s.Client, ledger metalJoinLedger, hold metal.WorkerIntent, bound func(context.Context) error, now time.Time) (string, error) {
	expired := !now.Before(*hold.TokenUntil)
	if hold.TokenRevokedAt == nil && (expired || hold.State != metal.WorkerJoining) {
		if err := revokeMetalJoin(ctx, tenant, ledger, hold); err != nil {
			return "", err
		}
	}
	if hold.State != metal.WorkerJoining {
		return "", nil
	}
	all, err := tenant.ListCSRs(ctx)
	if err != nil {
		return "", err
	}
	node, err := tenant.GetClusterScoped(ctx, "", "v1", "nodes", hold.NodeName)
	if err != nil {
		return "", err
	}
	mine := slices.DeleteFunc(all, func(csr map[string]any) bool { return nodeStr(csr, "spec", "username") != metalJoinUser(hold.TokenID) })

	if hold.RequestUID == "" {
		if expired {
			switch {
			case node != nil || slices.ContainsFunc(mine, csrApproved) || now.After(hold.TokenUntil.Add(metalJoinProof)):
				return "", ledger.ExpireWorkerJoin(ctx, hold, true, "The join ended without the portal's approval, and the machine may have access all the same. Detach it")
			case len(mine) > 0:
				return "", ledger.ExpireWorkerJoin(ctx, hold, false, "No certificate request of the script was approved in 30 minutes. Ask for another script")
			}
			return "", ledger.ExpireWorkerJoin(ctx, hold, false, "The script did not reach the cluster in 30 minutes. Ask for another one")
		}
		if len(mine) == 0 {
			return "Waiting for the script to run on the machine", nil
		}
		if len(mine) > 1 {
			return "More than one certificate request came with this token, so none is approved", nil
		}
		if err := checkMetalCSR(mine[0], hold); err != nil {
			slog.Error("A certificate request with a Metal join token was refused", "lease", hold.LeaseID, "err", err)
			return "The certificate request is not the one of this machine, so it is not approved", nil
		}
		if err := bound(ctx); err != nil {
			return "", err
		}
		if err := ledger.ClaimWorkerRequest(ctx, hold, nodeStr(mine[0], "metadata", "uid")); err != nil {
			return "", err
		}
		return "Waiting for the node", approveMetalCSR(ctx, tenant, mine[0])
	}

	for _, csr := range mine {
		if nodeStr(csr, "metadata", "uid") != hold.RequestUID {
			continue
		}
		if !csrDecided(csr) && !expired { // chosen, and then the portal stopped before the approval
			return "Waiting for the node", approveMetalCSR(ctx, tenant, csr)
		}
		if until := csrCertificateEnd(csr); !until.IsZero() && (hold.AccessUntil == nil || !hold.AccessUntil.Equal(until)) {
			if err := ledger.SetWorkerAccess(ctx, hold, until); err != nil {
				return "", err
			}
		}
	}
	reason := "Waiting for the node to register"
	if node != nil {
		uid := nodeStr(node, "metadata", "uid")
		switch {
		case nodeInternalIP(node) != hold.Binding.IP:
			reason = "The node has another address than the lease"
		case !nodeReady(node):
			reason = "Waiting for the node to become ready"
		case uid != "":
			if err := ledger.ActivateWorker(ctx, hold, uid); err != nil {
				return "", err
			}
			if hold.TokenRevokedAt != nil || expired {
				return "", nil
			}
			return "", revokeMetalJoin(ctx, tenant, ledger, hold)
		}
	}
	if now.After(hold.TokenUntil.Add(metalJoinReady)) {
		return "", ledger.ExpireWorkerJoin(ctx, hold, true, "The machine has a certificate of the cluster, but its node was not ready with the leased address in time. Detach it")
	}
	return reason, nil
}

// revokeMetalJoin deletes the token and the rights of its group. A Secret of that name that is not a token of the group
// belongs to somebody else and stays.
func revokeMetalJoin(ctx context.Context, tenant *kamajik8s.Client, ledger metalTokenLedger, hold metal.WorkerIntent) error {
	name := "bootstrap-token-" + hold.TokenID
	_, data, found, err := tenant.GetSecret(ctx, "kube-system", name)
	if err != nil {
		return err
	}
	if found && string(data["auth-extra-groups"]) == metalJoinGroup {
		if err := tenant.DeleteSecret(ctx, "kube-system", name); err != nil {
			return err
		}
	}
	for _, o := range [][2]string{{"clusterrolebindings", metalJoinRBAC}, {"clusterrolebindings", metalJoinRBAC + "-node"}, {"clusterroles", metalJoinRBAC + "-node"}} {
		if err := tenant.DeleteClusterScoped(ctx, rbacGroup, "v1", o[0], o[1]); err != nil {
			return err
		}
	}
	for _, plural := range []string{"rolebindings", "roles"} {
		if err := tenant.DeleteCR(ctx, rbacGroup, "v1", plural, "kube-system", metalJoinRBAC); err != nil {
			return err
		}
	}
	return ledger.WorkerTokenRevoked(ctx, hold)
}

// endMetalJoin is the detach's part: it deletes the token and the requests that nobody has decided on. An approved request
// stays, as the proof that a certificate may exist. Without one the ledger lets go of the token, and nothing has to be
// blocked after the release.
func endMetalJoin(ctx context.Context, tenant *kamajik8s.Client, ledger interface {
	metalTokenLedger
	WithdrawWorkerJoin(ctx context.Context, hold metal.WorkerIntent, reason string) error
}, hold metal.WorkerIntent, now time.Time) error {
	if hold.TokenID == "" {
		return nil
	}
	if hold.TokenRevokedAt == nil {
		if err := revokeMetalJoin(ctx, tenant, ledger, hold); err != nil {
			return err
		}
	}
	all, err := tenant.ListCSRs(ctx)
	if err != nil {
		return err
	}
	access := hold.RequestUID != "" || now.After(hold.TokenUntil.Add(metalJoinProof))
	for _, csr := range all {
		if nodeStr(csr, "spec", "username") != metalJoinUser(hold.TokenID) {
			continue
		}
		if csrApproved(csr) {
			access = true
		} else if err := tenant.DeleteClusterScoped(ctx, "certificates.k8s.io", "v1", "certificatesigningrequests", nodeStr(csr, "metadata", "name")); err != nil {
			return err
		}
	}
	if access {
		return nil
	}
	return ledger.WithdrawWorkerJoin(ctx, hold, "The detach ended the join. It gave no access")
}

func approveMetalCSR(ctx context.Context, tenant *kamajik8s.Client, csr map[string]any) error {
	return tenant.ApproveCSR(ctx, csr, "ProxCloudMetalJoin", "Approved for the machine that is bound to this cluster.")
}

// checkMetalCSR accepts only a kubelet's first client certificate for the expected node, asked for with the token of
// this intent. The API server itself fills in username and groups.
func checkMetalCSR(csr map[string]any, hold metal.WorkerIntent) error {
	spec, _ := csr["spec"].(map[string]any)
	texts := func(v any) (out []string) {
		list, _ := v.([]any)
		for _, x := range list {
			s, _ := x.(string)
			out = append(out, s)
		}
		return out
	}
	usages := texts(spec["usages"])
	switch {
	case csrDecided(csr):
		return errors.New("somebody else already decided on it")
	case nodeStr(csr, "metadata", "uid") == "" || nodeStr(csr, "spec", "username") != metalJoinUser(hold.TokenID) || !slices.Contains(texts(spec["groups"]), metalJoinGroup):
		return errors.New("it did not come with the token of this join")
	case nodeStr(csr, "spec", "signerName") != csrSigner:
		return errors.New("it asks another signer")
	case !slices.Contains(usages, "client auth") || slices.ContainsFunc(usages, func(u string) bool {
		return u != "client auth" && u != "digital signature" && u != "key encipherment"
	}):
		return errors.New("it asks for other usages than a client's")
	}
	raw, err := base64.StdEncoding.DecodeString(nodeStr(csr, "spec", "request"))
	if err != nil {
		return errors.New("it cannot be read")
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return errors.New("it cannot be read")
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return errors.New("it cannot be read")
	}
	if err := req.CheckSignature(); err != nil {
		return errors.New("its signature is wrong")
	}
	if len(req.Subject.Names) != 2 || req.Subject.CommonName != "system:node:"+hold.NodeName || !slices.Equal(req.Subject.Organization, []string{"system:nodes"}) {
		return errors.New("its subject is not the expected node")
	}
	if len(req.DNSNames)+len(req.IPAddresses)+len(req.EmailAddresses)+len(req.URIs) != 0 {
		return errors.New("it names more than the node")
	}
	return nil
}

// csrDecided reports that a request was approved or denied, or that its certificate exists.
func csrDecided(csr map[string]any) bool {
	status, _ := csr["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	return len(conditions) > 0 || csrApproved(csr)
}

func csrApproved(csr map[string]any) bool {
	return nodeConditions(csr, "conditions", "type", "Approved", "status") == "True" || nodeStr(csr, "status", "certificate") != ""
}

func csrCertificateEnd(csr map[string]any) time.Time {
	raw, err := base64.StdEncoding.DecodeString(nodeStr(csr, "status", "certificate"))
	if err != nil {
		return time.Time{}
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return time.Time{}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}
	}
	return cert.NotAfter
}
