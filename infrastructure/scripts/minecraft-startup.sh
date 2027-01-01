#!/bin/bash
set -euo pipefail

# Container-Optimized OS host iptables drops incoming traffic by default even when VPC firewall allows it.
/sbin/iptables -C INPUT -p tcp --dport 19132 -j ACCEPT 2>/dev/null || /sbin/iptables -I INPUT 1 -p tcp --dport 19132 -j ACCEPT
/sbin/iptables -C INPUT -p udp --dport 19132 -j ACCEPT 2>/dev/null || /sbin/iptables -I INPUT 1 -p udp --dport 19132 -j ACCEPT
/sbin/iptables -C INPUT -p udp --dport 19140:19155 -j ACCEPT 2>/dev/null || /sbin/iptables -I INPUT 1 -p udp --dport 19140:19155 -j ACCEPT

# Mitigate Fluent Bit in_systemd bug (fluent/fluent-bit#12778) that rewrites
# non-WAL SQLite cursor DBs with synchronous=FULL every 1s even when idle.
# Move only the 4 in_systemd cursor DBs to tmpfs (/run) and atomically sync back
# on clean service stop, leaving containers.log.db (in_tail WAL) on disk.
configure_fluent_bit_tmpfs_db() {
    local FB_CONF="/etc/fluent-bit/fluent-bit.conf"
    local FB_BAK="/etc/fluent-bit/fluent-bit.conf.orig"
    local SYNC_SCRIPT="/etc/fluent-bit/sync-tmpfs-db.sh"
    local DROPIN_DIR="/etc/systemd/system/fluent-bit.service.d"
    local DROPIN_FILE="$DROPIN_DIR/tmpfs-db.conf"
    local DISK_DB_DIR="/var/log/google-fluentbit"
    local TMPFS_DB_DIR="/run/google-fluentbit"
    local DB_FILES="docker.log.db system.log.db audit.log.db journal.db"

    # Skip if logging is inactive or already configured (e.g. world switch re-run without reboot).
    if [ ! -f "$FB_CONF" ] || grep -q "$TMPFS_DB_DIR/" "$FB_CONF" || ! systemctl is-active --quiet fluent-bit.service; then
        journalctl --vacuum-size=64M --vacuum-time=7d || true
        return 0
    fi

    cp -f "$FB_CONF" "$FB_BAK" || return 0
    if ! systemctl stop fluent-bit.service; then
        rm -f "$FB_BAK"
        return 0
    fi

    # Vacuum archived journals while fluent-bit is stopped so old mmap references are released immediately.
    journalctl --vacuum-size=64M --vacuum-time=7d || true

    mkdir -p "$TMPFS_DB_DIR" "$DISK_DB_DIR" "$DROPIN_DIR"
    for f in $DB_FILES; do
        [ -f "$DISK_DB_DIR/$f" ] && cp -a "$DISK_DB_DIR/$f" "$TMPFS_DB_DIR/$f" || true
    done

    # Rewrite only the 4 in_systemd cursor DB paths; leave containers.log.db (in_tail WAL) on disk.
    sed -i -E \
        's#^([[:space:]]*DB[[:space:]]+)/var/log/google-fluentbit/(docker\.log\.db|system\.log\.db|audit\.log\.db|journal\.db)([[:space:]]*)$#\1/run/google-fluentbit/\2\3#' \
        "$FB_CONF"

    cat <<'EOF' > "$SYNC_SCRIPT"
#!/bin/sh
set -eu
mkdir -p /var/log/google-fluentbit
for f in docker.log.db system.log.db audit.log.db journal.db; do
    if [ -f "/run/google-fluentbit/$f" ]; then
        cp -f "/run/google-fluentbit/$f" "/var/log/google-fluentbit/$f.tmp"
        mv -f "/var/log/google-fluentbit/$f.tmp" "/var/log/google-fluentbit/$f"
    fi
done
EOF

    cat <<'EOF' > "$DROPIN_FILE"
[Service]
ExecStartPre=/bin/mkdir -p /run/google-fluentbit
ExecStopPost=-/bin/sh /etc/fluent-bit/sync-tmpfs-db.sh
EOF

    systemctl daemon-reload
    if ! (grep -q "$TMPFS_DB_DIR/" "$FB_CONF" && systemctl start fluent-bit.service && sleep 1 && systemctl is-active --quiet fluent-bit.service); then
        echo "Warning: fluent-bit tmpfs DB setup failed; rolling back to stock config." >&2
        cp -f "$FB_BAK" "$FB_CONF"
        rm -f "$DROPIN_FILE" "$SYNC_SCRIPT"
        systemctl daemon-reload
        systemctl restart fluent-bit.service || true
    fi
    rm -f "$FB_BAK"
}

