#!/usr/bin/env python3
"""Is everything third-party that the platform installs still current, and what do the scanners know about its images?
(docs/ci-release.md, "Upstream versions and fixes"; stdlib only.)

bom_verify.py proves that the pins of deploy/platform/platform-bom.yaml are still served. This script asks the next
question: does upstream serve something newer? ROWS below has one row per third-party component of the BOM and of what a
site gets beside it (the installer's versions.yml, our charts). Our charts are read twice, in deploy/charts and as
published at the BOM's version, which a site runs. For each version that is pinned it reads:

  versions  the newest release on the line we follow, and since when the pinned one is behind. An image pinned by digest
            whose tag was built again upstream is behind too. GitHub releases, a Helm index or an OCI tag list: read
            without a login, GitHub with the job's own read-only token when GH_TOKEN is set (it raises the limit).
  images    with --trivy, what that version installs (its chart is rendered with `helm template`), by digest, with the
            Trivy call of scan_base_images.py and the gate rules of check_scan_report.py.

A pinned version is `behind` when a newer one is out on its line, or when an image that we build ourselves holds a HIGH
or CRITICAL with a fix. Such a finding in the newest version of the line is listed apart, and so is what has no fix at
all: no newer pin on the line solves either, and neither blocks. A version outside the line is named and not scanned.

deploy/platform/upstream-holds.json names a version that stays behind on purpose: {component, pinned, since, until,
why}. A hold lasts 90 days at most, and 30 when an image of the pinned version has a HIGH or CRITICAL with a fix.

Exit 0: everything could be read, and the BOM is `-dev` or nothing is behind without a hold.
Exit 1: the BOM is a release's and something is behind without a valid hold.
Exit 2: something could not be read (a version list, an image, a pin without a row): never "current".
"""
import argparse
from collections import namedtuple
from concurrent.futures import ThreadPoolExecutor
from datetime import date, datetime, timedelta, timezone
import glob
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.parse
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import bom_verify as bv  # noqa: E402
import check_scan_report as gate  # noqa: E402
import scan_base_images as base  # noqa: E402

HOLDS = "deploy/platform/upstream-holds.json"
HOLD_DAYS, HOLD_DAYS_FIX = 90, 30
OURS = "ghcr.io/mutex-solutions/"
MIRROR = OURS + "charts-mirror"
BUILDPACKS = OURS + "proxcloud-buildpacks-"
HUB, HUB_MIRROR = "registry-1.docker.io", "mirror.gcr.io"
MAX_REPORT = 30000  # two of them have to fit into the 65536 characters of an issue

BOM = bv.BOM
INSTALLER = "installer/playbooks/group_vars/all/versions.yml"
CLUSTER = "deploy/charts/proxmox-kamaji-cluster/values.yaml"
DATABASE = "deploy/charts/database-cluster/templates/_helpers.tpl"
SANDBOX = "deploy/charts/proxcloud-sandbox/values.yaml"
BUILDER = "internal/cloud/sandbox/build.go"
COMPOSE = "deploy/compose/compose.yaml"
IRONIC_COMPOSE = "deploy/compose/compose.ironic.yaml"
IRONIC_CHART = "deploy/charts/proxcloud-ironic/templates/"
IRONIC_DOC = "docs/ironic-packaging.md"
VAULT_CHART = "deploy/charts/proxcloud-vault/"
POSTGRESQL = "ghcr.io/cloudnative-pg/postgresql"
MARIADB = "docker.io/library/mariadb"
HAPROXY = "docker.io/library/haproxy"
OPENBAO = "docker.io/openbao/openbao-distroless"
IRONIC = "quay.io/metal3-io/ironic"
APP = "deploy/charts/proxcloud/values.yaml"
OFFERED = "images/k8s_copy_policy.py"  # every Kubernetes version we have node images for: the newest of each minor counts

_V = r'(?P<v>[^"\'\s,}@]+)'
_AT = r"(?:@(?P<digest>sha256:[0-9a-f]{64}))?"


def key(name):  # a key of the installer's versions.yml
    return INSTALLER, r'^  %s: "?%s' % (name, _V)


def chart(name, path=BOM):  # a chart of the BOM, or of what the cluster chart installs
    return path, r'\b(?:name|chart): %s, version: "?%s' % (name, _V)


def image(repo, path, tag=_V):  # an image reference; its version is the tag
    return path, r'(?P<ref>(?<![\w/.-])%s:%s%s)' % (re.escape(repo), tag, _AT)


def digest_image(repo, path, suffix=""):  # a digest-only reference; a documentation suffix may name its tag
    return path, r"(?P<ref>%s@sha256:[0-9a-f]{64})%s" % (re.escape(repo), suffix)


# name     what a hold and the report call it
# source   where upstream's versions are read: github:<owner>/<repo> (releases), tags:<owner>/<repo>:<prefix> (Git tags),
#          helm:<repository> <chart>, oci:<host>/<path> (tags), sha256sums:<url> (file names)
# line     how many leading numbers of the pinned version stay: 2 = the newest patch of its minor, for a project that
#          maintains several minors; 1 = the newest minor of its major, for one that fixes only its newest; 0 = the
#          newest of all. What is newer outside the line is in the report and never makes a row behind.
# pins     (file, pattern) of every place that pins it: group v, and for an image ref. A digest beside a tag that stands
#          apart from its repository is group digest: the reference is then the first of `images` with that digest.
# images   what a pinned version installs beyond the references in `pins`: {v} is the version, {n} the version without
#          its v, {tag} the version with "-" for "+". A reference to images.<name> of the BOM is "bom:<name>".
# render   the chart to render for its images: "" = the one of `source`, else an oci:// reference; None = no chart.
# sets     the Helm values that decide which images it installs (internal/platformlife/render.go).
# skip     rendered images that this platform does not run, because the BOM names another one or no pod uses them.
# match    the releases that count: a full match of the tag, whose group 1, if any, is the version.
Row = namedtuple("Row", "name source line pins images render sets skip match",
                 defaults=((), None, (), None, r"v?\d+(?:\.\d+)+"))

