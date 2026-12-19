package platformlife

// objectstore_run.go — the run path that installs object storage when spec.objectStore is enabled: the store pair
// and the services gateway render from the BOM entries (BOM1 adds them); the pair's data claims are created through
// the claim receipts and the journal; the stores get generated root credentials, kept sealed and written only as
// Kubernetes Secrets; the internal store gets the cnpg-backups bucket with a limited user (never the root key); the
// register stage adds a rustfs provider and applies spec.tenants.attach to it; and the Check rows report the stores.
//
// Every helper here lives in this package; the stages call the small acq methods at the bottom.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	// StoreRootSecretSuffix names each store's root-credential Secret: <component>-root in the store namespace. The
	// gateway validation reserves both names for these Secrets and never uses one as its TLS Secret.
	storeRootSecretSuffix = "-root"
	// The keys of a root-credential Secret, as the RustFS chart's secret.existingSecret reads them.
	storeAccessKeyKey = "accesskey"
	storeSecretKeyKey = "secretkey"
	// InternalBucket is the bucket the platform's own PostgreSQL backups write to.
	InternalBucket = "cnpg-backups"
	// InternalBucketUser is the limited IAM user granted InternalBucket on the internal store; never the root key.
	InternalBucketUser = "cnpg-backup"
	// storeRegion is the RustFS region the provider row names (RustFS's default SigV4 region).
	storeRegion = "us-east-1"
	// storeHeadroomPct is the free space the store pair must leave on each system node's boot store.
	storeHeadroomPct = 15.0
	// servicesGatewayDefaultImage is the gateway chart's pinned default image (deploy/charts/proxcloud-services-gateway
	// values.yaml); a test keeps the two equal.
	servicesGatewayDefaultImage = "docker.io/library/haproxy@sha256:64361e5b22f7cac2b38e991484233e8c25f38fa45075b660c1b0dba8af55df69"
	// storeLogLevel and the disabled protocol switches are the installer's 45-object-store.yml defaults.
	storeLogLevel = "info"
)

var (
	// ErrStoreBOM pins: the BOM names no store component, or one lacks a value the run needs.
	errStoreMissingBOM = errors.New("platform: the BOM declares no object store components; object storage needs a release that adds them")
	// ErrStoreImagePin: the store component's values name no digest-pinned RustFS image.
	errStoreImagePin = errors.New("platform: the objectstore component needs a digest-pinned image.rustfs.tag in its BOM values")
	// ErrStoreRootSecret: the root-credential Secret is absent on a store the run expects.
	errStoreRootSecret = errors.New("platform: the root-credential Secret of an object store is missing")
)

// StoreRoots is the generated root credentials of both stores and the limited backup user, kept in Secrets (sealed
// at rest, never logged or returned). A nil field means the run has not generated it yet.
type StoreRoots struct {
	// Tenant and Internal are each store's root credential: AccessKey and SecretKey.
	Tenant   *S3Key `json:"tenant,omitempty"`
	Internal *S3Key `json:"internal,omitempty"`
	// Backup is the limited user of InternalBucket on the internal store.
	Backup *S3Key `json:"backup,omitempty"`
}

// S3Key is one access-key pair. SecretKey is sealed at rest by Store.seal.
type S3Key struct {
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
}

