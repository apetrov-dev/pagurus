#!/usr/bin/env bash
# The lab's members as GCP VMs that delete themselves.
#   PROJECT=<id> lab/cloud/vms.sh up|down     then: ON=ssh lab/up.sh
# MEMBERS="name:zone ..." (down removes only these), TYPE, MODEL (SPOT|STANDARD), MAXRUN, STATE (key, ssh_config, hosts).
set -euo pipefail
: "${PROJECT:?PROJECT=<gcp project id> is required}"
MEMBERS=${MEMBERS:-pgl-1:us-west4-a pgl-2:us-west4-b pgl-3:us-west4-c}
TYPE=${TYPE:-e2-medium}
MODEL=${MODEL:-SPOT}
MAXRUN=${MAXRUN:-2h}
STATE=${STATE:-$HOME/.local/state/pagurus-cloud}
g() { gcloud compute --project="$PROJECT" "$@"; }

up() {
  mkdir -p "$STATE"
  [ -f "$STATE/key" ] || ssh-keygen -q -t ed25519 -N '' -C pagurus-lab -f "$STATE/key"
  rm -f "$STATE/hosts" "$STATE/ssh_config" "$STATE/known_hosts"
  local m name zone ips
  for m in $MEMBERS; do
    name=${m%:*} zone=${m#*:}
    # every VM has a time limit: a forgotten lab costs cents
    g instances create "$name" --zone="$zone" --machine-type="$TYPE" \
      --provisioning-model="$MODEL" --max-run-duration="$MAXRUN" --instance-termination-action=DELETE \
      --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
      --boot-disk-size=10GB --boot-disk-type=pd-balanced --no-service-account --no-scopes \
      --metadata=enable-oslogin=FALSE,ssh-keys="root:$(cat "$STATE/key.pub")" \
      --metadata-from-file=startup-script=<(printf '%s\n' '#!/bin/sh' \
        'echo "PermitRootLogin prohibit-password" >/etc/ssh/sshd_config.d/00-lab.conf' 'systemctl reload ssh') \
      --quiet >/dev/null
    ips=$(g instances describe "$name" --zone="$zone" \
      --format='value(networkInterfaces[0].networkIP,networkInterfaces[0].accessConfigs[0].natIP)')
    read -r int ext <<<"$ips"
    echo "$name $int $ext" >>"$STATE/hosts"
    printf 'Host %s %s\n  HostName %s\n  User root\n  IdentityFile %s\n  UserKnownHostsFile %s\n  StrictHostKeyChecking accept-new\n' \
      "$name" "$ext" "$ext" "$STATE/key" "$STATE/known_hosts" >>"$STATE/ssh_config"
    echo "$name $zone $int $ext"
  done
}

down() {
  # only this lab's members: another lab may share the project (a soak's teardown
  # once deleted a one-off run's VMs)
  local m name zone left=""
  for m in $MEMBERS; do
    name=${m%:*} zone=${m#*:}
    if g instances describe "$name" --zone="$zone" --format='value(name)' >/dev/null 2>&1; then
      g instances delete "$name" --zone="$zone" --delete-disks=all --quiet
    fi
  done
  for m in $MEMBERS; do
    left+=$(g instances list --filter="name=${m%:*}" --format='value(name)'; g disks list --filter="name=${m%:*}" --format='value(name)')
  done
  [ -z "$left" ] || { echo "still there: $left" >&2; exit 1; }
  echo "no instances, no disks of this lab"
}

case ${1:-} in up | down) "$1" ;; *) echo "usage: vms.sh up|down" >&2; exit 2 ;; esac