ROWS = (
    Row("kubernetes", "github:kubernetes/kubernetes", 2,
        ((BOM, r"^kubernetes:\n  version: " + _V), ("installer/playbooks/group_vars/all/defaults.yml", r"^    k8s_version: " + _V),
         (CLUSTER, r'^kubernetesVersion: "%s"' % _V), (OFFERED, r'"(?P<v>1\.\d+\.\d+)"')),
        tuple("registry.k8s.io/kube-%s:v{n}" % part for part in ("apiserver", "controller-manager", "scheduler"))),
    Row("k3s", "github:k3s-io/k3s", 2,
        ((BOM, r"^  k3s:\n    version: " + _V), (BOM, r"github\.com/k3s-io/k3s/releases/download/(?P<v>[^/]+)/"),
         (BOM, r"raw\.githubusercontent\.com/k3s-io/k3s/(?P<v>[^/]+)/"), key("k3s")),
        ("docker.io/rancher/k3s:{tag}",), match=r"v\d+\.\d+\.\d+\+k3s\d+"),
    Row("etcd", "github:etcd-io/etcd", 2,
        ((BOM, r'repository: quay\.io/coreos/etcd, tag: "%s%s' % (_V, _AT)), (INSTALLER, r"^  kamaji_etcd_image_tag: %s%s" % (_V, _AT))),
        ("quay.io/coreos/etcd:{v}",)),
    Row("etcd-defrag", "github:ahrtr/etcd-defrag", 1,
        (image("ghcr.io/ahrtr/etcd-defrag", BOM), image("ghcr.io/ahrtr/etcd-defrag", INSTALLER))),
    Row("kube-vip", "github:kube-vip/kube-vip", 1,
        (image("ghcr.io/kube-vip/kube-vip", BOM), image("ghcr.io/kube-vip/kube-vip", CLUSTER),
         image("ghcr.io/kube-vip/kube-vip", INSTALLER), (INSTALLER, r"^  kube_vip: %s%s" % (_V, _AT))),
        ("ghcr.io/kube-vip/kube-vip:{v}",)),
    # Cluster API and its providers. The clusterctl image holds clusterctl, kubectl and the providers' manifests.
    Row("cluster-api", "github:kubernetes-sigs/cluster-api", 2, ((BOM, r'"(?:cluster-api|kubeadm):' + _V), key("capi")),
        ("bom:clusterctl", "registry.k8s.io/cluster-api/cluster-api-controller:{v}",
         "registry.k8s.io/cluster-api/kubeadm-bootstrap-controller:{v}",
         "registry.k8s.io/cluster-api/kubeadm-control-plane-controller:{v}")),
    Row("cluster-api-proxmox", "github:ionos-cloud/cluster-api-provider-proxmox", 1, ((BOM, r'"proxmox:' + _V), key("capmox")),
        ("bom:capmox",)),
    Row("cluster-api-ipam", "github:kubernetes-sigs/cluster-api-ipam-provider-in-cluster", 1,
        ((BOM, r'"in-cluster:' + _V), key("capi_ipam")),
        ("registry.k8s.io/capi-ipam-ic/cluster-api-ipam-in-cluster-controller:{v}",)),
    Row("cluster-api-kamaji", "github:clastix/cluster-api-control-plane-provider-kamaji", 1,
        ((BOM, r'"kamaji:' + _V), key("capi_kamaji")),
        ("docker.io/clastix/cluster-api-control-plane-provider-kamaji:{v}",)),
    Row("cluster-api-helm", "github:kubernetes-sigs/cluster-api-addon-provider-helm", 1, ((BOM, r'"helm:' + _V), key("caaph")),
        ("registry.k8s.io/cluster-api-helm/cluster-api-helm-controller:{v}",)),
    Row("cluster-autoscaler", "oci:registry.k8s.io/autoscaling/cluster-autoscaler", 2,
        (image("registry.k8s.io/autoscaling/cluster-autoscaler", CLUSTER),)),
    # The charts of the platform.
    Row("argo-cd", "helm:https://argoproj.github.io/argo-helm argo-cd", 1, (chart("argo-cd"), key("argocd_chart")), render="",
        sets=("dex.enabled=false", "notifications.enabled=false")),
    Row("cert-manager", "helm:https://charts.jetstack.io cert-manager", 2,
        (chart("cert-manager"), key("cert_manager_chart"), chart("cert-manager", CLUSTER)), render=""),
    Row("cilium", "helm:https://helm.cilium.io cilium", 2, (chart("cilium"), key("cilium_chart"), chart("cilium", CLUSTER)),
        render="", sets=("hubble.enabled=false",)),
    Row("metallb", "helm:https://metallb.github.io/metallb metallb", 1,
        (chart("metallb"), key("metallb_chart"), chart("metallb", CLUSTER)), render="",
        sets=("speaker.frr.enabled=false", "frrk8s.enabled=false")),
    Row("cloudnative-pg", "helm:https://cloudnative-pg.github.io/charts cloudnative-pg", 1,
        (chart("cloudnative-pg"), key("cnpg_chart"),
         ("deploy/charts/proxcloud/Chart.yaml", r"- name: cloudnative-pg\n    version: " + _V)), render=""),
    Row("barman-cloud", "helm:https://cloudnative-pg.github.io/charts plugin-barman-cloud", 1, (chart("plugin-barman-cloud"), key("barman_plugin_chart")),
        render=""),
    Row("barman-cloud-installer", "github:cloudnative-pg/plugin-barman-cloud", 1, (key("barman_plugin"),),
        ("ghcr.io/cloudnative-pg/plugin-barman-cloud:{v}", "ghcr.io/cloudnative-pg/plugin-barman-cloud-sidecar:{v}")),
    Row("proxmox-csi", "oci:ghcr.io/sergelogvinov/charts/proxmox-csi-plugin", 1,
        (chart("proxmox-csi-plugin"), key("proxmox_csi_chart"), chart("proxmox-csi-plugin", CLUSTER)), render=""),
    # Upstream releases Kamaji and its chart as `edge` builds only.
    Row("kamaji", "github:clastix/kamaji", 0, (chart("kamaji(?:-crds)?"), (INSTALLER, r"^  kamaji_image: %s%s" % (_V, _AT))),
        ("docker.io/clastix/kamaji:{v}",), render="oci://%s/kamaji" % MIRROR, skip=r"etcd", match=r"\d+\.\d+\.\d+-edge"),
    Row("kamaji-etcd", "helm:https://clastix.github.io/charts kamaji-etcd", 1, (chart("kamaji-etcd"), key("kamaji_etcd_chart")),
        render="", skip=r"coreos/etcd|etcd-defrag"),
    Row("rustfs-chart", "helm:https://charts.rustfs.com rustfs", 1, (chart("rustfs"),), render="", skip=r"rustfs/rustfs|busybox",
        sets=("secret.rustfs.access_key=check-access", "secret.rustfs.secret_key=check-secret")),  # it renders with none
    Row("rustfs", "github:rustfs/rustfs", 1, (image("ghcr.io/rustfs/rustfs", BOM), key("rustfs")), ("ghcr.io/rustfs/rustfs:{v}",)),
    Row("mariadb-operator", "helm:https://helm.mariadb.com/mariadb-operator mariadb-operator", 1, (chart("mariadb-operator"),),
        render="", sets=("webhook.cert.certManager.enabled=true",)),
    # What the cluster chart installs in a customer's cluster, and the disk controller beside it.
    Row("proxmox-csi-controller", "oci:ghcr.io/sergelogvinov/proxmox-csi-controller", 1,
        (image("ghcr.io/sergelogvinov/proxmox-csi-controller", CLUSTER),)),
    Row("csi-attacher", "oci:registry.k8s.io/sig-storage/csi-attacher", 1, (image("registry.k8s.io/sig-storage/csi-attacher", CLUSTER),)),
    Row("csi-provisioner", "oci:registry.k8s.io/sig-storage/csi-provisioner", 1,
        (image("registry.k8s.io/sig-storage/csi-provisioner", CLUSTER),)),
    Row("csi-resizer", "oci:registry.k8s.io/sig-storage/csi-resizer", 1, (image("registry.k8s.io/sig-storage/csi-resizer", CLUSTER),)),
    Row("metrics-server", "helm:https://kubernetes-sigs.github.io/metrics-server metrics-server", 1,
        (chart("metrics-server", CLUSTER),), render=""),
    Row("ingress-nginx", "helm:https://kubernetes.github.io/ingress-nginx ingress-nginx", 1, (chart("ingress-nginx", CLUSTER),),
        render=""),
    Row("nginx-gateway-fabric", "oci:ghcr.io/nginx/charts/nginx-gateway-fabric", 1, (chart("nginx-gateway-fabric", CLUSTER),),
        ("ghcr.io/nginx/nginx-gateway-fabric/nginx:{v}",), render=""),  # the proxy itself is in a custom resource
    Row("gateway-api", "github:kubernetes-sigs/gateway-api", 1,
        (("deploy/charts/proxmox-kamaji-cluster/templates/gateway-api.yaml", r"files/gateway-api/(?P<v>v[0-9.]+)/"),)),
    Row("csi-driver-nfs", "helm:https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/master/charts csi-driver-nfs", 1,
        (chart("csi-driver-nfs", CLUSTER),), render=""),
    Row("nvidia-device-plugin", "helm:https://nvidia.github.io/k8s-device-plugin nvidia-device-plugin", 1,
        (chart("nvidia-device-plugin", CLUSTER),), render=""),  # only beside a node group with GPUs
    # The images of the managed databases.
    Row("postgresql", "oci:ghcr.io/cloudnative-pg/postgresql", 1,
        tuple(image(POSTGRESQL, path, r"(?P<v>[0-9.]+-standard-trixie)")
              for path in (DATABASE, APP, "internal/cloud/dbaas/extension_prewarm.go")),
        match=r"\d+\.\d+-standard-trixie"),
    Row("postgresql-debian11", "oci:ghcr.io/cloudnative-pg/postgresql", 1,  # databases made before postgresql.osBase
        (image("ghcr.io/cloudnative-pg/postgresql", DATABASE, r'(?P<v>[0-9.]+)(?=")'),), match=r"\d+\.\d+"),
    Row("percona-server", "oci:docker.io/percona/percona-server", 2, (image("docker.io/percona/percona-server", DATABASE),),
        match=r"\d+\.\d+\.\d+-\d+(?:\.\d+)?"),
    Row("percona-xtrabackup", "oci:docker.io/percona/percona-xtrabackup", 2, (image("docker.io/percona/percona-xtrabackup", DATABASE),),
        match=r"\d+\.\d+\.\d+-\d+(?:\.\d+)?"),
    Row("percona-haproxy", "oci:docker.io/percona/haproxy", 2,
        (image("docker.io/percona/haproxy", "deploy/charts/database-cluster/templates/mysql/perconaservermysql.yaml"),)),
    Row("mariadb", "oci:" + MARIADB, 2,
        (image(MARIADB, DATABASE), image(MARIADB, "deploy/charts/database-cluster/templates/mariadb/mariadb.yaml"),
         image(MARIADB, "internal/cloud/dbaas/mariadb_plugins.go"),
         digest_image(MARIADB, IRONIC_CHART + "database.yaml"), digest_image(MARIADB, IRONIC_COMPOSE),
         digest_image(MARIADB, IRONIC_DOC, r"` \(registry tag `" + _V + r"`\)")), match=r"\d+\.\d+\.\d+"),
    Row("valkey", "oci:docker.io/valkey/valkey", 2, (image("docker.io/valkey/valkey", DATABASE),), match=r"\d+\.\d+\.\d+"),
    Row("ferretdb", "oci:ghcr.io/ferretdb/ferretdb", 2,
        (image("ghcr.io/ferretdb/ferretdb", DATABASE),
         (DATABASE, r"(?P<ref>ghcr\.io/ferretdb/postgres-documentdb:[0-9.-]+-ferretdb-%s)" % _V)), match=r"\d+\.\d+\.\d+"),
    Row("haproxy-databases", "oci:docker.io/library/haproxy", 2,
        (image("docker.io/library/haproxy", "deploy/charts/database-cluster/values.yaml"),), match=r"\d+\.\d+(?:\.\d+)?-alpine"),
    # Vault uses the same HAProxy digest as the S3 gateway; the gateway's README names its tag.
    Row("haproxy", "oci:" + HAPROXY, 2,
        (digest_image(HAPROXY, "deploy/charts/proxcloud-services-gateway/values.yaml"),
         digest_image(HAPROXY, "deploy/charts/proxcloud-services-gateway/README.md", r"` \(HAProxy\s+" + _V),
         digest_image(HAPROXY, VAULT_CHART + "templates/edge.yaml"),
         digest_image(HAPROXY, VAULT_CHART + "templates/native.yaml"),
         digest_image(HAPROXY, "internal/platformlife/vault_native.go")), match=r"\d+\.\d+\.\d+"),
    Row("openbao", "github:openbao/openbao", 2,
        (digest_image(OPENBAO, VAULT_CHART + "templates/server.yaml"),
         digest_image(OPENBAO, VAULT_CHART + "README.md", r"` \(registry tag `" + _V + r"`\)"))),
    # Track Metal3's image releases, not the embedded Ironic server version.
    Row("ironic", "oci:" + IRONIC, 1,
        (digest_image(IRONIC, IRONIC_CHART + "_helpers.tpl"), digest_image(IRONIC, IRONIC_COMPOSE),
         digest_image(IRONIC, IRONIC_DOC, r"` \(registry tag `" + _V + r"`\)")), match=r"release-\d+\.\d+(?:\.\d+)?"),
    # Registries and the sandbox stack.
    Row("zot", "github:project-zot/zot", 1,
        (image("ghcr.io/project-zot/zot-minimal-linux-amd64", "deploy/charts/proxcloud-registry/values.yaml"),
         image("ghcr.io/project-zot/zot-minimal-linux-amd64", INSTALLER))),
    Row("registry", "oci:docker.io/library/registry", 1, (image("docker.io/library/registry", "installer/playbooks/templates/registry.yml.j2"),),
        match=r"\d+\.\d+\.\d+"),
    Row("agent-sandbox", "github:kubernetes-sigs/agent-sandbox", 1,
        tuple(image("registry.k8s.io/agent-sandbox/agent-sandbox-controller", path + "/agent-sandbox/sandbox-with-extensions.yaml")
              for path in ("deploy/charts/proxcloud-sandbox/files", "deploy/sandbox-cluster"))),
    Row("gvisor", "tags:google/gvisor:release-", 0,  # a package for the machines, no image
        tuple((path, r'RUNSC_VERSION, value: "%s"' % _V) for path in
              ("deploy/charts/proxcloud-sandbox/templates/node.yaml", "deploy/sandbox-cluster/node-setup.yaml")),
        match=r"release-(\d{8}\.\d+)"),
    Row("busybox", "oci:docker.io/library/busybox", 1,
        (image("docker.io/library/busybox", SANDBOX), image("docker.io/library/busybox", "deploy/sandbox-cluster/registry.yaml"),
         image("docker.io/library/busybox", "deploy/sandbox-cluster/node-setup.yaml"),
         image("docker.io/library/busybox", "deploy/sandbox-cluster/telemetry.yaml")),
        match=r"\d+\.\d+"),
    Row("busybox-keycloak", "oci:docker.io/library/busybox", 1,  # Keycloak's pod waits with it for the database
        ((APP, r'repository: docker\.io/busybox\n      tag: "%s"' % _V),), match=r"\d+\.\d+"),
    Row("pause", "oci:registry.k8s.io/pause", 1, (image("registry.k8s.io/pause", SANDBOX), image("registry.k8s.io/pause", INSTALLER))),
    Row("kaniko", "github:osscontainertools/kaniko", 1,
        (image("ghcr.io/osscontainertools/kaniko", BUILDER),
         image("ghcr.io/osscontainertools/kaniko", "internal/cloud/sandbox/function_build_pod.go"))),
    Row("curl", "oci:docker.io/curlimages/curl", 0, (image("curlimages/curl", BUILDER),), match=r"\d+\.\d+\.\d+"),
    Row("crane", "github:google/go-containerregistry", 1,
        (image("gcr.io/go-containerregistry/crane", BUILDER, r"(?P<v>v[0-9.]+)"),
         image("gcr.io/go-containerregistry/crane", BUILDER, r"(?P<v>debug)"))),
    # The portal's own installation.
    Row("keycloak", "github:keycloak/keycloak", 2,
        (key("keycloak"), image("quay.io/keycloak/keycloak", COMPOSE), (APP, r'^    tag: "(?P<v>\d+\.\d+\.\d+)"')),
        ("quay.io/keycloak/keycloak:{v}",)),
    Row("keycloakx-chart", "helm:https://codecentric.github.io/helm-charts keycloakx", 1,
        (("deploy/charts/proxcloud/Chart.yaml", r"- name: keycloakx\n    version: " + _V),)),  # runs the Keycloak image above
    Row("keycloak-config-cli", "github:adorsys/keycloak-config-cli", 1,
        (image("docker.io/adorsys/keycloak-config-cli", COMPOSE), image("docker.io/adorsys/keycloak-config-cli", APP)),
        match=r"v?(\d+\.\d+\.\d+)(?:-\d+\.\d+\.\d+)?"),
    Row("traefik", "github:traefik/traefik", 1, (image("traefik", COMPOSE),)),
    # The database of a Compose install. Dependabot opens the pull request that moves it; this row says when it is late.
    # The tag has a dot, so that postgres:5432 of an address is no pin.
    Row("postgres-compose", "oci:docker.io/library/postgres", 1, (image("postgres", COMPOSE, r"(?P<v>\d+\.[\w.-]+)"),),
        match=r"\d+\.\d+-alpine"),
    Row("dockerfile", "oci:docker.io/docker/dockerfile", 1,
        tuple(("deploy/" + path, r"^# syntax=(?P<ref>docker\.io/docker/dockerfile:(?P<v>\d+\.\d+\.\d+)@sha256:[0-9a-f]{64})$")
              for path in ("Dockerfile", "sandbox-proxy.Dockerfile", "sandbox-runtime.Dockerfile", "sandbox-import.Dockerfile",
                           "templates/mcp-gateway/Dockerfile", "security/gh/Dockerfile")), match=r"\d+\.\d+\.\d+"),
    Row("helm", "github:helm/helm", 1, (key("helm"),)),  # on the management host, no image
    Row("packer", "github:hashicorp/packer", 1, (key("packer"),)),
    Row("packer-plugin-proxmox", "github:hashicorp/packer-plugin-proxmox", 1, (key("packer_plugin_proxmox"),)),
    # The installer must use the cluster's major and minor, not a newer minor's ISO.
    Row("proxmox-ve-iso", "sha256sums:https://enterprise.proxmox.com/iso/SHA256SUMS", 2, (key("pve_iso"),),
        match=r"proxmox-ve_(\d+\.\d+-\d+)\.iso"),
)