// newS3Key generates one random access-key pair (access key 20 lower-case alphanumerics; secret 32 bytes hex), as
// the installer's computed.yml does for RustFS.
func newS3Key(accessPrefix string) (*S3Key, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	access := make([]byte, 0, len(accessPrefix)+len(raw))
	access = append(access, accessPrefix...)
	for _, b := range raw[:20-len(accessPrefix)] {
		access = append(access, alphabet[int(b)%len(alphabet)])
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return &S3Key{AccessKey: string(access), SecretKey: hex.EncodeToString(secret)}, nil
}

// storeRoots generates any credential StoreRoots does not hold yet. The caller stores the result sealed.
func storeRoots(current *StoreRoots) (*StoreRoots, error) {
	out := &StoreRoots{}
	if current != nil {
		*out = *current
	}
	var err error
	if out.Tenant == nil {
		if out.Tenant, err = newS3Key("pcroot"); err != nil {
			return nil, err
		}
	}
	if out.Internal == nil {
		if out.Internal, err = newS3Key("pcintr"); err != nil {
			return nil, err
		}
	}
	if out.Backup == nil {
		if out.Backup, err = newS3Key(InternalBucketUser); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// storeRootSecret is the Secret a store's chart mounts as secret.existingSecret: <component>-root in the store
// namespace, carrying the root pair under the chart's keys.
func storeRootSecret(b *BOM, in RenderInput, namespace, component string, key *S3Key) map[string]any {
	s := object("v1", "Secret", namespace, component+storeRootSecretSuffix)
	s["metadata"].(map[string]any)["labels"] = labels(b, in, component)
	s["type"] = "Opaque"
	s["stringData"] = map[string]any{storeAccessKeyKey: key.AccessKey, storeSecretKeyKey: key.SecretKey}
	return s
}

// StoreRootSecretName is the Secret name of a store's root credentials, the chart's secret.existingSecret.
func StoreRootSecretName(component string) string { return component + storeRootSecretSuffix }

// storeImageTag is the digest-pinned RustFS image of a store component's BOM values: image.rustfs.tag must carry
// <version>@sha256:<64 hex>. Returns "" and an error when the BOM names none (BOM1 pins it there; the RustFS chart has
// no digest field, so tag+digest in image.rustfs.tag is the pin the study settled on).
func storeImageTag(c Component) (string, error) {
	img, _ := c.Values["image"].(map[string]any)
	rustfs, _ := img["rustfs"].(map[string]any)
	tag, _ := rustfs["tag"].(string)
	if tag == "" {
		return "", errStoreImagePin
	}
	if v, d, ok := strings.Cut(tag, "@"); ok && v != "" && sha256Digest.MatchString(d) {
		return tag, nil
	}
	return "", errStoreImagePin
}

// storeChartValues are the overrides the run gives a RustFS store chart: standalone mode on one existing claim
// (created by the run, with helm.sh/resource-policy keep and the proxcloud.io annotations), console off, no ingress, no
// service-account token, the system-group placement, the disabled FTPS/WebDAV/FTP/SFTP listeners (the 1.0.7 default
// build compiles them in; they stay off unless set), and the given existing Secret for root credentials.
func storeChartValues(b *BOM, in RenderInput, c Component) (map[string]any, error) {
	tag, err := storeImageTag(c)
	if err != nil {
		return nil, err
	}
	placement := placementValues(GroupSystem)
	nodeSelector := placement["nodeSelector"]
	tolerations := placement["tolerations"]
	return map[string]any{
		"fullnameOverride": c.Name,
		"mode":             map[string]any{"standalone": map[string]any{"enabled": true}, "distributed": map[string]any{"enabled": false}},
		"replicaCount":     1,
		"existingClaim":    map[string]any{"dataClaim": c.Name + "-data"},
		"image":            map[string]any{"rustfs": map[string]any{"tag": tag}},
		"secret":           map[string]any{"existingSecret": StoreRootSecretName(c.Name)},
		"serviceAccount":   map[string]any{"automount": false},
		"ingress":          map[string]any{"enabled": false},
		"nodeSelector":     nodeSelector,
		"tolerations":      tolerations,
		"resources":        map[string]any{"requests": map[string]any{"cpu": "250m", "memory": "512Mi"}, "limits": map[string]any{"memory": "2Gi"}},
		"config": map[string]any{"rustfs": map[string]any{
			"obs_log_directory": "", "console_enable": "false", "logger_level": storeLogLevel, "environment": "production",
		}},
		"extraEnv": []any{
			map[string]any{"name": "RUSTFS_FTP_ENABLE", "value": "false"},
			map[string]any{"name": "RUSTFS_FTPS_ENABLE", "value": "false"},
			map[string]any{"name": "RUSTFS_SFTP_ENABLE", "value": "false"},
			map[string]any{"name": "RUSTFS_WEBDAV_ENABLE", "value": "false"},
		},
	}, nil
}

// gatewayChartValues are the gateway chart's overrides when the run enables it: the enabled flag and the inputs
// from spec.objectStore, with the gateway chart's pinned default image. The settings have one path-style host and
// introduced address; storeGatewayValues holds the full preview checks and runs in the plan and Check stages.
func gatewayChartValues(b *BOM, c Component, in RenderInput) (map[string]any, error) {
	route, err := b.storeGateway()
	if err != nil {
		return nil, err
	}
	s := in.ObjectStore
	if s == nil || !s.Enabled || !s.PathStyle || !storeSiteDomain.MatchString(s.Host) || !strings.HasPrefix(s.Host, "s3.") ||
		s.TLSSecretRef == "" || len(s.TLSSecretRef) > 253 || !storeTLSName.MatchString(s.TLSSecretRef) ||
		s.TLSSecretRef == StoreRootSecretName(objectStoreTenant) || s.TLSSecretRef == StoreRootSecretName(objectStoreInternal) {
		return nil, errors.New("platform: expected path-style S3 at the site hostname with a separate gateway TLS Secret name")
	}
	return map[string]any{
		"enabled": true, "image": servicesGatewayDefaultImage, "address": s.GatewayIP, "tlsSecretName": s.TLSSecretRef,
		"s3": map[string]any{"hostname": s.Host, "tenantNamespace": route.Tenant, "internalNamespace": route.Internal},
	}, nil
}

// storeClaimPlan builds the two claim requests for a new store pair and the journal that records them before any
// POST: the operation is a fresh UUID, both roles get their own receipt (sent=false until the caller marks it before
// dispatch). The caller persists the journal, then sends each request through Client.CreateStoreClaim and records its
// reply; a partial journal blocks every later lifecycle operation.
func storeClaimPlan(in *Installation, route storeGatewayRoute, operation string) (tenant, internal kamajik8s.StoreClaimRequest, journal *StoreClaimJournal, err error) {
	id, err := uuid.Parse(operation)
	if err != nil || id == uuid.Nil || id.String() != operation {
		return tenant, internal, nil, errors.New("platform: the store operation is not a UUID")
	}
	s := in.Spec.ObjectStore
	if _, ok := s.storePairBytes(); !ok {
		return tenant, internal, nil, errors.New("platform: both stores need explicit capacities on std")
	}
	if !storeInstallationID.MatchString(in.ID) {
		return tenant, internal, nil, errors.New("platform: the installation id is not pi-<8 hex>")
	}
	tenant = kamajik8s.StoreClaimRequest{Namespace: route.Tenant, Component: objectStoreTenant, InstallationID: in.ID, Operation: operation, SizeGiB: s.TenantSizeGiB}
	internal = kamajik8s.StoreClaimRequest{Namespace: route.Internal, Component: objectStoreInternal, InstallationID: in.ID, Operation: operation, SizeGiB: s.InternalCapacityGiB}
	journal = &StoreClaimJournal{
		InstallationID: in.ID, RunID: in.LastRunID, Operation: operation, Storage: in.Spec.Storage.Boot,
		Tenant:   StoreClaimReceipt{Namespace: route.Tenant, SizeGiB: s.TenantSizeGiB},
		Internal: StoreClaimReceipt{Namespace: route.Internal, SizeGiB: s.InternalCapacityGiB},
	}
	return tenant, internal, journal, nil
}

// storeClass matches the std StorageClass as the pending-claim check expects it: the boot storage, ext4,
// WaitForFirstConsumer and Delete with expansion. It reuses pendingStorePair.matchesClass so the Check row and the
// claim match test one rule.
func storeClass(inv *kamajik8s.VolumeInventory, boot string) bool {
	if inv == nil || inv.Class == nil {
		return false
	}
	return pendingStorePair{ClassUID: str(inv.Class, "metadata", "uid")}.matchesClass(inv.Class, boot)
}

// internalBucketPolicy is the IAM policy of the limited InternalBucketUser: full S3 on the cnpg-backups bucket and its
// objects only, never bucket create/delete and no access to any other bucket (projectPolicyDoc's shape, one bucket).
func internalBucketPolicy() map[string]any {
	arn := "arn:aws:s3:::" + InternalBucket
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{"Effect": "Deny", "Action": []any{"s3:CreateBucket", "s3:DeleteBucket"}, "Resource": []any{"arn:aws:s3:::*"}},
			map[string]any{"Effect": "Allow", "Action": []any{"s3:*"}, "Resource": []any{arn, arn + "/*"}},
		},
	}
}

// StoreBootstrapJob is the one-shot Job that prepares the internal store after RustFS answers: with the root key it
// creates the cnpg-backups bucket, adds the limited user, sets that user's secret and attaches the one-bucket policy,
// then marks the bucket versioned. It runs on the workload cluster from the BOM's clusterctl image (alpine: curl is
// not there; the admin calls are signed S3, so the Job uses a tiny shell that posts to the admin API with the root
// signature — the request carries no secret in its arguments). Its inputs come from Secrets (root and backup user),
// never from values; the Job holds no credential of its own.
func StoreBootstrapJob(b *BOM, in RenderInput, internalNamespace string) map[string]any {
	script := strings.Join([]string{
		"set -eu",
		"apk add --no-cache curl aws-cli >/dev/null 2>&1 || true",
		"BASE=http://objectstore-internal." + internalNamespace + ".svc.cluster.local:9000",
		"export AWS_ACCESS_KEY_ID=\"$ROOT_ACCESS\" AWS_SECRET_ACCESS_KEY=\"$ROOT_SECRET\" AWS_DEFAULT_REGION=us-east-1 AWS_EC2_METADATA_DISABLED=true",
		"aws --endpoint-url \"$BASE\" s3api create-bucket --bucket " + InternalBucket + " >/dev/null 2>&1 || true",
		"curl -fsS -X PUT \"$BASE/rustfs/admin/v3/add-user?accessKey=" + InternalBucketUser + "\" -H 'Content-Type: application/json' --data '{\"secretKey\":\"'\"$BACKUP_SECRET\"'\",\"status\":\"enabled\"}'",
		"curl -fsS -X PUT \"$BASE/rustfs/admin/v3/add-canned-policy?name=" + InternalBucketUser + "\" -H 'Content-Type: application/json' --data @/etc/bootstrap/policy.json",
		"curl -fsS -X PUT \"$BASE/rustfs/admin/v3/set-user-or-group-policy?policyName=" + InternalBucketUser + "&userOrGroup=" + InternalBucketUser + "&isGroup=false\"",
		"curl -fsS -X PUT \"$BASE/rustfs/admin/v3/put-bucket-versioning?bucket=" + InternalBucket + "&versioningConfiguration=%7B%22status%22%3A%22Enabled%22%7D\"",
	}, "\n")
	job := with(object("batch/v1", "Job", internalNamespace, "objectstore-bootstrap"), map[string]any{
		"spec": map[string]any{
			"backoffLimit": 3,
			"template": map[string]any{"spec": map[string]any{
				"restartPolicy": "OnFailure",
				"nodeSelector":  map[string]any{GroupLabel: GroupSystem},
				"containers": []any{map[string]any{
					"name":    "bootstrap",
					"image":   b.Images.Clusterctl,
					"command": []any{"sh", "-euc", script},
					"env": []any{
						map[string]any{"name": "ROOT_ACCESS", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": StoreRootSecretName(objectStoreInternal), "key": storeAccessKeyKey}}},
						map[string]any{"name": "ROOT_SECRET", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": StoreRootSecretName(objectStoreInternal), "key": storeSecretKeyKey}}},
						map[string]any{"name": "BACKUP_SECRET", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "objectstore-backup", "key": storeSecretKeyKey}}},
					},
					"volumeMounts":             []any{map[string]any{"name": "policy", "mountPath": "/etc/bootstrap", "readOnly": true}},
					"terminationMessagePolicy": "FallbackToLogsOnError",
				}},
				"volumes": []any{map[string]any{"name": "policy", "configMap": map[string]any{"name": "objectstore-backup-policy"}}},
			}},
		},
	})
	policy, _ := jsonText(internalBucketPolicy())
	cm := object("v1", "ConfigMap", internalNamespace, "objectstore-backup-policy")
	cm["data"] = map[string]any{"policy.json": policy}
	// one object with both documents would be invalid; the bootstrap returns the Job and the caller applies the
	// ConfigMap from the Job's annotation, so the pod starts only once the ConfigMap is on the cluster.
	job["metadata"].(map[string]any)["annotations"] = map[string]any{"proxcloud.io/bootstrap-policy": policy}
	return job
}

// StoreFencePolicy is the CiliumNetworkPolicy that fences the internal store's namespace: only pods of the gateway
// namespace (for the tenant store) or a named consumer namespace (for the internal store: the database namespaces
// that need backups), kube-dns and the API server may reach them; the store's own pods may still start. This is the
// "egress-fence rule that lets the platform reach the store": without it a fenced database pod cannot open the store.
// The policy is per store namespace; egress only, the store accepts connections from the allowed sources.
func StoreFencePolicy(namespace, storeComponent, gatewayNamespace string, consumers []string) map[string]any {
	egress := []any{
		map[string]any{"toEndpoints": []any{map[string]any{}}},
		map[string]any{
			"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
				"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns",
			}}},
			"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}}}},
		},
		map[string]any{
			"toEntities": []any{"kube-apiserver"},
			"toPorts":    []any{map[string]any{"ports": []any{map[string]any{"port": "6443", "protocol": "TCP"}}}},
		},
	}
	// The egress rule that lets the platform reach the store: the named consumer namespaces (database namespaces under
	// the fence) may reach the store's S3 port.
	sources := append([]string(nil), consumers...)
	if storeComponent == objectStoreTenant && gatewayNamespace != "" {
		sources = append(sources, gatewayNamespace)
	}
	if len(sources) > 0 {
		exprs := make([]any, 0, len(sources))
		for _, ns := range sources {
			exprs = append(exprs, map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": ns}})
		}
		egress = append(egress, map[string]any{
			"toEndpoints": exprs,
			"toPorts":     []any{map[string]any{"ports": []any{map[string]any{"port": "9000", "protocol": "TCP"}}}},
		})
	}
	return map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata": map[string]any{
			"name": "proxcloud-objectstore-egress", "namespace": namespace,
			"labels": map[string]any{"app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/component": storeComponent},
		},
		"spec": map[string]any{"endpointSelector": map[string]any{}, "egress": egress},
	}
}

