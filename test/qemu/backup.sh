#!/bin/sh
set -eu

boot() {
    cat >/tmp/config <<EOF
{"boot-source":{"kernel_image_path":"/vmlinux","boot_args":"console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init $2"},
 "machine-config":{"vcpu_count":1,"mem_size_mib":128},
 "drives":[{"drive_id":"rootfs","path_on_host":"$1/disk/rootfs.img","is_root_device":true,"is_read_only":false,"io_engine":"Async","cache_type":"Writeback"},
           {"drive_id":"data_db","path_on_host":"${3:-$1/volumes/db/data.img}","is_root_device":false,"is_read_only":false,"io_engine":"Async","cache_type":"Writeback"}]}
EOF
    timeout 40 /fc --no-api --config-file /tmp/config </dev/null
}

initial_backup() {
    timeout 30 sh -c 'until ssh -T admin status >/dev/null; do sleep 1; done'
    disk=/disk/data/instances/demo/disk/rootfs.img
    sha256sum "$disk" >/tmp/hot.sha
    ssh -T admin disk offload demo
    test ! -e "$disk"
    ssh -T admin disk hydrate demo
    sha256sum -c /tmp/hot.sha
    ssh -T admin disk purge demo
    sha256sum -c /tmp/hot.sha
    ssh -T admin volume attach demo db --device origin --backup offline
    test ! -e /disk/data/instances/demo/.offsite-123
    for prefix in copy binding block-intent policy; do
        test ! -e "/disk/data/instances/demo/.$prefix-456"
    done
    boot /disk/data/instances/demo write_marker /dev/vdb
    test ! -e /disk/data/instances/demo/volumes/db/.backup-mirror
    vm_backup remote recovered S3
    vm_backup native nativecopy SSH
    # The daemon discovers both restored VMs without the old timer. Exercise
    # the S3 and SSH marker, publication and restore-test receipt paths.
    for alias in remote native; do
        id=$(ssh -T admin backup init --store "$alias" | awk '/^store-id:/ {print $2}')
        test -n "$id"
        sed -i "s/\"$alias\":{/\"$alias\":{\"store_id\":\"$id\",/" /etc/srv/backup-stores.json
    done
    umask 077
    cat >/etc/srv/backup-policies.json <<EOF
{"default":"daily","policies":{
 "daily":{"store":"remote","every_hours":24,"keep_days":30,"restore_test_days":7},
 "weekly":{"store":"native","every_hours":168,"keep_days":90,"restore_test_days":14}},
 "overrides":{"recovered":"weekly","nativecopy":"exclude"}}
EOF
    if ssh -T admin backup vacuum --store remote --keep-days 7 --wait; then exit 1; fi
    for i in $(seq 1 60); do
        ssh -T admin backup schedule >/tmp/schedule
        if grep -q '^demo policy=daily store=remote .*restore-test=20' /tmp/schedule &&
           grep -q '^recovered policy=weekly store=native .*restore-test=20' /tmp/schedule; then break; fi
        sleep 2
    done
    cat /tmp/schedule
    test "$(grep -c 'restore-test=20' /tmp/schedule)" = 2
    grep -q '^nativecopy policy=exclude .*last=- ' /tmp/schedule
    ssh -T admin backup schedule --dry-run >/tmp/preview
    test "$(grep -c 'would expire: \[\]' /tmp/preview)" = 2
    echo POLICY-RESTORED
    # The restored copy uses only images. The original still has an offline
    # RAW device and an S3 dump; those streams must always be read in full.
    for alias in remote native; do
        name=demo
        if [ "$alias" = native ]; then name=recovered; fi
        ssh -T admin backup create "$name" --store "$alias" --wait >/tmp/followup
        id=$(awk '/^backup-id:/ {print $2}' /tmp/followup)
        test -n "$id"
        ssh -T admin backup restore-test "$id" --store "$alias" --wait
        ssh -T -- admin --json backup list "$name" --store "$alias" >/tmp/list
        echo "IMAGE-DELTA $(tr -d '\n' </tmp/list)"
    done
}