def rows_for(bom_text):
    # A BOM without Buildpacks has neither pin. Once it names either, require both.
    if not re.search(r"^  buildpacks(?:Builder|Run):", bom_text, re.M):
        return ROWS
    return ROWS + tuple(Row("buildpacks-" + kind, "oci:docker.io/paketobuildpacks/" + kind + "-jammy-full", 0,
                            (image(BUILDPACKS + kind, BOM),), match=r"\d+\.\d+\.\d+") for kind in ("builder", "run"))


def own_build(ref):
    return ref.startswith(OURS) and not ref.startswith((MIRROR + "/", BUILDPACKS))


# Images in which Trivy finds neither an OS nor a package list, so that a scan of them says nothing.
UNREADABLE = {name: "one C program without package data" for name in ("pause", "busybox", "busybox-keycloak")}

# Where a third-party pin may stand (uncovered() below), and the pins that need no row.
SEARCHED = (BOM, INSTALLER, "deploy/**/*Dockerfile", "deploy/charts/*/values.yaml", "deploy/charts/*/Chart.yaml", "deploy/charts/*/templates/**/*.*",
            "deploy/charts/*/files/agent-sandbox/*.yaml", "deploy/sandbox-cluster/**/*.yaml", COMPOSE, IRONIC_COMPOSE,
            "installer/playbooks/templates/*", "internal/cloud/**/*.go", "internal/platformlife/*.go")