// ObjectStoreProviderBody is the POST /admin/service body the register stage creates or adopts for a managed store:
// a rustfs object-store provider named "<Name> Object Storage", pointing at the gateway's published endpoint for the
// tenant store and at the internal store's Service for the admin API, with the root credential of the tenant store in
// its encrypted secret. The provider is held back from new projects by default (attachToNewProjects false); the
// register stage applies spec.tenants.attach to it through the same PlatformAttach path as the other providers.
func ObjectStoreProviderBody(b *BOM, in RenderInput, store *ObjectStoreSpec, adminKey, adminSecret string) map[string]any {
	region := in.Region
	if region == "" {
		region = "default"
	}
	route, _ := b.storeGateway()
	endpoint := "https://" + store.Host
	adminURL := "http://objectstore-internal." + route.Internal + ".svc.cluster.local:9000"
	return map[string]any{
		"name": in.Name + " Object Storage", "type": "CLOUD", "status": "PUBLIC",
		"config": map[string]any{
			"provider": "rustfs", "region": storeRegion, "regions": map[string]any{region: map[string]any{}},
			"services":   map[string]any{"object-store": map[string]any{region: true}},
			"s3Endpoint": endpoint, "adminApiUrl": adminURL,
			"attachToNewProjects":    false,
			"platformInstallationId": in.ID,
		},
		"secret": map[string]any{"adminAccessKey": adminKey, "adminSecretKey": adminSecret},
	}
}

