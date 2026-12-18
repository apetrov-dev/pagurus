#!/usr/bin/env bash
# A chaos run on the cloud lab that lab/cloud/vms.sh and `ON=ssh lab/up.sh` made:
# record on every member, inject faults, judge the recordings.
#   lab/cloud/run.sh [nemesis flags]     OUT=<dir> for the results
set -euo pipefail
cd "$(dirname "$0")/../.."
STATE=${STATE:-$HOME/.local/state/pagurus-cloud}
OUT=${OUT:-$(mktemp -d)}
mkdir -p "$OUT"
s() { local m=$1; shift; ssh -F "$STATE/ssh_config" -o BatchMode=yes "$m" "$@" </dev/null; }
mapfile -t members < <(awk '{print $1}' "$STATE/hosts")

CGO_ENABLED=0 go build -o "$OUT/recorder" ./lab/cloud/recorder
for m in "${members[@]}"; do
  s "$m" 'systemctl disable --now recorder 2>/dev/null; rm -f /var/tmp/truth.jsonl'
  scp -q -F "$STATE/ssh_config" "$OUT/recorder" "$m:/usr/local/bin/recorder"
  # an enabled unit, not a transient one: recording resumes after a host reset
  s "$m" "printf '%s\n' '[Service]' 'ExecStart=/usr/local/bin/recorder -member $m -prefixes whoami -out /var/tmp/truth.jsonl' 'Restart=always' '[Install]' 'WantedBy=multi-user.target' >/etc/systemd/system/recorder.service && systemctl daemon-reload && systemctl enable --quiet --now recorder"
done

rc=0
go run ./lab/cloud/nemesis -state "$STATE" -out "$OUT/timeline.jsonl" "$@" || rc=$?

args=()
for m in "${members[@]}"; do
  # a member that no longer answers must not cost the others' recordings
  s "$m" 'systemctl disable --quiet --now recorder' || echo "cannot reach $m: its recording is lost" >&2
  scp -q -F "$STATE/ssh_config" "$m:/var/tmp/truth.jsonl" "$OUT/truth-$m.jsonl" || continue
  s "$m" 'journalctl -u pagurus@whoami --no-pager -o short-iso-precise' >"$OUT/agent-$m.log" || true
  args+=("$m=$OUT/truth-$m.jsonl")
done
go run ./lab/cloud/checker "${args[@]}" | tee "$OUT/verdict.txt" || rc=$?
echo "results in $OUT"
exit $rc