NOT_SEARCHED = {"internal/platformlife/plan.go": "the moves from one BOM to the next, which its tests compare with the BOM"}
# A file that repeats an image of a chart: that one digest needs no row there, every other pin in the file does. Up to 0.17
# the program gave the S3 gateway the image of its chart, and the daily run reads those branches with this script.
COPIED = {"internal/platformlife/objectstore_run.go": "deploy/charts/proxcloud-services-gateway/values.yaml"}
NO_ROW = {
    "rabbitmq_operator": "a historical pin, never installed",
    "proxcloud": "our own release",
    "postgresql": "Bitnami subchart, off by default, for development only",
    "rabbitmq": "Bitnami subchart, off by default, for development only",
    "registry.k8s.io/autoscaling/cluster-autoscaler:v": "the guess for a minor without a pinned image; the pinned ones have the row",
}
# An image reference with its registry and with a tag, a digest or both.
_REF = r"(?<![\w/.@-])(?:[a-z0-9-]+\.)+[a-z]{2,}/[\w./-]+(?::\w[\w.-]*(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})"
_PINS = (
    re.compile(_REF),
    re.compile(r'\bimage: "?((?:[\w-]+/)?[\w-]+:[\w.-]+(?:@sha256:[0-9a-f]{64})?)"?\s*$', re.M),  # a short Docker Hub name
    re.compile(r'"([\w-]+/[\w-]+:[\w.-]+@sha256:[0-9a-f]{64})"'),
    re.compile(r'\b(?:name|chart): ([\w-]+), version: "?[^",}]+'),
    re.compile(r"^  - name: ([\w-]+)\n    version: \S+", re.M),  # a subchart
    re.compile(r'\btag: "?(v?\d[^"\s,}]*)'),  # the tag in a field of its own, beside its repository or the subchart's
)
_OUR_CHARTS = re.compile(r"\{repo(?:URL)?: \"?(?:oci://)?ghcr\.io/mutex-solutions/charts\"?, [^}]*\}")
_COMMENTS = re.compile(r"(^|(?<=\s))(?:#|//|\{\{-? ?/\*).*$", re.M)


class Unreadable(Exception):
    pass


# What one component may raise without ending the check: the component is unreadable then.
GUARDED = (Unreadable, bv.VerifyError, gate.InvalidReport, OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError)


def numbers(version):
    """The version as numbers, without the zeros at its end: v1.36.8+k3s1 -> (1, 36, 8, 3, 1); () for a word."""
    found = [int(n) for n in re.findall(r"\d+", version)]
    while found and found[-1] == 0:
        found.pop()
    return tuple(found)


def uncommented(path, text):
    """The text with its comments blanked (every offset stays), so that an example in a comment is no pin."""
    if path.endswith("Dockerfile"):  # The syntax directive selects an image; the bases are checked separately.
        return text.partition("\n")[0] if text.startswith("# syntax=") else ""
    return text if path.endswith(".md") else _COMMENTS.sub(lambda m: " " * len(m.group()), text)


def same_line(row, a, b):
    pad = (0,) * row.line
    return (numbers(a) + pad)[:row.line] == (numbers(b) + pad)[:row.line]


def installed(template, version):
    return template.format(v=version, n=version.lstrip("v"), tag=version.replace("+", "-"))


def pins(roots, rows, older=False):
    """[{row, version, places, refs}], one per component and pinned version. roots[0] is the tree, the others hold a
    published chart of ours each. A pattern that finds nothing in the tree raises: a pin that moved to another place must
    not leave the check unseen. `older`: the tree is a branch older than this script, which has not every component;
    uncovered() still names every pin there that no row reads."""
    texts, found, unnamed = {}, {}, []
    for row, (path, pattern), root in ((r, pin, root) for r in rows for pin in r.pins for root in roots):
        file = Path(root, path)
        if file not in texts:
            texts[file] = uncommented(path, file.read_text(encoding="utf-8")) if file.is_file() else ""
        matches = [m.groupdict() for m in re.finditer(pattern, texts[file], re.M)]
        if not matches and root == roots[0] and not older:
            raise Unreadable("%s: no pin of %s where its row in bom_upstream.py says" % (path, row.name))
        if path == OFFERED:
            newest = {numbers(m["v"])[:2]: m for m in sorted(matches, key=lambda m: numbers(m["v"]))}
            matches = list(newest.values())
        for match in matches:
            version, ref = urllib.parse.unquote(match.get("v") or ""), match.get("ref")
            if match.get("digest") and not ref:
                ref = "%s@%s" % (installed(row.images[0], version), match["digest"])
            if not version:
                unnamed.append((row, path, ref))
                continue
            entry = found.setdefault((row.name, version), {"row": row, "version": version, "places": [], "refs": []})
            entry["places"] += [path] if path not in entry["places"] else []
            entry["refs"] += [ref] if ref and ref not in entry["refs"] else []
    for row, path, ref in unnamed:  # The documented tag must name the exact digest that runs.
        named = next((e for e in found.values() if e["row"] is row and ref in e["refs"]), None)
        if not named:
            raise Unreadable("%s pins %s, and no place in the row of %s names the version of that digest" % (path, ref, row.name))
        named["places"] += [path] if path not in named["places"] else []
    return list(found.values())