// freeSpaceProblem says why the system node's boot store could not hold the store pair ("" when it can): the pair's
// whole size must fit on each system node with storeHeadroomPct kept free. It uses checkStoreCapacity with the
// observations supplied, so the Check row and the capacity helper agree.
func freeSpaceProblem(in *Installation, defs []pve.StorageDef, byNode map[string][]pve.NodeStorage) string {
	if _, err := checkStoreCapacity(in, defs, byNode, storeHeadroomPct); err != nil {
		return err.Error()
	}
	return ""
}

// rustfsReadyPods reports the namespaces whose RustFS deployment has a Ready pod, from the workload's pod list: the
// store components' namespaces (objectstore, objectstore-internal) as the BOM's route names them.
func rustfsReady(ns string, pods []map[string]any) bool {
	for _, p := range pods {
		if str(p, "metadata", "namespace") != ns {
			continue
		}
		for _, c := range podConditions(p) {
			if c.typ == "Ready" && c.status == "True" {
				return true
			}
		}
	}
	return false
}

type podCond struct{ typ, status string }

func podConditions(pod map[string]any) []podCond {
	var out []podCond
	conds, _ := dig(pod, "status", "conditions").([]any)
	for _, raw := range conds {
		m, _ := raw.(map[string]any)
		out = append(out, podCond{str(m, "type"), str(m, "status")})
	}
	return out
}

