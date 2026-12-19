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

failed_upload() {
    if /srv backup run /state /disk/data admin vault >/tmp/upload 2>&1; then
        echo "unexpected success: $1"
        exit 1
    fi
    cat /tmp/upload
    grep -q 'upload:' /tmp/upload
    if grep -q '^stored ' /tmp/upload; then exit 1; fi
    cmp /tmp/checkpoint /state/last.json
    if [ "$1" = full ]; then
        mkdir /failed-state
        if /srv backup run /failed-state /disk/data admin /native.json >/tmp/native-error 2>&1; then exit 1; fi
        cat /tmp/native-error
        grep -qi 'no space left on device' /tmp/native-error
        test ! -e /failed-state/last.json
    fi
    echo "FAILED-AS-EXPECTED $1"
    read -r next
    test "$next" = continue
}

initial_backup() {
    timeout 30 sh -c 'until ssh -T admin status >/dev/null; do sleep 1; done'
    ssh -T admin -- --json help external-backup restore-vm >/tmp/help
    grep -q '"allowed": true' /tmp/help
    grep -q 'external-backup restore-vm ID RECEIPT NAME' /tmp/help
    disk=/disk/data/instances/demo/disk/rootfs.img
    sha256sum "$disk" >/tmp/hot.sha
    ssh -T admin disk offload demo
    test ! -e "$disk"
    ssh -T admin disk hydrate demo
    sha256sum -c /tmp/hot.sha
    ssh -T admin disk purge demo
    sha256sum -c /tmp/hot.sha
    ssh -T admin volume attach demo db --device origin --backup offline
    # A private runtime tree can contain receipts, but never a hidden disk.
    jail=/disk/data/jailer
    mkdir -p "$jail/.start-receipts"
    chmod 700 "$jail/.start-receipts"
    touch "$jail/.start-receipts/receipt"
    btrfs subvolume create "$jail/.start-receipts/unknown"
    for mode in 700 755; do
        chmod "$mode" "$jail"
        if ssh -T admin snapshot create >/tmp/hidden-disk 2>&1; then exit 1; fi
        grep -q 'unsupported nested subvolume' /tmp/hidden-disk || { cat /tmp/hidden-disk; exit 1; }
    done
    btrfs subvolume delete "$jail/.start-receipts/unknown"
    chmod 700 "$jail"
    ssh -T admin external-backup run
    test ! -e /disk/data/instances/demo/.offsite-123
    for prefix in copy binding block-intent policy; do
        test ! -e "/disk/data/instances/demo/.$prefix-456"
    done
    cp /state/last.json /tmp/checkpoint
    boot /disk/data/instances/demo write_marker /dev/vdb
    test ! -e /disk/data/instances/demo/volumes/db/.backup-mirror
    vm_backup remote recovered S3
    vm_backup native nativecopy SSH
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

direct_host() {
    mkdir "$1"
    for n in 1 2; do
        /srv backup run "$1" /disk/data admin "$2" >"/tmp/host-$n"
    done
    first_bytes=$(awk '/^uploaded stream bytes:/ {print $4}' /tmp/host-1)
    next_bytes=$(awk '/^uploaded stream bytes:/ {print $4}' /tmp/host-2)
    echo "HOST-$3-STREAM-BYTES $first_bytes $next_bytes"
    test "$first_bytes" -gt 16777216 && test "$next_bytes" -lt 16777216 || { cat /tmp/host-*; exit 1; }
    /srv backup status "$1" >/tmp/host-status
    read -r path direct_id direct_hash </tmp/host-status
    test "$path" = "$2"
    /srv backup verify "$path" "$direct_id" "$direct_hash"
    echo "HOST-$3-VERIFIED"
}

if [ "$1" = send ]; then
    initial_backup
    dd if=/dev/urandom of=/disk/data/payload bs=1M count=16
    echo "PAYLOAD $(sha256sum /disk/data/payload)"
    # Keep the vault alias fixed to check checkpoint handling on failure.
    cp /etc/ssh/ssh_config /tmp/direct
    sed -i '/^Host vault$/a\    ProxyCommand /bin/nc 127.0.0.1 2223' /etc/ssh/ssh_config
    failed_upload disconnect
    cp /tmp/direct /etc/ssh/ssh_config
    failed_upload full
    grep -qi 'no space left on device' /tmp/upload
    test "$(ls /disk/data/.snapshots | wc -l)" -eq 1
    ssh -T admin external-backup run
    ssh -T admin external-backup status >/tmp/status
    read -r host id hash </tmp/status
    test "$host" = vault
    ssh -T admin external-backup list >/tmp/list
    grep -q "^$id $hash depth=1 " /tmp/list
    ssh -T admin external-backup verify "$id" "$hash"
    ssh -T admin external-backup restore-test "$id" "$hash"
    ssh -T admin external-backup maintain --apply
    # Exercise both direct JSON destinations independently of the relay.
    direct_host /host-state /host.json S3
    direct_host /native-state /native.json SSH
    /srv backup restore-test /reader.json "$direct_id" "$direct_hash" /drill
    test -z "$(ls -A /drill)"
    if /srv backup prune-orphans /native.json; then exit 1; fi
    /srv backup list /reader.json >/tmp/native-list
    test "$(wc -l </tmp/native-list)" -eq 2
    grep -q "^$direct_id $direct_hash depth=1 " /tmp/native-list
    if ssh -T recovery maintain --apply; then exit 1; fi
    if ssh -T admin external-backup restore-vm "$id" "$hash" demo 2>/tmp/error; then exit 1; fi
    grep -q 'refuses to replace' /tmp/error || { cat /tmp/error; exit 1; }
    ssh -T admin volume detach demo db
    ssh -T admin volume delete demo db --confirm
    exit 0
fi

if [ "$1" = recover ]; then
    read -r host id hash </tmp/status
    if ssh -T admin external-backup restore-vm "$id" "$hash" demo --volume-storage db=raw:restore; then exit 1; fi
    ssh -T admin external-backup restore-vm "$id" "$hash" demo --volume-storage db=raw:restore --confirm-raw-overwrite >/tmp/restored
    cat /tmp/restored
    test -f /disk/data/instances/demo/volumes/db/attached
    test -f /disk/data/instances/demo/volumes/db/device.json
    cmp /dev/vdb /dev/vdc
    cmp /volume.img /disk/data/instances/demo/volumes/files/data.img
    boot /disk/data/instances/demo read_marker /dev/vdc
    exit 0
fi

for module in virtio_pci virtio_blk virtio_net btrfs "$(cat /module)"; do /sbin/modprobe "$module"; done
ip link set lo up
ip link set eth0 up
mount -t btrfs /dev/vda /disk
chmod 755 / /etc
if [ "$1" = a ]; then
    ip addr add 192.0.2.1/24 dev eth0
    test "$(cat /sys/block/vdd/serial)" = srv-test-drill
    mkdir /drill
    mount -t btrfs /dev/vdd /drill
    cat >/dump <<'EOF'
#!/bin/sh
if [ -f /disk/data/payload ]; then sha256sum </disk/data/payload; else echo baseline; fi
EOF
    chmod 700 /dump
    btrfs subvolume create /disk/data
    vm=/disk/data/instances/demo
    mkdir -p "$vm" /state /etc/ssh /disk/data/.host-locks /etc/srv /var/lib
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    btrfs subvolume create "$vm/disk"
    cp /root.img "$vm/disk/rootfs.img"
    mkdir -p "$vm/volumes/files"
    cp /volume.img "$vm/volumes/files/data.img"
    touch "$vm/volumes/files/attached"
    # Simulate a crash during an upload and a block backup. Startup must
    # discard the unpublished copies before the first host snapshot.
    mkdir -m 700 "$vm/.offsite-123"
    cp "$vm/disk/rootfs.img" "$vm/.offsite-123/rootfs"
    for prefix in copy binding block-intent policy; do
        echo partial >"$vm/.$prefix-456"
    done
    test "$(cat /sys/block/vdb/serial)" = srv-test-origin
    test "$(cat /sys/block/vdc/serial)" = srv-test-restore
    dd if=/volume.img of=/dev/vdb bs=1M
    echo '{"devices":{"origin":"/dev/vdb","restore":"/dev/vdc"}}' >/etc/srv/volumes.json
    (
        umask 077
        s3='"endpoint":"http://192.0.2.2:7070","bucket":"backups","region":"us-east-1","access_key":"testuser","secret_key":"test-only-secret"'
        native='"ssh":"vault@192.0.2.2","known_hosts":"/etc/vault_hosts"'
        key='"encryption_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="'
        cat >/etc/srv/backup-stores.json <<EOF
{"remote":{$s3,$key,"prefix":"qemu","dump_command":["/bin/echo","test dump"]},
 "native":{$native,$key,"store":"vm","identity_file":"/vm-key"}}
EOF
        printf '{%s,%s,"prefix":"host"}\n' "$s3" "$key" >/host.json
        printf '{%s,%s,"store":"host","identity_file":"/host-key"}\n' "$native" "$key" >/native.json
        sed 's/host-key/reader-key/' /native.json >/reader.json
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
Host vault
    HostName 192.0.2.2
    User vault
    IdentityFile /client
    IdentitiesOnly yes
    UserKnownHostsFile /etc/vault_hosts
Host source
    HostName 127.0.0.1
    IdentityFile /source-key
Host recovery
    IdentityFile /recovery-key
Host maintenance
    IdentityFile /maintenance-key
Host source recovery maintenance
    HostName 192.0.2.2
    User root
    IdentitiesOnly yes
    UserKnownHostsFile /etc/vault_hosts
EOF
    mkdir /run/sshd
    /sbin/sshd -e -f /dev/null -h /server -o SetEnv=SRV_VM_RUNNER_SOCKET=/run/runner.sock -o AuthorizedKeysFile=/source-root -o PasswordAuthentication=no -o AllowUsers=root
    export SRV_BACKUP_SOURCE=source SRV_BACKUP_RECOVERY=recovery SRV_BACKUP_MAINTENANCE=maintenance
    export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true
    /front.test -test.v -test.run '^TestBackupSource$' -test.timeout=300s
else
    ip addr add 192.0.2.2/24 dev eth0
    export SRV_TRANSFER_STANDALONE=1
    mkdir /scratch /run/sshd
    mkdir -m 700 /disk/archive /disk/vm /disk/host /disk/cold
    chown 101:101 /disk/archive /disk/vm /disk/host
    mount -t btrfs /dev/vdb /scratch
    mkdir -p /disk/s3/backups
    /sbin/versitygw --access testuser --secret test-only-secret posix /disk/s3 >/tmp/gateway.log 2>&1 &
    timeout 15 sh -c 'until nc -w 1 127.0.0.1 7070 </dev/null; do sleep .2; done' || { cat /tmp/gateway.log; exit 1; }
    /sbin/sshd -e -f /dev/null -h /server -o SetEnv=SRV_TRANSFER_STANDALONE=1 -o AuthorizedKeysFile=/allowed-%u -o PasswordAuthentication=no -o 'AllowUsers=vault root'
    echo VAULT-READY
    # Only RAW uses desync. The second upload must contain exactly one new
    # chunk and no additional bytes for the unchanged root and file volume.
    read -r action first
    test "$action" = RAW-BASE
    test -f "/disk/vm/indexes/$first/volume-db.caibx"
    test ! -e "/disk/vm/indexes/$first/rootfs.caibx"
    test ! -e "/disk/vm/indexes/$first/volume-files.caibx"
    find /disk/vm/parts -type f | sort >/tmp/parts
    test -s /tmp/parts
    find /disk/vm/chunks -type f >/tmp/chunks
    test -s /tmp/chunks
    echo CHECKED RAW-BASE
    read -r action bytes
    test "$action" = RAW-DELTA
    find /disk/vm/parts -type f | sort | cmp - /tmp/parts
    find /disk/vm/chunks -type f | grep -Fvx -f /tmp/chunks >/tmp/delta
    test "$(wc -l </tmp/delta)" -eq 1
    test "$(stat -c %s "$(cat /tmp/delta)")" -eq "$bytes"
    echo CHECKED RAW-DELTA
    read -r action base hash
    test "$action" = stored
    for failure in disconnect full; do
        # After a disconnect sshd can still be draining buffered bytes.
        timeout 10 sh -c 'until /srv backup list /disk/archive >/tmp/list; do sleep .1; done'
        test "$(cat /tmp/list)" = "$base $hash depth=0 parent="
        test -z "$(find /disk/archive -name '.incomplete-*')"
        /srv backup verify /disk/archive "$base" "$hash"
        if [ "$failure" = disconnect ]; then
            # Exhaust only this disposable vault, then leave enough room to
            # start receiving the stream but not the full random payload.
            if dd if=/dev/zero of=/disk/filler bs=1M 2>/tmp/fill; then exit 1; fi
            grep -qi 'no space left on device' /tmp/fill
            truncate -s "$(($(stat -c %s /disk/filler) - 4194304))" /disk/filler
        else
            rm /disk/filler
            # Remove any parts left by the failed upload before measuring the full stream.
            if [ -e /disk/host/srv-store-v1 ]; then
                (umask 077; echo '{"directory":"/disk/host","encryption_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}' >/vault.json)
                /srv backup prune-orphans /vault.json
            fi
        fi
        sync
        echo "VAULT-INTACT $failure"
        if [ "$failure" = disconnect ]; then
            read -r next
            test "$next" = continue
        fi
    done
    read -r action id receipt
    test "$action" = stored
    /srv backup list /disk/archive >/tmp/list
    cat /tmp/list
    test "$(wc -l </tmp/list)" -eq 2
    grep -Fxq "$id $receipt depth=1 parent=$base" /tmp/list
    test -z "$(ls -A /scratch)" || { ls -la /scratch; exit 1; }
    /srv backup restore-test /disk/archive "$id" "$receipt" /scratch
    /srv backup restore /disk/archive "$id" "$receipt" /scratch/result
    sha256sum </scratch/result/data/payload | cmp - /scratch/result/database.dump

    # Re-send the received incremental point as a standalone full generation.
    # No original or received parents exist on the second restore filesystem.
    test "$(cat /sys/block/vdc/serial)" = srv-test-migrated
    mkdir /migrated
    mount -t btrfs /dev/vdc /migrated
    mkdir -m 700 /disk/imported
    (umask 077; echo '{"directory":"/disk/imported"}' >/import.json)
    /srv backup import-bundle /import.json "/scratch/result/$id" "/disk/archive/$id/backup.json" >/tmp/import
    read -r action imported hash </tmp/import
    test "$action" = stored && test "$imported" = "$id" || exit 1
    /srv backup list /import.json >/tmp/list
    test "$(cat /tmp/list)" = "$id $hash depth=0 parent="
    /srv backup restore /import.json "$id" "$hash" /migrated/result
    cmp /scratch/result/database.dump /migrated/result/database.dump
    echo "PAYLOAD $(sha256sum /migrated/result/data/payload)"
    boot /migrated/result/data/instances/demo read_marker
    echo SRV-PASS backup
fi
