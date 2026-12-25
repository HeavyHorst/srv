# Sourced on the HA store before sshd starts. Keep the original key options
# and stream directly to srv-store when no interruption is requested.
cat >/run/ha-store <<'EOF'
#!/bin/sh
set -eu
if [ -f /run/ha-store-fault ]; then
    exec /front.test -test.run '^TestHAStoreRelay$' 3>&1 >&2
fi
exec /srv-store shared /disk/shared full
EOF
chmod 700 /run/ha-store
sed -i 's|/srv-store shared /disk/shared full|/run/ha-store|' /allowed