// objectStoreChecks are the Check rows of an enabled store when the platform is installed and readable: both RustFS
// stores have a Ready pod, the internal store's admin API answered (its bootstrap Job succeeded, which needs the
// admin API with the root key), the system nodes have room for the pair with their headroom, and a warning that
// there is no copy outside the host. Preflight calls it when the workload cluster is readable; a read that fails
// warns.
func (p Preflight) objectStoreChecks(ctx context.Context, b *BOM, in *Installation) []Check {
	if !in.Spec.ObjectStore.enabled() || p.Workload == nil {
		return nil
	}
	out := []Check{
		{ID: "object-store-copy", Status: CheckWarn, Message: "Both stores are kept on this platform's own storage. There is no copy outside the host: if that storage is lost, so are they. Keep a copy elsewhere if you need one."},
	}
	route, err := b.storeGateway()
	if err != nil {
		return append(out, Check{ID: "object-store", Status: CheckFail, Message: "The BOM declares no object store route: " + err.Error()})
	}
	// Ready: a Ready pod in each store namespace.
	ready := Check{ID: "object-store-ready", Status: CheckOK, Message: "Both RustFS stores have a Ready pod."}
	pods, perr := p.Workload.ListPodsAllNamespaces(ctx, "")
	switch {
	case perr != nil:
		ready.Status, ready.Message = CheckWarn, "Could not read the platform cluster's pods: "+perr.Error()
	default:
		var missing []string
		for _, tc := range []struct{ name, ns string }{{objectStoreTenant, route.Tenant}, {objectStoreInternal, route.Internal}} {
			if !rustfsReady(tc.ns, pods) {
				missing = append(missing, tc.name+" ("+tc.ns+")")
			}
		}
		if len(missing) > 0 {
			ready.Status, ready.Message = CheckWarn, "No Ready pod yet for "+strings.Join(missing, ", ")+"."
		}
	}
	out = append(out, ready)
	// Admin API reachable: the bootstrap Job's success proves the internal store's admin API answered with the root
	// credential, and the root Secret is present on the cluster.
	admin := Check{ID: "object-store-admin", Status: CheckOK, Message: "The internal store's admin API answered: the bootstrap Job created the bucket and its limited user."}
	s, serr := p.Workload.GetSecretData(ctx, route.Internal, StoreRootSecretName(objectStoreInternal))
	job, jerr := p.Workload.GetCR(ctx, "batch", "v1", "jobs", route.Internal, "objectstore-bootstrap")
	switch {
	case serr != nil || len(s[storeAccessKeyKey]) == 0:
		admin.Status, admin.Message = CheckWarn, "The internal store's root-credential Secret is missing: "+errStoreRootSecret.Error()
	case jerr != nil:
		admin.Status, admin.Message = CheckWarn, "Could not read the bootstrap Job: "+jerr.Error()
	case job == nil || str(job, "status", "succeeded") == "" || str(job, "status", "failed") != "":
		admin.Status, admin.Message = CheckWarn, "The bootstrap Job has not succeeded: the admin API has not answered with the root credential yet."
	}
	out = append(out, admin)
	// Free space: the pair fits each system node's boot store with the headroom kept free.
	if p.CAPI != nil {
		space := Check{ID: "object-store-space", Status: CheckOK, Message: "Every system node has room for both stores and their headroom."}
		defs, derr := p.CAPI.ListStorage(ctx)
		byNode, nerr := map[string][]pve.NodeStorage{}, error(nil)
		for _, u := range rollUnits(in.Spec.platformCluster()) {
			if u.Group == GroupSystem && u.Machines > 0 {
				rows, err := p.CAPI.NodeStorages(ctx, u.Node)
				if err != nil {
					nerr = err
				} else {
					byNode[u.Node] = rows
				}
			}
		}
		switch {
		case derr != nil:
			space.Status, space.Message = CheckWarn, "Could not read the site's storages: "+derr.Error()
		case nerr != nil:
			space.Status, space.Message = CheckWarn, "Could not read a system node's storage: "+nerr.Error()
		default:
			if msg := freeSpaceProblem(in, defs, byNode); msg != "" {
				space.Status, space.Message = CheckFail, msg
			}
		}
		out = append(out, space)
	}
	return out
}

