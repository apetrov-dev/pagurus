#!/usr/bin/env bash
# Random faults for HOURS on the cloud lab, one judged run.sh segment an hour,
# so a preempted VM costs one segment. Rebuilds a lab that lost a member and
# deletes the VMs at the end.
#   PROJECT=<id> OUT=<dir> lab/cloud/soak.sh [hours]
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
: "${PROJECT:?}" "${OUT:?}"
STATE=${STATE:-$HOME/.local/state/pagurus-cloud}
end=$(($(date +%s) + ${1:-8} * 3600))
mkdir -p "$OUT"
log() { echo "$(date '+%F %T') $*" | tee -a "$OUT/soak.log"; }
trap 'lab/cloud/vms.sh down >>"$OUT/soak.log" 2>&1' EXIT

lab_up() {
  local m
  while read -r m _; do
    timeout 30 ssh -F "$STATE/ssh_config" -o BatchMode=yes "$m" 'systemctl is-active -q pagurus@whoami' </dev/null || return 1
  done <"$STATE/hosts"
}

for ((i = 1; $(date +%s) < end - 600; i++)); do
  if ! lab_up; then
    log "segment $i: (re)building the lab"
    left=$(((end - $(date +%s)) / 60 + 30))
    { lab/cloud/vms.sh down; MAXRUN=${left}m lab/cloud/vms.sh up && ON=ssh timeout 900 lab/up.sh; } >"$OUT/up-$i.log" 2>&1 ||
      { log "segment $i: the lab did not come up"; sleep 300; continue; }
  fi
  for=$(((end - $(date +%s)) / 60 - 5))m
  [ "${for%m}" -le 50 ] || for=50m
  seg=$OUT/seg$i
  OUT=$seg timeout 75m lab/cloud/run.sh -seed "$i" -for "$for" -out "$seg/timeline.jsonl" >"$seg.log" 2>&1
  log "segment $i: exit $?, $(wc -l <"$OUT/seg$i/timeline.jsonl") faults, $(tail -n 2 "$OUT/seg$i/verdict.txt" 2>/dev/null | head -1)"
  # after a failed segment, start the next on fresh VMs
  grep -q 'not settled' "$OUT/seg$i.log" && lab/cloud/vms.sh down >>"$OUT/soak.log" 2>&1
done
log "soak done"