configure_fluent_bit_tmpfs_db || true

mkdir -p /var/minecraft/staging
chmod 777 /var/minecraft/staging

CONTAINER_NAME="minecraft-bedrock"
docker stop $CONTAINER_NAME || true
docker rm $CONTAINER_NAME || true

# itzg/minecraft-bedrock-server overwrites server.properties on every start with LEVEL_NAME (default "Bedrock level") and LEVEL_SEED.
# Read the persisted values first so container recreation preserves the active world and seed.
ACTIVE_WORLD=$(docker run --rm -v minecraft-data:/data:ro alpine sh -c '
if [ -f /data/server.properties ]; then
    grep "^level-name=" /data/server.properties | tail -n 1 | cut -d= -f2- | tr -d "\r[:space:]"
fi
' 2>/dev/null || true)

if ! printf '%s' "$ACTIVE_WORLD" | grep -Eq '^[a-zA-Z0-9_-]+$'; then
    ACTIVE_WORLD="kiseki"
fi

ACTIVE_SEED=$(docker run --rm -v minecraft-data:/data:ro alpine sh -c '
if [ -f /data/server.properties ]; then
    grep "^level-seed=" /data/server.properties | tail -n 1 | cut -d= -f2- | tr -d "\r\n"
fi
' 2>/dev/null || true)

docker run --rm -e ACTIVE_WORLD="$ACTIVE_WORLD" -v minecraft-data:/data google/cloud-sdk:alpine sh -c '
if [ ! -d "/data/worlds/$ACTIVE_WORLD" ]; then
    echo "ワールドデータ ($ACTIVE_WORLD) が見つかりません。GCS から自動リストアを試行します..."
    BUCKET="gs://$(gcloud config get-value project)-minecraft-backup"
    gcloud storage cp "$BUCKET/world-data-$ACTIVE_WORLD.tar.gz" /tmp/world.tar.gz --quiet || true
    if [ -f "/tmp/world.tar.gz" ]; then
        mkdir -p /data/worlds && cd /data/worlds && tar -xzf /tmp/world.tar.gz && rm -f /tmp/world.tar.gz
        echo "GCS からの自動リストア (.tar.gz) が完了しました。"
    else
        gcloud storage cp "$BUCKET/world-data-$ACTIVE_WORLD.tar.xz" /tmp/world.tar.xz --quiet || true
        if [ -f "/tmp/world.tar.xz" ]; then
            mkdir -p /data/worlds && cd /data/worlds && tar -xf /tmp/world.tar.xz && rm -f /tmp/world.tar.xz
            echo "GCS からの自動リストア (.tar.xz) が完了しました。"
        fi
    fi
fi
' || true

# NetherNet requires advertising the host external IPv4 address for WebRTC UDP candidate negotiation across Docker bridge NAT.
EXTERNAL_IP=$(curl -fsSL -H "Metadata-Flavor: Google" "http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip")

# Always pull the latest image so updated property mappings (e.g. TRANSPORT, SERVER_UDP_PORTS) are applied on long-lived COS disks.
docker pull itzg/minecraft-bedrock-server:latest || true
docker image prune -f || true

# -i keeps stdin open, which is required for docker exec send-command console injection.
docker run -d -i \
    --name=$CONTAINER_NAME \
    --restart=always \
    --log-opt max-size=30m \
    --log-opt max-file=3 \
    -p 19132:19132/tcp \
    -p 19132:19132/udp \
    -p 19140-19155:19140-19155/udp \
    -v minecraft-data:/data \
    -e EULA=TRUE \
    -e TRANSPORT=nethernet \
    -e SERVER_UDP_PORTS="$EXTERNAL_IP:19140-19155:19140-19155" \
    -e ALLOW_LIST=true \
    -e ALLOW_LIST_USERS="${allow_list_users}" \
    -e LEVEL_NAME="$ACTIVE_WORLD" \
    -e LEVEL_SEED="$ACTIVE_SEED" \
    -e TICK_DISTANCE=10 \
    itzg/minecraft-bedrock-server:latest