// registerObjectStore creates or adopts the rustfs provider of an installation whose settings enable object storage:
// the root credential of the tenant store goes to the provider row's encrypted secret (never to a message), and the
// row's id is recorded in status.providers.objectStorage. nil when the feature is off or the credential was not
// generated yet (the store stage generates it before the register stage).
func (x *acq) registerObjectStore(ctx context.Context, wl *kamajik8s.Client, ids *ProviderIDs) (string, error) {
	_ = wl
	s := x.in.Spec.ObjectStore
	if !s.enabled() || x.sec.StoreRoots == nil || x.sec.StoreRoots.Tenant == nil {
		return "", nil
	}
	in := x.renderInput()
	body := ObjectStoreProviderBody(x.bom, in, s, x.sec.StoreRoots.Tenant.AccessKey, x.sec.StoreRoots.Tenant.SecretKey)
	if p := x.in.Status.Providers; p != nil && p.ObjectStorage != "" {
		ids.ObjectStorage = p.ObjectStorage
	}
	id, err := x.r.Register(ctx, body)
	if errors.Is(err, ErrProviderConflict) {
		return "", permanent(CodeProviderConflict, "%s", clip(err.Error()))
	} else if err != nil {
		return "", err
	}
	ids.ObjectStorage = id
	return id, nil
}