def published_charts(root, up, folder):
    """([root of each], [problem]) of our charts as the BOM pins them, each unpacked under `folder` at its path in this
    repository. That is what a site installs; deploy/charts holds what the next version of the chart will."""
    roots, problems = [], []
    for item in {i["ref"]: i for i in bv.parse_bom((Path(root) / BOM).read_text(encoding="utf-8"))[1]}.values():
        if not item["ref"].startswith(OURS + "charts/") or item["digest"] == "pending":  # only a -dev BOM may say pending
            continue
        try:
            host, path, _, _ = split_ref(item["ref"])
            manifest = json.loads(up.blob(host, path, "manifests/" + item["digest"], item["digest"])[1])
            layer, = (base.digest(x["digest"]) for x in manifest["layers"] if x["mediaType"].endswith("chart.content.v1.tar+gzip"))
            target = Path(folder, str(len(roots)))
            with tarfile.open(fileobj=io.BytesIO(up.blob(host, path, "blobs/" + layer, layer)[1]), mode="r:gz") as archive:
                archive.extractall(target / "deploy/charts", filter="data")
            roots.append(target)
        except (*GUARDED, tarfile.TarError) as error:
            problems.append("%s: %s" % (item["ref"], str(error) or type(error).__name__))
    return roots, problems


def uncovered(root, rows):
    """["path line N: text"] of every third-party pin in SEARCHED that no row reads and NO_ROW does not name."""
    patterns, missing = {}, []
    for row in rows:
        for path, pattern in row.pins:
            patterns.setdefault(path, []).append(pattern)
    files = sorted({os.path.relpath(p, root) for g in SEARCHED for p in glob.glob(str(Path(root) / g), recursive=True)})
    for path in files:
        if path.endswith("_test.go") or path in NOT_SEARCHED or not (Path(root) / path).is_file():
            continue
        raw = (Path(root) / path).read_text(encoding="utf-8")
        spans = [m.span() for pattern in patterns.get(path, ()) for m in re.finditer(pattern, raw, re.M)]
        spans += [m.span() for m in _OUR_CHARTS.finditer(raw)]
        text = uncommented(path, raw)
        source = Path(root, COPIED.get(path, ""))
        copied = re.findall(_REF, source.read_text(encoding="utf-8")) if source.is_file() else []
        things = [(m.start(), m.end(), m.group(m.lastindex or 0)) for p in _PINS for m in p.finditer(text)]
        if path == INSTALLER:
            # The digest of a download is no version: the row is the one of the version beside it.
            things += [(m.start(), m.end(), m.group(1)) for m in
                       re.finditer(r'^  (?!\w+_sha256: [0-9a-f]{64}\b)(\w+): "?[\w./-]*\d\S*', text, re.M)]
        if path == BOM:
            things += [(m.start(), m.end(), m.group()) for m in re.finditer(r'"[\w-]+:v\d[^"]*"', text)]
            starts = [0] + [m.end() for m in re.finditer("\n", text)]
            things += [(m.start(), m.end(), m.group().strip()) for m in re.finditer(r"^ +version: \S+", text, re.M)]
            for item in bv.parse_bom(raw)[1]:
                start, end = starts[item["line"] - 1], starts[item["line"]]
                if item["kind"] == "url":  # the address alone, so that a second download on the line is not covered by the first
                    start = raw.index(item["ref"], start)
                    end = start + len(item["ref"])
                things.append((start, end, item["ref"]))
        for start, end, name in things:
            # RFC 2606: nothing is published under .invalid, such a name is a placeholder (the buildpack layouts).
            if name in copied or own_build(name) or re.match(r"[\w.-]+\.invalid/", name) or (path == INSTALLER and OURS in text[start:end]):
                continue
            if not ({name, re.split("[:@]", name)[0]} & set(NO_ROW) or any(a < end and start < b for a, b in spans)):
                missing.append("%s line %d: %s" % (path, raw.count("\n", 0, start) + 1, name))
    return sorted(set(missing))


