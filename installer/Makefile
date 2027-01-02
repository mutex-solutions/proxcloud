# ProxCloud installer. One entrypoint, every stage idempotent: see docs/install.md.
#   make install INVENTORY=inventory/mysite
INVENTORY ?= inventory/example
VENV      := $(CURDIR)/.venv
SERVERS   := $(wildcard $(abspath $(INVENTORY))/servers.yml)
PLAYBOOK  := ANSIBLE_CONFIG=$(CURDIR)/ansible.cfg $(VENV)/bin/ansible-playbook -i $(abspath $(INVENTORY))/hosts.yml$(if $(SERVERS), -i $(SERVERS)) -e pc_site_dir=$(abspath $(INVENTORY))
ARGS      ?=

.PHONY: deps preflight install storage-rebench templates upgrade services identity-check add-node remove-node mgmt-scale rustfs-upgrade rustfs-rollback backup-key gateway-move test
$(VENV)/bin/ansible-playbook: requirements.txt
	python3 -m venv $(VENV)
	$(VENV)/bin/pip install -q -r requirements.txt
	touch $@
deps: $(VENV)/bin/ansible-playbook

.PHONY: test-ha
# Local-only: render the pinned chart and exercise the installer with synthetic inputs.
test-ha: deps
	cd ../deploy/charts/proxcloud/charts && sha256sum -c ../charts.sha256
	ANSIBLE_CONFIG=$(CURDIR)/ansible.cfg HA_T3_HELM_CONTRACT=1 $(VENV)/bin/python -B -m unittest discover -s tests -p 'test_*ha*.py'

preflight: deps       ; $(PLAYBOOK) playbooks/00-preflight.yml $(ARGS)
install: deps         ; $(PLAYBOOK) playbooks/site.yml $(ARGS)
# Re-run the fio class suggestion (also part of add-node); never changes a live class.
storage-rebench: deps ; $(PLAYBOOK) playbooks/00-preflight.yml -e pc_rebench=true $(ARGS)
# mgmt-hosts.yml: with mgmt.placement=pve-vm the management hosts are in no inventory file, and stage 25 is not in these runs.
# Build new OS template versions now, even when one exists.
templates: deps       ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/00-preflight.yml playbooks/20-templates.yml -e pc_templates_force=true $(ARGS) -e pc_mgmt_preflight_only=false
# Bump installer/playbooks/group_vars/all/versions.yml first (or -e), then:
# (stage 10 too: a release's grants change with it, e.g. the services token's ISO stores.)
# (stage 55's registry too: it copies the newly pinned sandbox images in and bumps the prepull.)
upgrade: deps         ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/00-preflight.yml playbooks/10-pve-identity.yml playbooks/30-mgmt-cluster.yml playbooks/35-local-images.yml playbooks/40-mgmt-platform.yml playbooks/55-sandbox-cluster.yml playbooks/55-sandbox-registry.yml playbooks/56-sandbox-edge.yml playbooks/60-register.yml $(ARGS) -e pc_mgmt_preflight_only=false
# mode=split: Cluster API, the services cluster and the charts it serves, which `upgrade` leaves alone (docs/install.md).
services: deps        ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/00-preflight.yml playbooks/10-pve-identity.yml playbooks/50-services-cluster.yml playbooks/snat-cleanup.yml $(ARGS) -e pc_mgmt_preflight_only=false
# What stage 10 would grant, align and take away, writing nothing: the items skipped with "does not support check
# mode" are the changes, and the last task prints which ISO stores the services token sees today.
identity-check: deps  ; $(PLAYBOOK) playbooks/10-pve-identity.yml --check -v $(ARGS)
.PHONY: servers server-media
servers: deps         ; @$(VENV)/bin/python servers.py $(abspath $(INVENTORY))
server-media: deps    ; ANSIBLE_HOST_KEY_CHECKING=True $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/73-server-media.yml $(ARGS)
# make add-node NODE=pve4 [NODE_IP=10.0.0.14]: the host must be in the inventory group `pve`.
add-node: deps        ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/mgmt-probe.yml playbooks/70-add-node.yml -e pc_node=$(NODE) $(ARGS)
# Serialize membership removal and inventory updates with the server timer.
remove-node: deps     ; d="$(abspath $(INVENTORY))/generated"; test -d "$$d" || mkdir -m 700 "$$d"; flock "$(abspath $(INVENTORY))/generated/servers.lock" env $(PLAYBOOK) playbooks/71-remove-node.yml -e pc_node=$(NODE) $(ARGS)
# Add the new servers to the inventory group `mgmt` (ssh) or raise mgmt.servers (pve-vm), then:
mgmt-scale: deps      ; $(PLAYBOOK) playbooks/00-preflight.yml playbooks/25-mgmt-vms.yml playbooks/30-mgmt-cluster.yml $(ARGS) -e pc_mgmt_join=true
# One at a time: a second run of the same site waits for the first one (the play locks the VM against other installer hosts).
rustfs-upgrade: deps  ; flock $(abspath $(INVENTORY))/. env $(PLAYBOOK) playbooks/46-rustfs-upgrade.yml $(if $(VERSION),-e pc_rustfs_version=$(VERSION)) $(ARGS)
rustfs-rollback: deps ; flock $(abspath $(INVENTORY))/. env $(PLAYBOOK) playbooks/46-rustfs-upgrade.yml -e pc_rustfs_rollback=true $(ARGS)
# mode=split: a new secret for cnpg-backups-svc, once no database holds its key any more (docs/install.md).
backup-key: deps      ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/mgmt-probe.yml playbooks/47-backup-key.yml $(ARGS)
# mode=split with mgmt.ha: make gateway-move TO=vip|first [CHECK=<cluster id>] (ha-inventory.md).
gateway-move: deps    ; $(PLAYBOOK) playbooks/mgmt-hosts.yml playbooks/mgmt-probe.yml playbooks/48-gateway-address.yml -e pc_gateway_to=$(TO) -e pc_gateway_check=$(CHECK) $(ARGS)
test: deps            ; $(VENV)/bin/python tests/test_filters.py && $(VENV)/bin/python tests/test_identity_migration.py && $(VENV)/bin/python tests/test_icmp_guard.py && $(VENV)/bin/python tests/test_snat_cleanup.py && $(VENV)/bin/python tests/test_gateway_nodes.py && $(VENV)/bin/python tests/test_postgresql_catalog.py && $(VENV)/bin/python tests/test_sandbox_mirror.py && $(VENV)/bin/python tests/test_services_argocd.py && $(VENV)/bin/python tests/test_database_stops.py && $(VENV)/bin/python tests/test_tenant_etcd.py && $(VENV)/bin/python tests/test_services_control_plane.py && $(VENV)/bin/python tests/test_sandbox_cluster.py && $(VENV)/bin/python tests/test_local_images.py && $(VENV)/bin/python tests/test_sdn_apply_check.py && $(VENV)/bin/python tests/test_gpu_scan.py && $(VENV)/bin/python tests/test_remove_node.py && $(VENV)/bin/python tests/test_programs.py && $(VENV)/bin/python tests/test_management.py && $(VENV)/bin/python tests/test_gateway_move.py && $(VENV)/bin/python tests/test_portal_settings.py && $(VENV)/bin/python tests/test_registration.py && $(VENV)/bin/python tests/test_pve_login.py
	$(VENV)/bin/python tests/test_add_node.py && $(VENV)/bin/python tests/test_servers.py && $(VENV)/bin/python tests/test_server_media.py