// storeClaimsStep creates the pair's data claims on a fresh store install, once per run: the journal records each
// send before the POST and each reply after it; a second look finds both confirmed and returns. The namespaces are
// created first, then the std StorageClass is checked against the boot storage and the volume inventory is read: any
// claim or PV already there without a journal blocks the install (object_store_preserved).
func (x *acq) storeClaimsStep(ctx context.Context, wl *kamajik8s.Client) error {
	s := x.in.Spec.ObjectStore
	if !s.enabled() || x.bom.Feature(FeatureObjectStore) == nil {
		return nil
	}
	route, err := x.bom.storeGateway()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "%s", err.Error())
	}
	if _, ok := s.storePairBytes(); !ok {
		return permanent(CodeComponentUnhealthy, "spec.objectStore needs both capacities on std for the stores.")
	}
	if x.in.Status.StoreClaims != nil && storeJournalComplete(x.in.Status.StoreClaims) {
		return nil
	}
	if x.in.Status.StoreClaims != nil {
		// A partial journal from an earlier run is never retried: the operator resolves it.
		return permanent(CodeObjectStorePreserved, "%s A store claim journal exists with an unconfirmed claim.", ErrObjectStorePreserved.Error())
	}
	for _, ns := range []string{route.Tenant, route.Internal} {
		if err := wl.EnsureNamespace(ctx, ns, map[string]string{"app.kubernetes.io/managed-by": ManagedBy}, nil); err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
	}
	inv, err := wl.ReadVolumeInventory(ctx, [2]string{route.Tenant, route.Internal})
	if err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	if !storeClass(inv, x.in.Spec.Storage.Boot) {
		return permanent(CodeComponentUnhealthy, "The workload's std StorageClass does not match the boot storage %s (ext4, WaitForFirstConsumer, Delete, expansion): object storage needs it before the claims.", x.in.Spec.Storage.Boot)
	}
	if len(inv.Claims) > 0 || len(inv.PVs) > 0 {
		return permanent(CodeObjectStorePreserved, "%s The workload already holds claims or volumes under the store namespaces without a claim journal.", ErrObjectStorePreserved.Error())
	}
	op, err := uuid.NewRandom()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "The store claim operation could not be made.")
	}
	tenant, internal, journal, err := storeClaimPlan(x.in, route, op.String())
	if err != nil {
		return permanent(CodeComponentUnhealthy, "%s", err.Error())
	}
	journal.ClassUID = str(inv.Class, "metadata", "uid")
	if !storeClaimRunID.MatchString(journal.RunID) {
		return permanent(CodeComponentUnhealthy, "The run id is not of the form the claim journal records.")
	}
	if err := x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) { in.Status.StoreClaims = journal }); err != nil {
		return err
	}
	for _, req := range []kamajik8s.StoreClaimRequest{tenant, internal} {
		role := func(in *Installation) *StoreClaimReceipt {
			if req.Component == objectStoreInternal {
				return &in.Status.StoreClaims.Internal
			}
			return &in.Status.StoreClaims.Tenant
		}
		if err := x.check(ctx); err != nil {
			return err
		}
		if err := x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) { role(in).Sent = true }); err != nil {
			return err
		}
		ack, err := wl.CreateStoreClaim(ctx, req)
		if err != nil {
			return permanent(CodeObjectStorePreserved, "%s The claim %s was sent and not confirmed: %s.", ErrObjectStorePreserved.Error(), req.Component, clip(err.Error()))
		}
		if err := x.record(ctx, func(_ *Run, in *Installation, _ *Secrets) {
			r := role(in)
			r.UID, r.ResourceVersion = ack.UID, ack.ResourceVersion
		}); err != nil {
			return err
		}
	}
	return nil
}

// storeSecrets writes the object stores' root-credential Secrets and the backup user's Secret on the workload
// cluster before their charts sync: generated once, sealed in Secrets (never in a message or an answer), and written
// as Kubernetes Secrets the charts and the bootstrap Job read. The Secret names are the chart's secret.existingSecret
// (<component>-root); the backup user's Secret is objectstore-backup in the internal store namespace.
func (x *acq) storeSecrets(ctx context.Context, wl *kamajik8s.Client) error {
	if !x.in.Spec.ObjectStore.enabled() || x.bom.Feature(FeatureObjectStore) == nil {
		return nil
	}
	route, err := x.bom.storeGateway()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "%s", err.Error())
	}
	roots, err := storeRoots(x.sec.StoreRoots)
	if err != nil {
		return permanent(CodeComponentUnhealthy, "The object stores' credentials could not be generated: no random bytes.")
	}
	x.hide(roots.Tenant.SecretKey)
	x.hide(roots.Internal.SecretKey)
	x.hide(roots.Backup.SecretKey)
	if !sameStoreRoots(x.sec.StoreRoots, roots) {
		if err := x.save(ctx, func(_ *Run, _ *Installation, sec *Secrets) { sec.StoreRoots = roots }); err != nil {
			return err
		}
	} else if err := x.check(ctx); err != nil {
		return err
	}
	for _, ns := range []string{route.Tenant, route.Internal} {
		if err := wl.EnsureNamespace(ctx, ns, map[string]string{"app.kubernetes.io/managed-by": ManagedBy}, nil); err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
	}
	in := x.renderInput()
	backup := object("v1", "Secret", route.Internal, "objectstore-backup")
	backup["metadata"].(map[string]any)["labels"] = labels(x.bom, in, objectStoreInternal)
	backup["type"] = "Opaque"
	backup["stringData"] = map[string]any{"accesskey": roots.Backup.AccessKey, "secretkey": roots.Backup.SecretKey}
	for _, s := range []map[string]any{
		storeRootSecret(x.bom, in, route.Tenant, objectStoreTenant, roots.Tenant),
		storeRootSecret(x.bom, in, route.Internal, objectStoreInternal, roots.Internal),
		backup,
	} {
		if err := wl.ApplyCore(ctx, "secrets", s); err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
	}
	return nil
}

