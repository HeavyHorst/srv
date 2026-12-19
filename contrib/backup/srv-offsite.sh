#!/bin/sh
# One timer per store: writes, restore drills and vacuum take the same lock.
set -eu
set -f
: "${SRV_ADMIN:?}" "${BACKUP_STORE:?}" "${BACKUP_VMS:?}" "${KEEP_DAYS:?}"
set -- $BACKUP_VMS
if [ "$#" -eq 0 ]; then
    echo 'BACKUP_VMS must name at least one VM' >&2
    exit 1
fi
backup() {
    ssh -T -o BatchMode=yes "$SRV_ADMIN" backup "$@" --store "$BACKUP_STORE" --wait --automatic
}
for vm do
    result=$(backup create "$vm" ${FREEZE:-})
    printf '%s\n' "$result"
    id=$(printf '%s\n' "$result" | awk '/^backup-id: / {print $2}')
    test -n "$id"
    backup restore-test "$id"
done
backup vacuum --keep-days "$KEEP_DAYS"