class Follow(urllib.request.HTTPRedirectHandler):
    """https redirects only, and the token stays with the host it was given for (registry.k8s.io and every blob
    redirect). What an answer without a token can change is caught by its digest: see Upstream.blob()."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not newurl.startswith("https://"):
            raise bv.VerifyError("%s redirects to %s, which is not https://" % (req.full_url, newurl))
        new = super().redirect_request(req, fp, code, msg, headers, newurl)
        if new is not None and urllib.parse.urlsplit(newurl).netloc != urllib.parse.urlsplit(req.full_url).netloc:
            new.remove_header("Authorization")
        return new


def split_ref(ref):
    """(host, path, tag, digest) of an image reference as Docker reads it."""
    name, _, digest = ref.partition("@")
    host, _, path = name.partition("/")
    if not path or not re.search(r"[.:]", host):
        host, path = "docker.io", name if "/" in name else "library/" + name
    path, _, tag = path.partition(":")
    return HUB if host == "docker.io" else host, path, tag or ("" if digest else "latest"), digest


class Upstream:
    """The version lists and the image manifests, each read once."""

    def __init__(self, opener, token=""):
        self.opener, self.token, self.cache = opener, token, {}

    def _json(self, url):
        headers = {"Accept": "application/vnd.github+json"}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        status, resp, body = bv.fetch(self.opener, url, headers)
        if status != 200:
            raise Unreadable("%s: HTTP %d%s" % (url, status, " (the limit without GH_TOKEN is 60 an hour)" if status == 403 else ""))
        return json.loads(body), resp

    def github(self, repo, wanted):
        """Releases, newest first, page by page until every pinned version was seen."""
        found = []
        for page in range(1, 21):
            batch, _ = self._json("https://api.github.com/repos/%s/releases?per_page=100&page=%d" % (repo, page))
            found += [(r["tag_name"], r["published_at"]) for r in batch if not r["draft"] and not r["prerelease"]]
            if len(batch) < 100 or {numbers(v) for v in wanted if numbers(v)} <= {numbers(tag) for tag, _ in found}:
                break
        return found

    def git_tags(self, repo, prefix):
        found, url = [], "https://api.github.com/repos/%s/git/matching-refs/tags/%s?per_page=100" % (repo, prefix)
        while url:
            batch, resp = self._json(url)
            found += [(r["ref"][len("refs/tags/"):], None) for r in batch]
            link = re.search(r'<([^>]+)>; rel="next"', resp.get("Link") or "")
            url = link.group(1) if link else None
        return found

    def helm(self, repo, name):
        if repo not in self.cache:
            status, _, body = bv.fetch(self.opener, repo.rstrip("/") + "/index.yaml")
            if status != 200:
                raise Unreadable("%s/index.yaml: HTTP %d" % (repo, status))
            self.cache[repo] = body.decode("utf-8", "replace")
        return [(e["version"], e.get("created")) for e in bv.index_entries(self.cache[repo], name) if e.get("version")]

    def oci_tags(self, ref):
        host, path, _, _ = split_ref(ref)
        found, url = [], "https://%s/v2/%s/tags/list?n=1000" % (host, path)
        for _ in range(100):
            status, resp, body = bv.oci_request(self.opener, url)
            if status != 200:
                raise Unreadable("%s: HTTP %d" % (url, status))
            found += [(tag, None) for tag in json.loads(body).get("tags") or ()]
            link = re.search(r'<([^>]+)>; *rel="?next"?', resp.get("Link") or "")
            if not link:
                return found
            url = urllib.parse.urljoin(url, link.group(1))
        raise Unreadable("%s: more than 100 pages of tags" % ref)

    def versions(self, row, wanted):
        """[(version, tag, date or None)] of the releases that count."""
        kind, _, where = row.source.partition(":")
        if kind == "github":
            listed = self.github(where, wanted)
        elif kind == "tags":
            listed = self.git_tags(*where.split(":"))
        elif kind == "helm":
            listed = self.helm(*where.split(" "))
        elif kind == "sha256sums":
            status, _, body = bv.fetch(self.opener, where)
            if status != 200:
                raise Unreadable("%s: HTTP %d" % (where, status))
            listed = [(name, None) for name in re.findall(r"(?m)^[a-f0-9]{64} [ *](\S+)$", body.decode())]
        else:
            listed = self.oci_tags(where)
        found = []
        for tag, day in listed:
            match = re.fullmatch(row.match, tag)
            if match:
                found.append((match.group(1) if match.lastindex else tag, tag, day))
        if not found:
            raise Unreadable("%s lists no release" % row.source)
        return found

    def blob(self, host, path, what, digest=None):
        status, _, body = bv.oci_request(self.opener, "https://%s/v2/%s/%s" % (host, path, what), {"Accept": bv.ACCEPT})
        if status != 200:
            raise Unreadable("%s/%s %s: HTTP %d" % (host, path, what, status))
        got = "sha256:" + hashlib.sha256(body).hexdigest()
        if digest and got != digest:
            raise Unreadable("%s/%s %s: the registry sent other bytes" % (host, path, what))
        return got, body

    def resolve(self, ref):
        """{digest, platform, config, host, built, name}: the linux/amd64 image of a reference; `name` is what Trivy is given.

        Docker Hub allows 100 anonymous manifest reads an hour per address, which a hosted runner shares with others. It
        does not count a HEAD: Docker Hub itself says which digest a tag has, and what that digest holds is read from
        Google's public mirror when it has it. The bytes are compared with the digest wherever they come from."""
        if ref not in self.cache:
            host, path, tag, digest = split_ref(ref)
            hosts = [host]
            if host == HUB:
                hosts = [HUB_MIRROR, HUB]
                digest = digest or bv.oci_digest(self.opener, "%s/%s:%s" % (host, path, tag))
            for host in hosts:
                try:
                    got, body = self.blob(host, path, "manifests/" + (digest or tag), digest or None)
                    manifest, platform = json.loads(body), got
                    if "manifests" in manifest:
                        platform = base.select_manifest(manifest)
                        manifest = json.loads(self.blob(host, path, "manifests/" + platform, platform)[1])
                    break
                except (Unreadable, bv.VerifyError):
                    if host == hosts[-1]:
                        raise
            self.cache[ref] = {"digest": got, "platform": platform, "config": base.digest(manifest["config"]["digest"]),
                               "host": host, "built": (manifest.get("annotations") or {}).get("org.opencontainers.image.created"),
                               "name": "%s/%s@%s" % ("docker.io" if host == HUB else host, path, platform)}
        return self.cache[ref]

    def created(self, ref):
        """The day an image or a chart was built, or None: a reproducible build says 1970."""
        found = self.resolve(ref)
        if day_of(found["built"]):
            return day_of(found["built"])
        body = self.blob(found["host"], split_ref(ref)[1], "blobs/" + found["config"], found["config"])[1]
        return day_of(json.loads(body).get("created"))


def day_of(stamp):
    match = re.match(r"(20[0-9]{2}-[0-9]{2}-[0-9]{2})", stamp or "")
    return match.group(1) if match and match.group(1) > "2015" else None


def judge_version(entry, listed, up):
    """Fills in newer, since, newest and rebuilt of one pinned version."""
    row, pinned = entry["row"], entry["version"]
    if pinned.endswith("-alpine"):  # 3.0-alpine follows its line by itself, 3.0.33-alpine does not: compared with tags of the same form
        listed = [r for r in listed if r[0].count(".") == pinned.count(".")] or listed
    entry.update(newer=None, since=None, newest=max(listed, key=lambda r: numbers(r[0]))[0], rebuilt=None)
    match = re.fullmatch(row.match, pinned)
    here = numbers(match.group(1) if match and match.lastindex else pinned)
    if here:
        if here not in {numbers(r[0]) for r in listed}:
            raise Unreadable("%s does not list the pinned version %s" % (row.source, pinned))
        ahead = sorted((r for r in listed if same_line(row, r[0], pinned) and numbers(r[0]) > here), key=lambda r: numbers(r[0]))
        if ahead:
            entry["newer"] = ahead[-1][0]
            days = [day_of(r[2]) for r in ahead if r[2]]
            if not days and row.source.startswith("oci:"):
                days = [up.created(row.source[len("oci:"):] + ":" + ahead[0][1])]
            if row.source.startswith("tags:"):  # gVisor's version is its date
                days = [re.sub(r"(\d{4})(\d\d)(\d\d).*", r"\1-\2-\3", ahead[0][0])]
            entry["since"] = min((d for d in days if d), default=None)
    if not entry["newer"]:
        for ref in entry["refs"]:
            name, _, digest = ref.partition("@")
            if ":" not in name.rpartition("/")[2]:  # For a digest-only ref, version is the documented tag.
                name += ":" + pinned
            if not digest:
                continue
            key = "digest"
            if name.startswith(BUILDPACKS):
                # We mirror only linux/amd64. Compare with that upstream manifest, not the tag's index.
                name, key = row.source.removeprefix("oci:") + ":" + pinned, "platform"
            current = up.resolve(name)[key]
            if current != digest:
                entry["rebuilt"], entry["since"] = current, up.created(name)


# ---- images

_RENDERED = (re.compile(r'\bimage:\s*["\']?([\w./-]+[:@][\w.:@-]+)'),
             re.compile(r'(?:value:\s*|image[\w-]*[=:]\s*|IMAGE[\w-]*[=:]\s*)["\']?(' + _REF + ")"))


def rendered_images(text, skip=None):
    found = {ref for pattern in _RENDERED for ref in pattern.findall(uncommented("rendered.yaml", text))}
    if not found:
        raise Unreadable("the rendered chart names no image")  # every chart of ROWS has one: then the pattern is wrong
    return sorted(ref for ref in found if not (skip and re.search(skip, ref)))


def render(row, version):
    """The text of the row's chart at one version, by `helm template`."""
    kind, _, where = row.source.partition(":")
    if row.render or kind == "oci":
        args = [row.render or "oci://" + where]
    else:
        repo, name = where.split(" ")
        args = [name, "--repo", repo]
    argv = ["helm", "template", "check", *args, "--version", version, "--namespace", "check", "--kube-version", "1.36.8"]
    for value in row.sets:
        argv += ["--set", value]
    for attempt in range(3):
        done = subprocess.run(argv, capture_output=True, text=True, timeout=180)
        if done.returncode == 0:
            return done.stdout
        time.sleep(2 ** attempt)
    raise Unreadable("helm template of %s %s: %s" % (row.name, version, done.stderr.strip()[-300:]))