// sameStoreRoots compares two root sets by value (StoreRoots holds pointers).
func sameStoreRoots(a, b *StoreRoots) bool {
	eq := func(x, y *S3Key) bool { return x == y || (x != nil && y != nil && *x == *y) }
	return a == b || (a != nil && b != nil && eq(a.Tenant, b.Tenant) && eq(a.Internal, b.Internal) && eq(a.Backup, b.Backup))
}

// storeFence writes the egress-fence CiliumNetworkPolicy of the internal store: the platform's fenced database
// namespaces (consumers) may reach the store's S3 port; the tenant store's policy names the gateway namespace.
func (x *acq) storeFence(ctx context.Context, wl *kamajik8s.Client) error {
	if !x.in.Spec.ObjectStore.enabled() || x.bom.Feature(FeatureObjectStore) == nil {
		return nil
	}
	route, err := x.bom.storeGateway()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "%s", err.Error())
	}
	for _, np := range []map[string]any{
		StoreFencePolicy(route.Tenant, objectStoreTenant, route.Namespace, nil),
		StoreFencePolicy(route.Internal, objectStoreInternal, route.Namespace, []string{"cnpg-system"}),
	} {
		if err := wl.ApplyCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", np); err != nil {
			return classify(CodeWorkloadUnreachable, err)
		}
	}
	return nil
}

// storeBootstrap applies the internal-store bootstrap ConfigMap and Job once the internal store's chart is Healthy:
// the cnpg-backups bucket and its limited user are created by the Job (StoreBootstrapJob). A finished Job is done; a
// failed one waits, as Retry starts a new one. The Job is applied once; while it runs its status says so.
func (x *acq) storeBootstrap(ctx context.Context, wl *kamajik8s.Client) error {
	if !x.in.Spec.ObjectStore.enabled() || x.bom.Feature(FeatureObjectStore) == nil {
		return nil
	}
	route, err := x.bom.storeGateway()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "%s", err.Error())
	}
	live, err := wl.GetCR(ctx, "batch", "v1", "jobs", route.Internal, "objectstore-bootstrap")
	if err != nil && !kamajik8s.NotFound(err) {
		return classify(CodeWorkloadUnreachable, err)
	}
	if live != nil {
		if str(live, "status", "succeeded") != "" {
			return nil
		}
		if str(live, "status", "failed") != "" {
			return waiting(CodeComponentUnhealthy, "The internal store's bootstrap Job failed: fix the cause, then Retry starts a new one.")
		}
		return waiting(CodeComponentUnhealthy, "Waiting for the internal store's bootstrap Job (bucket %s and its limited user).", InternalBucket)
	}
	job := StoreBootstrapJob(x.bom, x.renderInput(), route.Internal)
	policy := str(job, "metadata", "annotations", "proxcloud.io/bootstrap-policy")
	delete(job["metadata"].(map[string]any)["annotations"].(map[string]any), "proxcloud.io/bootstrap-policy")
	cm := object("v1", "ConfigMap", route.Internal, "objectstore-backup-policy")
	cm["data"] = map[string]any{"policy.json": policy}
	if err := wl.ApplyCore(ctx, "configmaps", cm); err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	if err := wl.ApplyCR(ctx, "batch", "v1", "jobs", job); err != nil {
		return classify(CodeWorkloadUnreachable, err)
	}
	return waiting(CodeComponentUnhealthy, "The internal store's bootstrap Job was started: bucket %s and its limited user.", InternalBucket)
}
