#!/bin/sh
set -eu

DATA_DIR="${SOLIDCRAFT_DATA_DIR:-/data}"
PUID="${PUID:-1000}"
PGID="${PGID:-1000}"

mkdir -p "$DATA_DIR/designs" "$DATA_DIR/backups"

if [ "$(id -u)" = "0" ]; then
    chown "$PUID:$PGID" "$DATA_DIR" "$DATA_DIR/designs" "$DATA_DIR/backups"
    if [ -f "$DATA_DIR/prefs.json" ]; then
        chown "$PUID:$PGID" "$DATA_DIR/prefs.json"
    fi
    exec su-exec "$PUID:$PGID" /usr/local/bin/solidcraft-server "$@"
fi

exec /usr/local/bin/solidcraft-server "$@"