def images_of(entry, bom_text, chart_text=render):
    """The references of the images one pinned version installs."""
    row, version = entry["row"], entry["version"]
    refs = list(entry["refs"])
    for template in row.images:
        if template.startswith("bom:"):
            match = re.search(r'^  %s: "([^"]+)"' % template[len("bom:"):], bom_text, re.M)
            if not match:
                raise Unreadable("the BOM has no images.%s" % template[len("bom:"):])
            refs.append(match.group(1))
        elif not (refs and split_ref(refs[0])[1] == split_ref(template.partition(":")[0])[1]):  # the pinned digest wins
            refs.append(installed(template, version))
    if row.render is not None:
        refs += rendered_images(chart_text(row, version), row.skip)
    return list(dict.fromkeys(refs))


# Images whose OS Trivy names without reading its packages, as the scan of the base images knows them (LANG_ONLY_OS there).
LANG_ONLY = {ref.partition("@")[0]: base.LANG_ONLY_OS[name] for name, ref, *_ in base.TARGETS if name in base.LANG_ONLY_OS}


def scan(ref, up, trivy, runner=subprocess.run, now=None):
    """{ref, name, fixable, unfixed, eol} of one image."""
    resolved = up.resolve(ref)
    lang_only_os = LANG_ONLY.get(resolved["name"].partition("@")[0])
    for attempt in range(3):  # a download that broke off leaves no report
        with tempfile.TemporaryDirectory() as folder:
            output = Path(folder, "scan.json")
            # The layer cache on disk takes one Trivy at a time; the one in memory lets several run side by side.
            done = runner(base.trivy_command(trivy, output, resolved["name"]), capture_output=True, text=True, timeout=900,
                          env={**os.environ, "TRIVY_CACHE_BACKEND": "memory"})
            # --exit-on-eol 1: an exit code of 1 with a complete report is an old OS, which validate_report reads too.
            if done.returncode in (0, 1) and output.is_file():
                result = gate.validate_report(gate.load_json(output), resolved["config"], now, os_required=False,
                                              lang_only_os=lang_only_os)
                break
        time.sleep(2 ** attempt)
    else:
        raise Unreadable("trivy: " + (done.stderr or "").strip()[-300:])
    if done.returncode and not result.eol:
        raise Unreadable("trivy: " + (done.stderr or "").strip()[-300:])
    found = {"ref": ref, "name": resolved["name"], "eol": result.eol, "fixable": [], "unfixed": []}
    for finding in (*result.blocking, *result.tracked):  # a finding without a fix blocks nothing here, whatever its review date
        item = [finding["id"], finding["severity"], finding["package"], finding["installed"], finding["fixed"]]
        kind = found["fixable" if finding["fixed"] else "unfixed"]
        if item not in kind:
            kind.append(item)
    return found


# ---- holds and the verdict

def load_holds(text):
    """The holds, each checked on its own; raises on anything that is not a complete, dated reason."""
    data = json.loads(text, object_pairs_hook=base.unique_object)
    found = {}
    for hold in data["holds"]:
        if set(hold) != {"component", "pinned", "since", "until", "why"} or not all(isinstance(v, str) for v in hold.values()):
            raise Unreadable("%s: a hold has exactly component, pinned, since, until and why" % HOLDS)
        name = (hold["component"], hold["pinned"])
        since, until = date.fromisoformat(hold["since"]), date.fromisoformat(hold["until"])
        if name in found:
            raise Unreadable("%s: two holds of %s %s" % (HOLDS, *name))
        if len(hold["why"].split()) < 4:
            raise Unreadable("%s: the hold of %s %s does not say why" % (HOLDS, *name))
        if not timedelta(0) < until - since <= timedelta(days=HOLD_DAYS):
            raise Unreadable("%s: the hold of %s %s must end after its start and within %d days" % (HOLDS, *name, HOLD_DAYS))
        found[name] = dict(hold, since=since, until=until)
    return found


def holds_of(root, older=False):
    path = Path(root) / HOLDS
    return {} if older and not path.is_file() else load_holds(path.read_text(encoding="utf-8"))


def verdict(entry, holds, today):
    """(state, why) of one entry: current | behind (blocks a release) | held | unreadable."""
    if entry.get("errors"):
        return "unreadable", "; ".join(entry["errors"])
    images = entry.get("images", ())
    ours = any(own_build(i["ref"]) and i["fixable"] for i in images)  # our build: a fix needs no upstream release
    if not (entry["newer"] or entry["rebuilt"] or ours):
        return "current", ""
    hold = holds.get((entry["row"].name, entry["version"]))
    if not hold:
        return "behind", "no hold"
    if hold["since"] > today or hold["until"] < today:
        return "behind", "its hold ran from %s to %s" % (hold["since"], hold["until"])
    if any(i["fixable"] for i in images) and hold["until"] - hold["since"] > timedelta(days=HOLD_DAYS_FIX):
        return "behind", "its hold is longer than the %d days a security fix may wait" % HOLD_DAYS_FIX
    return "held", "until %s: %s" % (hold["until"], hold["why"])


def check(root, up, trivy=None, chart_text=render, scanner=None, now=None, workers=min(8, os.cpu_count() or 4), older=False):
    """(release, entries, problems): the whole check. Nothing raises past here for one component: it is unreadable then."""
    now = now or datetime.now(timezone.utc)
    bom_text = (Path(root) / BOM).read_text(encoding="utf-8")
    release = bv.parse_bom(bom_text)[0]
    rows = rows_for(bom_text)
    holds = holds_of(root, older)
    with tempfile.TemporaryDirectory() as folder:
        published, problems = published_charts(root, up, folder)
        for tree in (root, *published):
            problems += ["no row in bom_upstream.py: %s%s" % ("" if tree == root else "published ", thing) for thing in uncovered(tree, rows)]
        entries = pins((root, *published), rows, older)
    scanner = scanner or (lambda ref: scan(ref, up, trivy, now=now))

    def attempt(entry, work):
        try:
            return work()
        except GUARDED as error:
            entry.setdefault("errors", []).append("%s" % (str(error) or type(error).__name__))

    by_row = {}
    for entry in entries:
        by_row.setdefault(entry["row"].name, []).append(entry)

    def versions(group):
        row = group[0]["row"]
        listed = attempt(group[0], lambda: up.versions(row, {e["version"] for e in group}))
        for entry in group:
            if listed is None:
                entry["errors"] = group[0]["errors"]
            else:
                attempt(entry, lambda: judge_version(entry, listed, up))

    with ThreadPoolExecutor(workers) as pool:
        list(pool.map(versions, by_row.values()))
        if trivy:
            readable = [e for e in entries if e["row"].name not in UNREADABLE]
            wanted = dict(zip(map(id, readable), pool.map(
                lambda e: attempt(e, lambda: images_of(e, bom_text, chart_text)) or [], readable)))
            refs = sorted({ref for found in wanted.values() for ref in found})

            def one(ref):
                try:
                    return scanner(ref)
                except GUARDED as error:
                    return "%s: %s" % (ref, str(error) or type(error).__name__)

            scans = dict(zip(refs, pool.map(one, refs)))
            for entry in readable:
                done = [scans[ref] for ref in wanted[id(entry)]]
                entry["images"] = [s for s in done if isinstance(s, dict)]
                errors = [s for s in done if isinstance(s, str)]
                if errors:
                    entry.setdefault("errors", []).extend(errors)
    today = now.astimezone(timezone.utc).date()
    for entry in entries:
        entry["state"], entry["why"] = verdict(entry, holds, today)
    problems += ["%s: %s %s is not pinned any more, remove its hold" % (HOLDS, *name)
                 for name in sorted(set(holds) - {(e["row"].name, e["version"]) for e in entries})]
    return release, entries, problems


# ---- the report

def clean(text):
    """Text of a registry or of the vulnerability database inside a code span: no character that ends it."""
    return "`%s`" % (re.sub(r"[^\w.,:/+~@() -]", "?", str(text))[:200] or "?")