vm_backup() {
    store=$1
    copy=$2
    SRV_ADMIN=admin BACKUP_STORE=$store BACKUP_VMS=demo KEEP_DAYS=7 sh /srv-offsite.sh >/tmp/first
    first=$(awk '/^backup-id:/ {print $2; exit}' /tmp/first)
    test -n "$first"
    if [ "$store" = native ]; then
        echo "RAW-BASE $first"
        read -r next
        test "$next" = continue
        # One changed chunk in the unused boot sector before the ext4 superblock.
        dd if=/dev/urandom of=/dev/vdb bs=512 count=1 conv=notrunc
    fi
    ssh -T admin backup create demo --store "$store" >/tmp/job
    job=$(awk '/^job-id:/ {print $2}' /tmp/job)
    ssh -T admin backup watch "$job" >/tmp/second
    ssh -T admin backup status "$job"
    second=$(awk '/^backup-id:/ {print $2}' /tmp/second)
    test -n "$second" && test "$first" != "$second"
    ssh -T admin backup list demo --store "$store" >/tmp/generations
    awk -v a="$first" -v b="$second" -v store="$store" '$1==a {full=$4} $1==b {delta=$4; found=1}
        END {exit !(found && full>0 && (store=="native" ? delta>0 && delta<full : delta==0))}' /tmp/generations
    ssh -T -- admin --json backup list demo --store "$store" >/tmp/list
    echo "IMAGE-FULL $(tr -d '\n' </tmp/list)"
    if [ "$store" = native ]; then
        echo "RAW-DELTA $(awk -v id="$second" '$1==id {print $4}' /tmp/generations)"
        read -r next
        test "$next" = continue
    fi
    ssh -T admin backup verify "$first" --store "$store" --wait
    ssh -T admin backup restore-test "$second" --store "$store" --wait
    ssh -T admin backup vacuum --store "$store" --keep-days 7 --dry-run --wait
    ssh -T admin backup vacuum --store "$store" --keep-days 7 --wait
    if ssh -T admin backup restore "$second" demo --store "$store" --wait; then exit 1; fi
    ssh -T admin backup restore "$second" "$copy" --store "$store" --wait
    test ! -e /disk/data/instances/demo/volumes/db/.backup-mirror
    cmp /dev/vdb "/disk/data/instances/$copy/volumes/db/data.img"
    cmp /volume.img "/disk/data/instances/$copy/volumes/files/data.img"
    cmp /disk/data/instances/demo/disk/rootfs.img "/disk/data/instances/$copy/disk/rootfs.img"
    boot "/disk/data/instances/$copy" read_marker
    instance=$(awk -v id="$second" '$1==id {print $5}' /tmp/generations)
    test -n "$instance"
    if ssh -T admin backup purge --store "$store" --instance-id "$instance" --wait; then exit 1; fi
    ssh -T admin backup purge --store "$store" --instance-id "$instance" --dry-run --wait
    ssh -T admin backup verify "$second" --store "$store" --wait
    ssh -T admin backup purge --store "$store" --instance-id "$instance" --confirm --wait
    ssh -T admin backup list demo --store "$store" >/tmp/remaining
    test "$(wc -l </tmp/remaining)" -eq 1
    echo "$3-PURGED"
    echo "$3-RESTORED"
}

if [ "$1" = send ]; then
    initial_backup
    ssh -T admin volume detach demo db
    ssh -T admin volume delete demo db --confirm
    exit 0
fi

