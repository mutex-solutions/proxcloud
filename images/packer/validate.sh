#!/usr/bin/env bash
# Full expression/plugin validation with documentation-only values; never runs a VM build.
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
export PKR_VAR_proxmox_url=https://pve.invalid/api2/json
export PKR_VAR_token_id=builder@pve!validation
export PKR_VAR_token_secret=validation-only-not-a-credential
export PKR_VAR_node=test-node
export PKR_VAR_base_vmid=9000
export PKR_VAR_vmid=9001
export PKR_VAR_name=validation-image
export PKR_VAR_tags=validation
export PKR_VAR_storage=test-store
export PKR_VAR_bridge=test-bridge
export PKR_VAR_build_ip=192.0.2.40/24
export PKR_VAR_build_gateway=192.0.2.1
export PKR_VAR_nameserver=192.0.2.1

bash ../../.github/scripts/retry.sh packer init .
# Both branches must be evaluated: syntax-only validation misses unknown functions
# hidden behind a nonzero VLAN branch.
for vlan in 0 29; do
  for vars in os/*.pkrvars.hcl; do
    printf '\nValidate %s with fixture VLAN %s\n' "$vars" "$vlan"
    PKR_VAR_vlan="$vlan" packer validate -var-file="$vars" .
  done
done

# The ISO mode (iso/, build.py entries with "iso"): the same two branches. Its communicator reads the private
# key at validation, so a throwaway one is made here; nothing else below is a credential.
private="$(mktemp -d)"
trap 'rm -rf -- "$private"' EXIT
ssh-keygen -q -t ed25519 -N '' -f "$private/key"
export PKR_VAR_ssh_private_key_file="$private/key"
PKR_VAR_ssh_public_key="$(<"$private/key.pub")"
export PKR_VAR_ssh_public_key
export PKR_VAR_iso_storage=test-iso-store
export PKR_VAR_iso_file=test-iso-store:iso/validation.iso
export PKR_VAR_build_mac=02:50:43:00:02:28
export PKR_VAR_build_password=validation-only-not-a-credential
export PKR_VAR_build_password_hash=validation-only-not-a-hash
cd iso
bash ../../../.github/scripts/retry.sh packer init .
for vlan in 0 29; do
  printf '\nValidate iso/ with fixture VLAN %s\n' "$vlan"
  PKR_VAR_vlan="$vlan" packer validate .
done