def advisories(images, kind):
    """["CRITICAL `CVE` `package installed, fixed in version`"] of several images, CRITICAL first. An advisory has one line
    for each package and fix it names: one of them does not say what the others need."""
    found = {(item[1] != "CRITICAL", item[0], *item[2:]) for image_ in images for item in image_[kind]}
    return ["%s %s %s" % ("HIGH" if high else "CRITICAL", clean(number),
                          clean("%s %s" % (package, installed_) + (", fixed in " + fixed if fixed else "")))
            for high, number, package, installed_, fixed in sorted(found)]


def counted(images, kind):
    ids = {(i[0], i[1]) for image_ in images for i in image_[kind]}
    critical = sum(severity == "CRITICAL" for _, severity in ids)
    return "%d CRITICAL, %d HIGH" % (critical, len(ids) - critical)


def report(tree, commit, release, entries, problems, scanned, now, named=None):
    """The report as Markdown; `named` limits the advisories named for one pinned version (None = all of them)."""
    by = {state: [e for e in entries if e["state"] == state] for state in ("behind", "held", "unreadable", "current")}

    def title(e):
        beyond = e["state"] == "current" and numbers(e["version"]) and numbers(e["newest"]) > numbers(e["version"])
        return "%s %s" % (clean(e["row"].name), clean(e["version"])) + (" (newest of all %s)" % clean(e["newest"]) if beyond else "")

    lines = ["## %s" % clean(tree), "",
             "Commit `%s`, BOM release %s, checked %s UTC. %d pinned versions: %d behind, %d held back with a reason, %d could "
             "not be read, %d current." % (commit[:12], clean(release), now.strftime("%Y-%m-%d %H:%M"), len(entries),
                                          *(len(by[s]) for s in ("behind", "held", "unreadable", "current"))), ""]
    if not scanned:
        lines += ["**The images were not scanned in this run.**", ""]
    if by["behind"] or by["held"]:
        lines += ["| Component | Pinned | Newest on its line | Behind since | Fixes for its images | Newest of all | State |",
                  "|---|---|---|---|---|---|---|"]
        for e in by["behind"] + by["held"]:
            target = clean(e["newer"]) if e["newer"] else "the same tag, built again" if e["rebuilt"] else "our build: build it again"
            fixes = counted(e["images"], "fixable") if e.get("images") else "no image" if scanned else "not scanned"
            lines.append("| %s | %s | %s | %s | %s | %s | %s |" % (
                clean(e["row"].name), clean(e["version"]), target, e["since"] or "not published", fixes, clean(e["newest"]),
                "**behind**, " + e["why"] if e["state"] == "behind" else "held " + re.sub(r"[|\n<>\[\]@]", " ", e["why"])))
        lines.append("")
    if by["unreadable"] or problems:
        lines += ["### Could not be read", ""]
        lines += ["- %s: %s" % (title(e), clean(e["why"])) for e in by["unreadable"]] + ["- " + clean(p) for p in problems] + [""]

    def section(heading, text, chosen, kind):
        chosen = [e for e in chosen if any(i[kind] for i in e.get("images", ()))]
        if not chosen:
            return []
        out = ["### " + heading, ""] + ([text, ""] if text else [])
        for e in chosen:
            out.append("- %s: %s" % (title(e), counted(e["images"], kind)))
            found = advisories(e["images"], kind)
            out += ["  - " + line for line in found[:named]]
            out += ["  - and %d more lines, in the report of the run" % (len(found) - named)] if named is not None and found[named:] else []
        return out + [""]

    lines += section("HIGH and CRITICAL with a fix, in what is behind", "", by["behind"] + by["held"], "fixable")
    lines += section("With a fix, in the newest version of the line we follow", "No newer pin on the line solves these, so they "
                     "block nothing. A version named as newest of all is outside the line and was not scanned: it may carry the fix.",
                     by["current"], "fixable")
    old = [e for e in entries if any(i["eol"] for i in e.get("images", ()))]
    if old:
        lines += ["### Images on an OS that gets no more fixes", ""] + ["- " + title(e) for e in old] + [""]
    part = [e for e in entries if any(i["name"].partition("@")[0] in LANG_ONLY for i in e.get("images", ()))]
    if part:
        lines += ["### OS packages NOT scanned", "", "The scanner does not read the packages of their OS, only those of the programs in them."] + [
            "- " + title(e) for e in part] + [""]
    if scanned:
        lines += ["### Without a fix", "", "They block nothing."] + [
            "- %s: %s" % (title(e), counted(e["images"], "unfixed")) for e in entries
            if any(i["unfixed"] for i in e.get("images", ()))] + [""]
    lines += ["### Current", "", ", ".join(title(e) for e in by["current"]) or "None.", ""]
    return "\n".join(lines)


def for_issue(*args, limit=MAX_REPORT):
    """The report with as many advisories named as fit into the issue; the counts are always complete."""
    for named in (None, 12, 6, 3, 1, 0):
        text = report(*args, named=named)
        if len(text) <= limit:
            return text
    return text[:limit].rsplit("\n", 1)[0] + "\n\nCut here: the whole list is in the report of the run.\n"


def main(argv=None, opener=None, **injected):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--root", default=str(Path(__file__).resolve().parents[2]))
    parser.add_argument("--tree", default="this checkout", help="the name of the branch in the report")
    parser.add_argument("--older", action="store_true", help="--root is a branch cut before this script: a row without a pin "
                                                             "there is left out, and so are the holds when it has none")
    parser.add_argument("--trivy", help="the Trivy program; without it no image is scanned, and a release's BOM never passes")
    parser.add_argument("--db-metadata", help="metadata.json of Trivy's database, which must be fresh")
    parser.add_argument("--out", help="folder for report.md, issue.md (the same, short enough for the issue), report.json "
                                      "and, when something needs a person, attention")
    args = parser.parse_args(argv)
    now = injected.get("now") or datetime.now(timezone.utc)
    opener = opener or urllib.request.build_opener(Follow).open
    try:
        if args.trivy:
            gate.validate_db(gate.load_json(args.db_metadata), now)
        release, entries, problems = check(args.root, Upstream(opener, os.environ.get("GH_TOKEN", "")), args.trivy,
                                           older=args.older, **injected)
    except GUARDED as error:
        print("FAIL %s" % error)
        return 2
    commit = subprocess.run(["git", "rev-parse", "HEAD"], cwd=args.root, capture_output=True, text=True).stdout.strip() or "unknown"
    parts = (args.tree, commit, release, entries, problems, bool(args.trivy), now)
    print(report(*parts, named=0))
    behind = [e for e in entries if e["state"] == "behind"]
    incomplete = problems or any(e["state"] == "unreadable" for e in entries)
    if args.out:
        out = Path(args.out)
        out.mkdir(parents=True, exist_ok=True)
        (out / "report.md").write_text(report(*parts), encoding="utf-8")
        (out / "issue.md").write_text(for_issue(*parts), encoding="utf-8")
        (out / "report.json").write_text(json.dumps({"commit": commit, "release": release, "problems": problems, "entries": [
            {**{k: v for k, v in e.items() if k != "row"}, "component": e["row"].name} for e in entries]}, indent=1) + "\n", encoding="utf-8")
        if behind or incomplete:
            (out / "attention").write_text("%d behind\n" % len(behind), encoding="utf-8")
    if incomplete:
        print("bom-upstream: something could not be read")
        return 2
    if release.endswith("-dev"):
        print("bom-upstream: %d behind; a release with this BOM would %s" % (len(behind), "be refused" if behind else "pass"))
        return 0
    if not args.trivy:
        print("bom-upstream: a release's BOM needs the scan of its images (--trivy)")
        return 2
    print("bom-upstream: " + ("%d behind without a valid hold: move the pin, or say why in %s" % (len(behind), HOLDS) if behind
                              else "every row is current or held back with a reason"))
    return 1 if behind else 0


if __name__ == "__main__":
    sys.exit(main())