for module in virtio_pci virtio_blk virtio_net btrfs "$(cat /module)"; do /sbin/modprobe "$module"; done
ip link set lo up
ip link set eth0 up
mount -t btrfs /dev/vda /disk
chmod 755 / /etc
if [ "$1" = a ]; then
    ip addr add 192.0.2.1/24 dev eth0
    btrfs subvolume create /disk/data
    vm=/disk/data/instances/demo
    mkdir -p "$vm" /etc/ssh /disk/data/.host-locks /etc/srv /var/lib
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    btrfs subvolume create "$vm/disk"
    cp /root.img "$vm/disk/rootfs.img"
    mkdir -p "$vm/volumes/files"
    cp /volume.img "$vm/volumes/files/data.img"
    touch "$vm/volumes/files/attached"
    # Simulate a crash during an upload and a block backup. Startup must
    # discard the unpublished copies.
    mkdir -m 700 "$vm/.offsite-123"
    cp "$vm/disk/rootfs.img" "$vm/.offsite-123/rootfs"
    for prefix in copy binding block-intent policy; do
        echo partial >"$vm/.$prefix-456"
    done
    test "$(cat /sys/block/vdb/serial)" = srv-test-origin
    dd if=/volume.img of=/dev/vdb bs=1M
    echo '{"devices":{"origin":"/dev/vdb"}}' >/etc/srv/volumes.json
    (
        umask 077
        s3='"endpoint":"http://192.0.2.2:7070","bucket":"backups","region":"us-east-1","access_key":"testuser","secret_key":"test-only-secret"'
        native='"ssh":"vault@192.0.2.2","known_hosts":"/etc/vault_hosts"'
        key='"encryption_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="'
        cat >/etc/srv/backup-stores.json <<EOF
{"remote":{$s3,$key,"prefix":"qemu","dump_command":["/bin/echo","test dump"]},
 "native":{$native,$key,"store":"vm","identity_file":"/vm-key"}}
EOF
        chmod 600 /etc/vault_hosts
    )
    mount -t cgroup2 none /sys/fs/cgroup
    mkdir /sys/fs/cgroup/runner
    echo 'srv:x:102:102:srv:/:/bin/sh' >>/etc/passwd
    echo 'srv:x:102:' >>/etc/group
    /sbin/modprobe loop
    export SRV_VM_RUNNER_SOCKET=/run/runner.sock
    export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/cold-key SRV_COLD_STORAGE_KNOWN_HOSTS=/etc/vault_hosts
    /runner -instances-dir /disk/data/instances -jailer-user srv -firecracker-bin /fc -jailer-bin /jailer -cgroup-root /runner &
    timeout 10 sh -c 'until [ -S /run/runner.sock ]; do sleep .1; done'
    cat >/etc/ssh/ssh_config <<EOF
Host admin
    HostName 127.0.0.1
    Port 2222
    UserKnownHostsFile /etc/admin_hosts
EOF
    export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true
    /front.test -test.v -test.run '^TestBackupSource$' -test.timeout=300s
else
    ip addr add 192.0.2.2/24 dev eth0
    export SRV_TRANSFER_STANDALONE=1
    mkdir /run/sshd
    mkdir -m 700 /disk/vm /disk/cold
    chown 101:101 /disk/vm
    mkdir -p /disk/s3/backups
    /sbin/versitygw --access testuser --secret test-only-secret posix /disk/s3 >/tmp/gateway.log 2>&1 &
    timeout 15 sh -c 'until nc -w 1 127.0.0.1 7070 </dev/null; do sleep .2; done' || { cat /tmp/gateway.log; exit 1; }
    /sbin/sshd -e -f /dev/null -h /server -o SetEnv=SRV_TRANSFER_STANDALONE=1 -o AuthorizedKeysFile=/allowed-%u -o PasswordAuthentication=no -o 'AllowUsers=vault root'
    echo VAULT-READY
    # No store ID: all three disks use full desync indexes. The second
    # upload should contain just the changed RAW chunk, no image parts.
    read -r action first
    test "$action" = RAW-BASE
    for disk in rootfs volume-db volume-files; do
        test -s "/disk/vm/indexes/$first/$disk.caibx"
    done
    test -z "$(find /disk/vm -path '*/parts/*' -type f)"
    find /disk/vm/chunks -type f >/tmp/chunks
    test -s /tmp/chunks
    echo CHECKED RAW-BASE
    read -r action bytes
    test "$action" = RAW-DELTA
    test -z "$(find /disk/vm -path '*/parts/*' -type f)"
    find /disk/vm/chunks -type f | grep -Fvx -f /tmp/chunks >/tmp/delta
    test "$(wc -l </tmp/delta)" -eq 1
    test "$(stat -c %s "$(cat /tmp/delta)")" -eq "$bytes"
    echo CHECKED RAW-DELTA
    # Keep both stores online until the source finishes restore and purge.
    read -r next
    test "$next" = continue
    echo SRV-PASS backup
fi
