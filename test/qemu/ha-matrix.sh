#!/usr/bin/env bash
# Run the same fresh clusters locally and in the nested KVM job.
set -euo pipefail
suite=${1:?ha-cluster or ha-restore}
logs=${2:?new log directory}
shift 2
mkdir "$logs"
unset SRV_HA_TAKEOVER SRV_HA_LIVE SRV_HA_LIVE_EXIT SRV_HA_FAULT SRV_HA_RESTORE SRV_HA_PRECOPY
failed=0
run() {
  local name=$1
  shift
  echo "$(date -u +%FT%TZ) START $name"
  if python3 -Bu test/qemu/run.py ha-cluster --logs "$logs/$name" "$@" 2>&1 | tee "$logs/$name.log" &&
    check_result "$logs/$name.log" "$name"; then
    echo "PASS $name" >> "$logs/results"
  else
    echo "FAIL $name" >> "$logs/results"
    failed=1
  fi
  tail -1 "$logs/results"
}

check_result() {
  case "$2" in
    'reverse precopy') grep -q '^PASS ha-thin-reference a ' "$1" || return 1 ;;
    ha-live-policy-directory)
      grep -q '^PASS ha-thin-reference b ' "$1" &&
        grep -q '^PASS ha-rollback-restore directory ' "$1" || return 1 ;;
  esac
  if [[ $2 == handoffs ]]; then
    grep -Fxq 'PASS ha-bench smoke 4' "$1"
  elif [[ $suite == ha-cluster ]]; then
    grep -Fxq "PASS ha-cluster $2" "$1"
  else
    grep -q "^PASS ha-manual-delta-restore $SRV_HA_RESTORE " "$1" || return 1
    if [[ $marker == ha-live-policy ]]; then
      [[ $(grep -c "^PASS ha-parent-gc $SRV_HA_RESTORE " "$1") == 2 ]] || return 1
      grep -q "^PASS ha-delta-restore $SRV_HA_RESTORE " "$1" || return 1
    fi
    grep -q "^PASS ha-live-restore $SRV_HA_RESTORE " "$1" &&
      grep -q "^PASS $marker $SRV_HA_RESTORE " "$1"
  fi
}

case "$suite" in
  ha-restore)
    case ${SRV_HA_LIVE_POLICY-} in
      0) marker=ha-restore ;;
      1) marker=ha-live-policy ;;
      *) echo 'Set SRV_HA_LIVE_POLICY to 0 or 1' >&2; exit 2 ;;
    esac
    for store in directory ssh s3; do
      SRV_HA_RESTORE="$store" run "$marker-$store" "$@"
    done
    ;;
  ha-cluster)
    unset SRV_HA_LIVE_POLICY
    run regular "$@"
    SRV_HA_PRECOPY=1 run 'reverse precopy' "$@"
    run handoffs --ha-bench smoke "$@"
    for direction in a-b b-a; do
      for scenario in stopped live isolated syncing partition device stale owner-loss; do
        live=0 fault='' exit_at=''
        case "$scenario" in
          live) live=1 ;;
          isolated|syncing) live=1; exit_at=$scenario ;;
          partition|device|stale) fault=$scenario ;;
          owner-loss) live=1; fault=$scenario ;;
        esac
        SRV_HA_TAKEOVER="$direction" SRV_HA_LIVE="$live" SRV_HA_LIVE_EXIT="$exit_at" SRV_HA_FAULT="$fault" \
          run "$direction-$scenario" "$@"
      done
    done
    ;;
  *) exit 2 ;;
esac
exit "$failed"
